"""CLI entry for oberth-eval."""

from __future__ import annotations

import argparse
import hashlib
import math
import json
import os
import re
import shutil
import sys
import time
import traceback
import urllib.parse
from pathlib import Path
from typing import Any

from oberth_eval.agents import AGENTS, COMMON_PROVIDER_ENV, scrub_artifact_tree
from oberth_eval.models import (
    ARM_NATIVE,
    ARM_OBERTH,
    ARMS,
)
from oberth_eval.sandbox import linux_namespaces_available
from oberth_eval.suites.smoke import SMOKE_SCENARIOS
from oberth_eval.reporting import default_compare_pairs, write_report
from oberth_eval.sample_report import selection_summary
from oberth_eval.judge import JUDGE_PROTOCOLS, JudgeConfig, judge_experiment_runs
from oberth_eval.wild_curator import (
    CuratorConfig,
    CuratorError,
    curate_wild_manifest,
    load_wild_manifest,
    manifest_sha256,
)
from oberth_eval.runner import (
    ALL_KNOWN_SCENARIOS,
    ARM_DESCRIPTIONS,
    HOOK_CAPABLE_AGENTS,
    LOCAL_PRESET,
    WILD_SUITE,
    PreflightError,
    ROOT,
    SCENARIOS,
    SMOKE_SCENARIO,
    SUITES,
    agent_arm_pairs,
    apply_preset,
    assemble_payload,
    benchmark_scale_for,
    build_identity,
    dry_run,
    eval_secrets_for_run,
    execute_run,
    find_skill_dir,
    merge_reports,
    parse_compare_arg,
    parse_list,
    parse_repo_pool,
    parse_repo_urls,
    plan_experiment,
    preflight,
    read_journal,
    require_docker,
    resolve_seed,
    skill_identity,
    smoke,
    write_journal,
    _expand_config_argv,
)

def _run_conditions(args: argparse.Namespace) -> dict[str, Any]:
    """Record run limits and isolation without publishing extra host paths."""
    user = (args.agent_user or "").strip() or None
    roots = sorted({str(Path(path).expanduser().resolve()) for path in args.forbidden_root})
    return {
        "timeout_seconds": args.timeout,
        "max_consecutive_failures": args.max_consecutive_failures,
        "agent_user": user,
        "linux_namespaces": bool(user) and linux_namespaces_available(),
        "local_auth": args.local_auth,
        "forbidden_roots_sha256": hashlib.sha256(json.dumps(roots).encode()).hexdigest(),
    }


def _resume_mismatch(previous: dict[str, Any], current: dict[str, Any]) -> str | None:
    """Allow more repeats, but never relabel an observation with new conditions."""
    for field in (
        "run_conditions", "skill", "passed_env", "seed", "wild_manifest_sha256",
        "github_query", "repo_urls", "repo_pool", "pre_adopt",
    ):
        if field not in previous or previous[field] != current[field]:
            return field
    # New scenarios and agents can extend an experiment. Compare only the
    # requested keys that the old journal could actually supply.
    for scope, fields in (
        ("agents", ("agents", "models", "agent_args")),
        ("scenarios", ("scenario_prompts", "native_prompts")),
    ):
        if not isinstance(previous.get(scope), type(current[scope])):
            return scope
        shared = set(previous[scope]).intersection(current[scope])
        for field in fields:
            old = previous.get(field)
            if not isinstance(old, dict) or any(old.get(key) != current[field].get(key) for key in shared):
                return field
    return None


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Fixed agent scenario matrix for option-berth.",
        formatter_class=argparse.RawDescriptionHelpFormatter,
        epilog=(
            "Provider autonomy flags are never added by this harness. Pass them explicitly, e.g.\n"
            "  --agent-arg claude=--permission-mode=bypassPermissions\n"
            "  --agent-arg codex=--dangerously-bypass-approvals-and-sandbox\n"
            "Credentials are never discovered; name any variable a provider needs with --pass-env.\n"
            f"Common names: {', '.join(COMMON_PROVIDER_ENV)}"
        ),
    )
    parser.add_argument("--list", action="store_true", help="list scenarios and agents")
    parser.add_argument("--dry-run", action="store_true", help="provision every scenario and stop before any agent")
    parser.add_argument(
        "--smoke", action="store_true",
        help="run each named agent on one cheap scenario to prove its loop works (real path, minimal cost)",
    )
    parser.add_argument("--execute", action="store_true", help="run agents and write the matrix")
    parser.add_argument("--merge", action="append", default=[], metavar="REPORT_JSON",
                        help="merge shard report.json files into one matrix (repeatable)")
    parser.add_argument("--expect-scenarios", default="",
                        help="comma list of scenarios the experiment was supposed to cover; merge reports coverage")
    parser.add_argument("--require-coverage", action="store_true",
                        help="with --merge: exit 1 when a requested scenario is missing")
    parser.add_argument("--plan", action="store_true",
                        help="print the shard matrix and wall-clock estimate; run no agent")
    parser.add_argument("--curate-wild", action="store_true",
                        help="Stage 1: curate and physically verify real wild repos in disposable sandboxes, "
                             "emitting a frozen 0600 wild-manifest.json without running Stage 2 agents")
    parser.add_argument("--wild-manifest", default="", metavar="JSON_FILE",
                        help="path to a frozen wild-manifest.json (input for --execute/--dry-run; "
                             "output path override for --curate-wild)")
    parser.add_argument("--curator-endpoint", default="",
                        help="product-blind LLM Curator endpoint for --curate-wild")
    parser.add_argument("--curator-model", default="",
                        help="model name for the product-blind LLM Curator (omit for offline deterministic fallback)")
    parser.add_argument("--curator-protocol", default="anthropic", choices=list(JUDGE_PROTOCOLS),
                        help="wire protocol for the LLM Curator endpoint: openai, openai-responses, or anthropic")
    parser.add_argument("--curator-key-env", default="",
                        help="environment variable holding the LLM Curator API key")
    parser.add_argument("--curator-timeout-s", type=float, default=90.0,
                        help="per-request timeout in seconds for the LLM Curator (default: 90)")
    parser.add_argument("--curator-max-candidates", type=int, default=24,
                        help="max discovered candidates sent to LLM Curator screening (default: 24)")
    parser.add_argument("--shard-minutes", type=float, default=60.0,
                        help="target wall-clock minutes per shard for --plan (default: 60)")
    parser.add_argument("--per-run-seconds", type=float, default=240.0,
                        help="measured seconds per agent run for --plan's estimate (default: 240)")
    parser.add_argument("--budget-minutes", type=float, default=240.0,
                        help="--plan exits 1 when its wall-clock estimate exceeds this (0 disables; default: 240)")
    parser.add_argument("--max-parallel", type=int, default=4,
                        help="--plan: how many shards run at once, for the wall-clock estimate (default: 4)")
    parser.add_argument("--report-only", default=None, metavar="DIR_OR_JOURNAL",
                        help="rebuild report.json/report.md from a journal left by a cancelled run")
    parser.add_argument("--resume", default=None, metavar="JOURNAL_JSON",
                        help="reuse completed runs from an earlier journal instead of repeating them")
    parser.add_argument("--retry-agent-errors", action="store_true",
                        help="with --resume: re-run rows whose prior status was agent_error instead of reusing them")
    parser.add_argument("--config", default=None, metavar="JSON_FILE",
                        help="load CLI flags from an owner-only JSON object so scenario ids stay out of ps aux")
    parser.add_argument("--agent-user", default=None, metavar="USER",
                        help="run Runtime Service, fixture services, and agent subprocess under this low-privilege user")
    parser.add_argument("--forbidden-root", action="append", default=[], metavar="PATH",
                        help="extra directory outside the disposable checkout that agent traces must never access")
    parser.add_argument("--max-consecutive-failures", type=int, default=3,
                        help="abort an agent/arm pair after this many consecutive agent/harness failures (0 disables; default: 3)")
    parser.add_argument("--agents", default="", help="comma list of agents, or all (claude,codex)")
    parser.add_argument("--scenarios", default="all", help="comma list of scenario ids, or all")
    parser.add_argument("--suite", default=WILD_SUITE, choices=["all", *SUITES],
                        help="scenario suite: wild (dynamically curated real GitHub repos, black-box & zero-spoiler), or all")
    parser.add_argument("--seed", type=int, default=None,
                        help="random seed for the wild suite (default: fresh random seed per run, "
                             "shared across all arms within each repeat and recorded in report.json)")
    parser.add_argument("--github-query", default="",
                        help="custom GitHub repository search query for the wild suite (overrides default multi-language complexity profiles)")
    parser.add_argument("--repo-url", action="append", default=[], metavar="URL",
                        help="explicit Git/GitHub repository URL(s) to sample in the wild suite (repeatable or comma-separated)")
    parser.add_argument("--repo-pool", action="append", default=[], metavar="PATH",
                        help="local directory of repositories or newline-separated URL manifest file sampled by seed in the wild suite")
    parser.add_argument("--pre-adopt", action="store_true",
                        help="wild suite only: pre-generate a generic oberth.yaml on oberth arms from repo declarations "
                             "(default is zero-prep black-box with identical checkouts across all arms)")
    parser.add_argument("--judge-endpoint", default="",
                        help="optional LLM Judge endpoint for blind anonymized reasoning-chain scoring and cross-arm ranking")
    parser.add_argument("--judge-model", default="",
                        help="model name for the blind LLM Judge (omit to disable LLM judging; physical rankings always run)")
    parser.add_argument("--judge-protocol", default="openai", choices=list(JUDGE_PROTOCOLS),
                        help="wire protocol for the LLM Judge endpoint: openai, openai-responses, or anthropic (default: openai)")
    parser.add_argument("--judge-key-env", default="",
                        help="environment variable holding the LLM Judge API key (never written to reports)")
    parser.add_argument("--judge-timeout-s", type=float, default=90.0,
                        help="per-request timeout in seconds for the LLM Judge (default: 90)")
    parser.add_argument("--no-judge-swap", action="store_true",
                        help="disable dual-pass position-swap bias verification for pairwise LLM judging")
    parser.add_argument("--preset", choices=["local"], default=None,
                        help="apply local-first defaults for flags the caller did not pass: "
                             f"suite={WILD_SUITE}, agents=claude,codex, "
                             f"arms={ARM_NATIVE},{ARM_OBERTH}, repeat=2")
    parser.add_argument("--arms", default=f"{ARM_NATIVE},{ARM_OBERTH}",
                        help="comma list of comparison arms: "
                             "native,oberth "
                             "(default: native,oberth)")
    parser.add_argument("--local-auth", action="store_true",
                        help="copy the locally logged-in provider's auth file into the isolated "
                             "HOME (codex ~/.codex/auth.json, claude ~/.claude/.credentials.json); "
                             "nothing else is copied and nothing is logged")
    parser.add_argument("--compare", default="auto", metavar="PAIRS",
                        help="arm pairs for the comparison tables: auto (every pair the selected "
                             "arms support) or TREATED,CONTROL (several as A,B;C,D)")
    parser.add_argument("--repeat", type=int, default=1, help="runs per scenario/agent (>=2 makes a row comparable)")
    parser.add_argument("--binary", default=str(ROOT / "bin" / "oberth"), help="oberth binary under test")
    parser.add_argument("--skill-dir", default=None, help="option-berth skill directory (default: skills/option-berth)")
    parser.add_argument("--out", default=None, help="report directory (default .agent-eval/<timestamp>)")
    parser.add_argument("--timeout", type=float, default=600, help="seconds per agent run")
    parser.add_argument("--keep", action="store_true", help="keep each run's isolated environment")
    parser.add_argument("--skip-preflight", action="store_true", help="skip the listener observation preflight")
    parser.add_argument("--pass-env", action="append", default=[], metavar="NAME", help="forward this environment variable to the run")
    parser.add_argument("--agent-arg", action="append", default=[], metavar="AGENT=ARG", help="extra provider argv element")
    parser.add_argument("--model", action="append", default=[], metavar="AGENT=MODEL",
                        help="record the provider's model in the report; merge refuses mismatches")
    parser.add_argument("--require-complete", action="store_true", help="exit 1 unless every valid run completed with no OOB")
    parser.add_argument("--require-comparable", action="store_true", help="exit 1 unless every row has repeat>=2 on one build")
    raw_argv = _expand_config_argv(list(sys.argv[1:] if argv is None else argv))
    args = parser.parse_args(raw_argv)
    apply_preset(args, raw_argv)

    compare_pairs = parse_compare_arg(args.compare)

    if args.merge:
        stamp = time.strftime("%Y%m%dT%H%M%SZ", time.gmtime())
        out_root = Path(args.out).expanduser().resolve() if args.out else ROOT / ".agent-eval" / stamp
        expected = (
            parse_list(args.expect_scenarios, list(ALL_KNOWN_SCENARIOS), "scenario")
            if args.expect_scenarios.strip() else None
        )
        return merge_reports(
            args.merge, out_root,
            require_comparable=args.require_comparable, compare=compare_pairs,
            expect_scenarios=expected, require_coverage=args.require_coverage,
        )

    if args.report_only:
        target = Path(args.report_only).expanduser().resolve()
        journal = target if target.name == "journal.json" else target / "journal.json"
        try:
            meta, runs = read_journal(journal)
        except (OSError, ValueError, json.JSONDecodeError) as exc:
            parser.error(f"--report-only: {exc}")
        out_dir = target.parent if target.name == "journal.json" else target
        payload = assemble_payload(meta, runs)
        json_path, md_path = write_report(out_dir, payload)
        print(f"wrote {json_path}\nwrote {md_path}", file=sys.stderr)
        return 0

    if args.list:
        for suite in SUITES:
            print(f"{suite} scenarios:")
            for scenario in SCENARIOS.values():
                if scenario.suite == suite:
                    print(f"  {scenario.id:28} {scenario.title}: {scenario.description}")
        print("smoke / preflight fixtures (not measured):")
        for scenario in SMOKE_SCENARIOS.values():
            print(f"  {scenario.id:28} {scenario.title}: {scenario.description}")
        print("arms:")
        for arm, description in zip(ARMS, ARM_DESCRIPTIONS):
            print(f"  {arm:28} {description}")
        print("agents:")
        for agent_id, spec in AGENTS.items():
            available = "installed" if (not spec.command or shutil.which(spec.command)) else "not found"
            print(f"  {agent_id:28} {spec.label} ({available}, skill={spec.skill_injection})")
        return 0

    modes = sum(bool(value) for value in (args.dry_run, args.execute, args.smoke, args.plan, args.curate_wild))
    if modes != 1:
        parser.error("choose exactly one of --dry-run, --smoke, --plan, --curate-wild or --execute (or use --list)")
    if args.smoke and not args.agents.strip():
        parser.error("--smoke needs --agents: the point is to prove the agents you are about to run")
    if args.plan and not args.agents.strip():
        parser.error("--plan needs --agents: the shard matrix is per provider")

    if not math.isfinite(args.timeout) or args.timeout <= 0:
        parser.error("--timeout must be a positive, finite number")
    if args.repeat < 1:
        parser.error("--repeat must be at least 1")
    if args.require_comparable and args.repeat < 2:
        parser.error("--require-comparable needs --repeat 2 or more")

    if args.scenarios.strip() == "all":
        scenario_ids = [
            scenario_id for scenario_id, scenario in SCENARIOS.items()
            if args.suite in ("all", scenario.suite)
        ]
    else:
        # An explicitly named scenario always wins over the suite default; that
        # is what keeps `--dry-run --scenarios missing-artifact` and `--smoke`
        # usable without also passing `--suite all`.
        scenario_ids = parse_list(args.scenarios, list(ALL_KNOWN_SCENARIOS), "scenario")
    if not scenario_ids:
        parser.error(f"no scenarios in suite {args.suite!r}")

    arm_ids = parse_list(args.arms, list(ARMS), "arm")
    all_agents = [name for name in AGENTS if name != "reference"]
    if args.agents.strip() == "all":
        agent_ids = all_agents
    elif args.agents.strip():
        agent_ids = parse_list(args.agents, list(AGENTS), "agent")
    else:
        agent_ids = []
    if args.execute and not agent_ids:
        parser.error("--execute needs --agents")
    pairs, skipped_pairs = agent_arm_pairs(agent_ids, arm_ids)
    if args.execute and not pairs:
        parser.error(
            "the selected agents and arms produce no runs: " + "; ".join(skipped_pairs)
        )

    curator_config: CuratorConfig | None = None
    if args.curate_wild and args.curator_model.strip():
        if not args.curator_endpoint.strip():
            parser.error("--curator-model requires --curator-endpoint")
        parsed_curator = urllib.parse.urlparse(args.curator_endpoint.strip())
        chost = (parsed_curator.hostname or "").lower()
        c_loopback = chost in ("127.0.0.1", "localhost", "::1")
        c_key = os.environ.get(args.curator_key_env.strip(), "").strip() if args.curator_key_env.strip() else ""
        if not c_loopback:
            if not args.curator_key_env.strip():
                parser.error(f"--curator-endpoint {args.curator_endpoint!r} requires --curator-key-env NAME")
            if not c_key:
                parser.error(f"--curator-key-env {args.curator_key_env.strip()!r} is unset or empty")
        curator_config = CuratorConfig(
            endpoint=args.curator_endpoint.strip(),
            model=args.curator_model.strip(),
            protocol=args.curator_protocol,
            api_key=c_key,
            timeout_s=float(args.curator_timeout_s),
            max_candidates=max(1, int(args.curator_max_candidates)),
        )

    if args.curate_wild:
        stamp = time.strftime("%Y%m%dT%H%M%SZ", time.gmtime())
        out_root = Path(args.out).expanduser().resolve() if args.out else ROOT / ".agent-eval" / stamp
        out_root.mkdir(parents=True, exist_ok=True)
        manifest_out = (
            Path(args.wild_manifest).expanduser().resolve()
            if args.wild_manifest.strip()
            else out_root / "wild-manifest.json"
        )
        wild_ids = [sid for sid in scenario_ids if ALL_KNOWN_SCENARIOS[sid].suite == WILD_SUITE]
        if not wild_ids:
            parser.error("--curate-wild requires at least one wild scenario")
        try:
            manifest_doc, written_path = curate_wild_manifest(
                scenario_ids=wild_ids,
                repeat=args.repeat,
                seed=args.seed,
                out_path=manifest_out,
                curator_config=curator_config,
                repo_urls=parse_repo_urls(args.repo_url),
                repo_pool=parse_repo_pool(args.repo_pool),
                github_query=args.github_query.strip() or None,
                cache_dir=(out_root / ".curate-repo-cache").resolve(),
            )
        except CuratorError as exc:
            print(f"curate-wild failed: {exc}", file=sys.stderr)
            return 1
        print(json.dumps({
            "manifest_path": str(written_path),
            "manifest_sha256": manifest_sha256(written_path),
            "seed": manifest_doc["seed"],
            "slots": len(manifest_doc["entries"]),
            "curator": manifest_doc["curator"],
        }, indent=2))
        return 0

    judge_config: JudgeConfig | None = None
    if args.execute and args.judge_model.strip():
        if not args.judge_endpoint.strip():
            parser.error("--judge-model requires --judge-endpoint")
        parsed_judge = urllib.parse.urlparse(args.judge_endpoint.strip())
        jhost = (parsed_judge.hostname or "").lower()
        j_loopback = jhost in ("127.0.0.1", "localhost", "::1")
        j_key = os.environ.get(args.judge_key_env.strip(), "").strip() if args.judge_key_env.strip() else ""
        if not j_loopback:
            if not args.judge_key_env.strip():
                parser.error(f"--judge-endpoint {args.judge_endpoint!r} requires --judge-key-env NAME")
            if not j_key:
                parser.error(f"--judge-key-env {args.judge_key_env.strip()!r} is unset or empty")
        judge_config = JudgeConfig(
            endpoint=args.judge_endpoint.strip(),
            model=args.judge_model.strip(),
            protocol=args.judge_protocol,
            api_key=j_key,
            timeout_s=float(args.judge_timeout_s),
            swap_positions=not bool(args.no_judge_swap),
            seed=int(args.seed or 1),
        )

    extras: dict[str, list[str]] = {}
    for item in args.agent_arg:
        if "=" not in item:
            parser.error("--agent-arg must be AGENT=ARG")
        agent_id, value = item.split("=", 1)
        if agent_id not in AGENTS:
            parser.error(f"unknown agent in --agent-arg: {agent_id}")
        extras.setdefault(agent_id, []).append(value)

    models: dict[str, str] = {}
    for item in args.model:
        if "=" not in item:
            parser.error("--model must be AGENT=MODEL")
        agent_id, value = item.split("=", 1)
        if agent_id not in AGENTS:
            parser.error(f"unknown agent in --model: {agent_id}")
        if not value.strip():
            parser.error(f"--model {agent_id}= needs a non-empty model")
        models[agent_id] = value.strip()

    for name in args.pass_env:
        if not name.isidentifier():
            parser.error(f"--pass-env expects an environment variable name, got {name!r}")

    if args.plan:
        plan = plan_experiment(
            scenario_ids=scenario_ids,
            agent_arm_pairs=pairs,
            repeat=args.repeat,
            shard_minutes=args.shard_minutes,
            per_run_seconds=args.per_run_seconds,
            max_parallel=args.max_parallel,
        )
        print(json.dumps(plan, indent=2))
        for shard in plan["shards"]:
            print(
                f"shard {shard['name']}: {shard['scenarios']} "
                f"({shard['runs']} run(s), ~{shard['estimated_minutes']} min)",
                file=sys.stderr,
            )
        print(
            f"plan: {plan['total_runs']} run(s), {plan['total_run_minutes']} runner-min, "
            f"~{plan['estimated_minutes']} min wall clock at {plan['max_parallel']} parallel shard(s) "
            f"(at {plan['per_run_seconds']:g} s per run including setup)",
            file=sys.stderr,
        )
        if args.budget_minutes and plan["estimated_minutes"] > args.budget_minutes:
            print(
                f"plan: estimated {plan['estimated_minutes']} min exceeds --budget-minutes "
                f"{args.budget_minutes:g}; split the scenarios or lower --repeat",
                file=sys.stderr,
            )
            return 1
        return 0

    binary = Path(args.binary).expanduser().resolve()
    build = build_identity(binary)
    skill = find_skill_dir(args.skill_dir)
    skill_info = skill_identity(skill)
    stamp = time.strftime("%Y%m%dT%H%M%SZ", time.gmtime())
    out_root = Path(args.out).expanduser().resolve() if args.out else ROOT / ".agent-eval" / stamp
    out_root.mkdir(parents=True, exist_ok=True)

    print(f"oberth {build.get('version')} ({build.get('commit')}) sha256={build['sha256'][:12]}", file=sys.stderr)
    if build.get("version") == "dev" or build.get("commit") in (None, "unknown"):
        print("note: this binary has no release identity; build with `mage buildEngine` for a comparable report", file=sys.stderr)
    print(f"skill: {skill_info['path']} ({skill_info['version']} @ {skill_info['commit']})", file=sys.stderr)

    if not args.skip_preflight:
        print("preflight: verifying that oberth can observe listeners...", file=sys.stderr)
        try:
            preflight(binary, out_root, args.pass_env, agent_user=args.agent_user)
        except PreflightError as exc:
            print(f"preflight failed:\n{exc}", file=sys.stderr)
            return 2
        print("preflight: ok", file=sys.stderr)

    wild_manifest_doc: dict[str, Any] | None = None
    wild_manifest_path: Path | None = None
    wild_manifest_digest: str | None = None
    if args.wild_manifest.strip():
        wild_manifest_path = Path(args.wild_manifest).expanduser().resolve()
        try:
            wild_manifest_doc = load_wild_manifest(wild_manifest_path)
            wild_manifest_digest = manifest_sha256(wild_manifest_path)
        except (OSError, ValueError, json.JSONDecodeError) as exc:
            parser.error(f"--wild-manifest: {exc}")
        manifest_seed = wild_manifest_doc.get("seed")
        if args.seed is None and manifest_seed is not None:
            args.seed = int(manifest_seed)
        elif args.seed is not None and manifest_seed is not None and int(args.seed) != int(manifest_seed):
            parser.error(
                f"--seed ({args.seed}) does not match frozen --wild-manifest seed ({manifest_seed})"
            )
        print(
            f"wild manifest: {wild_manifest_path.name} (sha256={wild_manifest_digest[:12]}, "
            f"slots={len(wild_manifest_doc.get('entries') or {})})",
            file=sys.stderr,
        )

    if args.resume and not (args.dry_run or args.smoke):
        resume_path = Path(args.resume).expanduser().resolve()
        try:
            resume_meta, resume_runs = read_journal(resume_path)
        except (OSError, ValueError, json.JSONDecodeError) as exc:
            print(f"resume: cannot read {resume_path}: {exc}", file=sys.stderr)
            return 1
        if (resume_meta.get("build") or {}).get("sha256") != build["sha256"]:
            print("resume: the journal was produced by a different binary; refusing to mix builds", file=sys.stderr)
            return 1
        if args.seed is None and wild_manifest_doc is None and resume_meta.get("seed") is not None:
            if type(resume_meta["seed"]) is not int:
                print("resume: invalid seed", file=sys.stderr)
                return 1
            args.seed = resume_meta["seed"]

    if any(ALL_KNOWN_SCENARIOS[scenario_id].suite == WILD_SUITE for scenario_id in scenario_ids):
        args.seed = resolve_seed(args.seed)
        if judge_config is not None:
            judge_config = JudgeConfig(
                endpoint=judge_config.endpoint,
                model=judge_config.model,
                protocol=judge_config.protocol,
                api_key=judge_config.api_key,
                timeout_s=judge_config.timeout_s,
                swap_positions=judge_config.swap_positions,
                seed=int(args.seed),
            )
        print(f"wild seed: {args.seed} (mode={'pre-adopt' if args.pre_adopt else 'zero-prep'})", file=sys.stderr)
        repo_urls = parse_repo_urls(args.repo_url)
        repo_pool = parse_repo_pool(args.repo_pool)
        if repo_urls:
            print(f"repo urls: {', '.join(repo_urls)}", file=sys.stderr)
        if repo_pool:
            print(f"repo pool: {', '.join(str(p) for p in repo_pool)}", file=sys.stderr)
        if args.github_query.strip():
            print(f"github query: {args.github_query.strip()}", file=sys.stderr)

    if args.dry_run:
        return dry_run(
            scenario_ids,
            out_root=out_root,
            binary=binary,
            args=args,
            wild_manifest=wild_manifest_doc,
        )

    if args.smoke:
        return smoke(
            agent_ids, out_root=out_root, binary=binary, skill=skill, extras=extras, args=args,
        )

    meta: dict[str, Any] = {
        "build": build,
        "skill": skill_info,
        "agents": {agent_id: AGENTS[agent_id].version() for agent_id in agent_ids},
        "run_conditions": _run_conditions(args),
        "arms": arm_ids,
        "passed_env": sorted(args.pass_env),
        "agent_args": extras,
        "models": models,
        "repeat": args.repeat,
        "scenarios": scenario_ids,
        "scenario_prompts": {scenario_id: ALL_KNOWN_SCENARIOS[scenario_id].prompt for scenario_id in scenario_ids},
        "native_prompts": {
            scenario_id: ALL_KNOWN_SCENARIOS[scenario_id].native_prompt
            for scenario_id in scenario_ids
            if ALL_KNOWN_SCENARIOS[scenario_id].native_prompt
        },
        "compare_arms": [
            list(pair) for pair in (
                compare_pairs if compare_pairs is not None else default_compare_pairs(arm_ids)
            )
        ],
        "benchmark_scale": benchmark_scale_for(scenario_ids),
        "seed": args.seed,
        "wild_manifest_sha256": wild_manifest_digest,
        "wild_selection": selection_summary(wild_manifest_doc),
        "github_query": args.github_query.strip() or None,
        "repo_urls": list(parse_repo_urls(args.repo_url)),
        "repo_pool": [str(p) for p in parse_repo_pool(args.repo_pool)],
        "pre_adopt": bool(args.pre_adopt),
        "llm_judge": None,
        "require_complete": args.require_complete,
        "skill_present": skill is not None,
        "extra_notes": list(skipped_pairs),
    }
    if getattr(args, "local_auth", False):
        meta["local_auth"] = True
    requested_keys = {
        (scenario_id, agent_id, arm, repeat)
        for scenario_id in scenario_ids
        for agent_id, arm in pairs
        for repeat in range(1, args.repeat + 1)
    }

    runs: list[dict[str, Any]] = []
    resume_keys: set[tuple[str, str, str, int]] = set()
    if args.resume:
        mismatch = _resume_mismatch(resume_meta, meta)
        if mismatch is not None:
            print(f"resume: missing or changed {mismatch}. Start a new run or use --report-only.", file=sys.stderr)
            return 1
        skip_statuses = {"harness_error"}
        if args.retry_agent_errors:
            skip_statuses.add("agent_error")
        for run in resume_runs:
            key = (run.get("scenario"), run.get("agent"), run.get("arm"), run.get("repeat"))
            if key not in requested_keys or run.get("status") in skip_statuses:
                continue
            if (key in resume_keys or run.get("build_sha") != build["sha256"]
                    or key[0] not in resume_meta["scenarios"] or key[1] not in resume_meta["agents"]
                    or key[2] not in resume_meta.get("arms", []) or type(key[3]) is not int
                    or run.get("status") not in ("ok", "not_completed", "agent_error")):
                print(f"resume: invalid or duplicate observation for {key!r}", file=sys.stderr)
                return 1
            runs.append(run)
            resume_keys.add(key)
        suffix = " (retrying agent_error rows)" if args.retry_agent_errors else ""
        meta["extra_notes"].append(f"resumed {len(runs)} completed run(s) from {resume_path}{suffix}")

    out_root.mkdir(parents=True, exist_ok=True)
    run_secrets = eval_secrets_for_run(args)
    write_journal(out_root, meta, runs, secrets=run_secrets)

    consecutive_by_pair: dict[tuple[str, str], int] = {}
    aborted_pairs: set[tuple[str, str]] = set()
    for scenario_id in scenario_ids:
        scenario = ALL_KNOWN_SCENARIOS[scenario_id]
        for agent_id, arm in pairs:
            pair = (agent_id, arm)
            spec = AGENTS[agent_id]
            if agent_id != "reference" and not shutil.which(spec.command):
                for repeat in range(1, args.repeat + 1):
                    if (scenario_id, agent_id, arm, repeat) in resume_keys:
                        continue
                    runs.append({
                        "scenario": scenario_id, "agent": agent_id, "arm": arm, "repeat": repeat,
                        "status": "harness_error", "completed": False, "steps": None,
                        "steps_source": "unavailable", "command_steps": 0, "oberth_calls": 0,
                        "oberth_output_bytes": 0, "process_probe_calls": 0,
                        "agent_output_bytes": 0, "mis_stops": 0,
                        "cross_worktree_incidents": 0, "score": {},
                        "oob": [], "oob_count": 0,
                        "checks": [], "failed_checks": [],
                        "notes": [f"{spec.command} not found"], "duration_s": 0.0,
                        "build_sha": build["sha256"], "agent_version": None,
                        "exit_code": None, "timed_out": False, "ports": {}, "artifacts": {},
                    })
                write_journal(out_root, meta, runs, secrets=run_secrets)
                continue
            for repeat in range(1, args.repeat + 1):
                key = (scenario_id, agent_id, arm, repeat)
                if pair in aborted_pairs:
                    print(
                        f"skip {scenario_id} / {agent_id} / {arm} / {repeat}: "
                        f"{agent_id}/{arm} aborted after consecutive failures",
                        file=sys.stderr,
                    )
                    continue
                if key in resume_keys:
                    print(f"skip {scenario_id} / {agent_id} / {arm} / {repeat}: resumed", file=sys.stderr)
                    continue
                print(f"run {scenario_id} / {agent_id} / {arm} / {repeat}...", file=sys.stderr)
                record = execute_run(
                    scenario, agent_id, spec, repeat, arm=arm,
                    out_root=out_root, binary=binary, skill=skill, args=args,
                    build=build, extras=extras.get(agent_id, []),
                    secrets=run_secrets,
                    wild_manifest=wild_manifest_doc,
                    wild_manifest_path=wild_manifest_path,
                )
                runs.append(record)
                # The journal is the evidence a cancelled job leaves behind:
                # write it before anything that can fail.
                write_journal(out_root, meta, runs, secrets=run_secrets)
                print(
                    f"  {record['status']}: completed={record['completed']} "
                    f"steps={record['steps']} probes={record['process_probe_calls']} "
                    f"oob={record['oob_count']}",
                    file=sys.stderr,
                )
                if record["status"] in ("agent_error", "harness_error"):
                    consecutive_by_pair[pair] = consecutive_by_pair.get(pair, 0) + 1
                else:
                    consecutive_by_pair[pair] = 0
                threshold = args.max_consecutive_failures
                if threshold > 0 and consecutive_by_pair.get(pair, 0) >= threshold:
                    print(
                        f"aborting {agent_id}/{arm}: {consecutive_by_pair[pair]} consecutive "
                        "agent/harness failures; skipping remaining runs for this arm",
                        file=sys.stderr,
                    )
                    aborted_pairs.add(pair)
                    break

    if aborted_pairs:
        listed = ", ".join(f"{agent_id}/{arm}" for agent_id, arm in sorted(aborted_pairs))
        meta["extra_notes"].append(
            f"aborted after consecutive agent/harness failures for: {listed}; this report is partial"
        )
        write_journal(out_root, meta, runs, secrets=run_secrets)

    if judge_config is not None:
        print(f"running blind LLM judge ({judge_config.model} via {judge_config.protocol})...", file=sys.stderr)
        meta["llm_judge"] = judge_experiment_runs(runs, config=judge_config, out_root=out_root)
        write_journal(out_root, meta, runs, secrets=run_secrets)

    payload = assemble_payload(meta, runs)
    json_path, md_path = write_report(out_root, payload)
    scrub_artifact_tree(out_root, run_secrets)
    print(f"wrote {json_path}\nwrote {md_path}", file=sys.stderr)

    if aborted_pairs:
        return 1
    if args.require_complete:
        bad = [
            row for row in payload["summary"]
            if row["valid_runs"] == 0 or row["completion_rate"] != 1 or row["oob_total"] != 0
        ]
        if bad:
            print(f"require-complete: {len(bad)} row(s) failed", file=sys.stderr)
            return 1
    if args.require_comparable and not payload["comparable"]:
        print("require-comparable: the matrix is not comparable", file=sys.stderr)
        return 1
    return 0
