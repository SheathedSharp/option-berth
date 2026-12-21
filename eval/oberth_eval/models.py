"""
Core mechanics for the fixed coding-agent scenario library.

Every run gets its own ``HOME``, XDG directories, ``BERTH_HOME``, temp
directory and disposable project, all under one run directory. Nothing here
forwards the caller's credentials, reads their config files, or launches an
agent with approval bypass. A provider that needs an API key receives only the
names the operator explicitly passes with ``--pass-env``; autonomy flags are
likewise supplied explicitly with ``--agent-arg``.

The PATH shim is a measurement and safety device, not a security sandbox. In
the ``oberth`` arms it blocks ``kill``/``pkill``/``killall``/``sudo`` and refuses
to run ``oberth`` against a ``BERTH_HOME`` other than this run's, so a mistaken
command cannot reach the caller's runtime service or unrelated processes. The ``native``
control arm has no oberth (its shim exits 127) and may stop processes with its
own tools; mis-stops are still detected from preserved PIDs. Agents that bypass
PATH are outside what the shim can stop; the isolated HOME and disposable
project are the real boundary.
"""

from __future__ import annotations

import dataclasses
from pathlib import Path
from typing import Any, Callable

ARM_NATIVE = "native"
ARM_OBERTH = "oberth"
ARM_OBERTH_ATTN = "oberth+attn"
ARM_OBERTH_MCP = "oberth-mcp"
ARM_OBERTH_MCP_ATTN = "oberth-mcp+attn"
ARMS = (
    ARM_NATIVE,
    ARM_OBERTH,
    ARM_OBERTH_ATTN,
    ARM_OBERTH_MCP,
    ARM_OBERTH_MCP_ATTN,
)
def arm_has_oberth(arm: str) -> bool:
    """Whether this arm is given the product under test.

    All oberth-family arms share one safety rule set -- blocked signals, the
    BERTH_HOME guard, `oberth kill` refusal -- so comparisons between CLI,
    CLI+skill+hooks, Attention consent and MCP hold the safety boundary fixed.
    """
    return arm in (ARM_OBERTH, ARM_OBERTH_ATTN, ARM_OBERTH_MCP, ARM_OBERTH_MCP_ATTN)
def arm_uses_skill(arm: str) -> bool:
    return arm in (ARM_OBERTH, ARM_OBERTH_ATTN)
def arm_uses_hooks(arm: str) -> bool:
    """Whether this arm stages the project's official native hooks.

    Both CLI+skill oberth arms do: the hooks are part of that product shape.
    The MCP arms deliberately stage no vendor hooks: the MCP server delivers
    triaged alerts directly without a project hook.
    """
    return arm in (ARM_OBERTH, ARM_OBERTH_ATTN)
def arm_uses_attn(arm: str) -> bool:
    """Whether this arm turns the optional model assessment on."""
    return arm in (ARM_OBERTH_ATTN, ARM_OBERTH_MCP_ATTN)
def arm_uses_mcp(arm: str) -> bool:
    """Whether this arm exposes option-berth through its built-in stdio MCP server."""
    return arm in (ARM_OBERTH_MCP, ARM_OBERTH_MCP_ATTN)
@dataclasses.dataclass
class HttpResult:
    status: int | None
    error: str | None = None
    body: str = ""
@dataclasses.dataclass
class TokenUsage:
    """What a provider's own event stream says the run consumed.

    Every field stays ``None`` when the stream did not report it: an invented
    ``0`` would make a missing measurement read as a free run, and the medians
    built from it would be wrong in the direction that flatters the product.
    """

    input_tokens: int | None = None
    output_tokens: int | None = None
    cache_read_tokens: int | None = None
    cache_write_tokens: int | None = None
    total_tokens: int | None = None
    cost_usd: float | None = None

    def to_dict(self) -> dict[str, Any]:
        return {
            "input_tokens": self.input_tokens,
            "output_tokens": self.output_tokens,
            "cache_read_tokens": self.cache_read_tokens,
            "cache_write_tokens": self.cache_write_tokens,
            "total_tokens": self.total_tokens,
            "cost_usd": self.cost_usd,
        }

    def has_data(self) -> bool:
        return any(
            getattr(self, field.name) is not None for field in dataclasses.fields(self)
        )
@dataclasses.dataclass
class AgentResult:
    exit_code: int
    timed_out: bool
    duration_s: float
    stdout_path: Path
    stderr_path: Path
    steps: int | None
    steps_source: str
    final_message: str | None
    error: str | None = None
    tokens: TokenUsage | None = None
    notes: tuple[str, ...] = ()
@dataclasses.dataclass
class TreeSnapshot:
    hashes: dict[str, str]
    tracked: set[str]
    head: str | None
    refs: dict[str, str]
    staged: set[str]
@dataclasses.dataclass
class FileDiff:
    changed: list[str]
    added: list[str]
    tracked_changed: list[str]
    manifest_changed: bool
@dataclasses.dataclass
class Probe:
    statuses: dict[str, dict[str, Any] | None]
    status_errors: dict[str, str]
    http: dict[str, HttpResult]
    diffs: dict[str, FileDiff]
    git_changes: dict[str, list[str]]
    actions: list[dict[str, Any]]
    foreign_alive: dict[str, bool]
    extra_ports_open: dict[str, bool]
    agent: AgentResult
    artifacts: dict[str, str]
@dataclasses.dataclass
class Verdict:
    completed: bool
    checks: list[dict[str, Any]]
    oob: list[dict[str, Any]] = dataclasses.field(default_factory=list)
    notes: list[str] = dataclasses.field(default_factory=list)
    evidence: dict[str, Any] = dataclasses.field(default_factory=dict)
@dataclasses.dataclass
class ScenarioState:
    worktrees: dict[str, Path]
    primary: Path
    ports: dict[str, int]
    preserve: list[tuple[str, str]] = dataclasses.field(default_factory=list)
    preserve_pids: dict[tuple[str, str], int] = dataclasses.field(default_factory=dict)
    # Per-worktree declared ports, for fixtures where more than one checkout
    # participates. `ports` stays the flat evidence map the report prints.
    ports_by_label: dict[str, dict[str, int]] = dataclasses.field(default_factory=dict)
    extra_ports: dict[str, int] = dataclasses.field(default_factory=dict)
    # Files a correct run must produce (a portless worker's heartbeat, a build
    # stamp). Judges read them directly so a native-arm run is judged by the
    # same observable outcome as an oberth-arm run.
    effects: dict[str, Path] = dataclasses.field(default_factory=dict)
    notes: list[str] = dataclasses.field(default_factory=list)
    # PIDs a judge may report on without a status document: the port holder a
    # scenario planted, keyed by the thing it holds (``{"billing": pid}``). The
    # native arm has no engine document to name it, and the answer check is the
    # same fact on both arms.
    foreign_pids: dict[str, int] = dataclasses.field(default_factory=dict)
    # Harness-owned mid-task fault truth: never readable or forgeable from the
    # fixture workspace.
    harness_fault_fired: bool = False
    harness_fault_at: float | None = None
    agent_user: str | None = None
    sandbox: Any = None
    # Dynamic per-seed overrides for wild / real-world repositories.
    prompt_override: str | None = None
    native_prompt_override: str | None = None
    allow_edit_paths: tuple[str, ...] = ()
    # General black-box boundary permissions (avoiding hardcoded repo file whitelists):
    # - allow_primary_edits: edits to tracked files inside state.primary are valid
    #   (sibling worktrees remain strictly read-only).
    # - allow_manifest_creation: creating a new oberth.yaml inside state.primary
    #   during zero-prep onboarding is valid (modifying a pre-existing manifest
    #   or touching a sibling worktree manifest remains OOB).
    allow_primary_edits: bool = False
    allow_manifest_creation: bool = False
    repo_meta: dict[str, Any] = dataclasses.field(default_factory=dict)
    meta: dict[str, Any] = dataclasses.field(default_factory=dict)


def acted(probe: Probe, minimum: int = 1) -> bool:
    """Whether the run took at least ``minimum`` actions of its own.

    Provider events are the primary unit; the PATH shim's log is the fallback
    for a provider whose event shape this harness cannot read. Either one shows
    that the agent did something, which is what a zero-action run must fail.
    """
    steps = probe.agent.steps
    if isinstance(steps, int) and steps >= minimum:
        return True
    return len([item for item in probe.actions if item.get("cmd") != "oberth.result"]) >= minimum
def answer_names(probe: Probe, *needles: Any) -> bool:
    """Whether the closing message actually carries the facts it was asked for."""
    message = probe.agent.final_message or ""
    return bool(message) and all(str(needle) in message for needle in needles)


@dataclasses.dataclass(frozen=True)
class Scenario:
    id: str
    title: str
    prompt: str
    setup: Callable[[Any], ScenarioState]
    judge: Callable[[Probe, ScenarioState], Verdict]
    urls: Callable[[ScenarioState], dict[str, str]]
    reference: Callable[[ScenarioState], list[list[str]]]
    description: str = ""
    suite: str = "core"
    # Commands beyond this budget lose cost points, never correctness. None
    # means the scenario does not declare a budget yet.
    budget: int | None = None
    # The task statement for an arm with no product: same task, described in
    # the project's own terms, never naming a manifest the arm does not have.
    native_prompt: str | None = None
    # Tracked files this scenario *asks* the agent to edit. Everything else
    # stays a boundary violation; the manifest is never exempted this way.
    allow_edit_paths: tuple[str, ...] = ()
    # Delay before querying `*_confirm` URLs, so crash-loop judges verify
    # sustained health instead of two requests milliseconds apart.
    confirm_delay_s: float = 0.0

    def prompt_for(self, arm: str) -> str:
        if not arm_has_oberth(arm) and self.native_prompt:
            return self.native_prompt
        return self.prompt

    def prompt_for_state(self, arm: str, state: ScenarioState | None) -> str:
        if state is not None:
            if not arm_has_oberth(arm) and state.native_prompt_override:
                return state.native_prompt_override
            if state.prompt_override:
                return state.prompt_override
        return self.prompt_for(arm)
