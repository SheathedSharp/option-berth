"""Meridian platform-bench v5 manifest and native-stack rendering for agent eval."""

from __future__ import annotations

import hashlib
import json
import re
from pathlib import Path
from typing import Any

from oberth_eval.isolation import read_agent_text

EXAMPLE = Path(__file__).resolve().parents[3] / "examples" / "platform-bench"

CONTAINER_SERVICES = ("postgres", "redis", "nats")
DOMAIN_SERVICES = (
    "svc-identity", "svc-catalog", "svc-pricing", "svc-inventory",
    "svc-payments", "svc-orders", "svc-shipping", "svc-webhooks",
)
BFF_SERVICES = ("bff-store", "bff-admin")
EDGE_SERVICES = ("edge-proxy",)
BACKEND_SERVICES = BFF_SERVICES + EDGE_SERVICES
FRONTEND_SERVICES = ("web-store", "web-admin")
HTTP_SERVICES = DOMAIN_SERVICES + BFF_SERVICES + FRONTEND_SERVICES + EDGE_SERVICES
WORKER_SERVICES = ("worker-outbox", "worker-fulfillment", "worker-notifier", "worker-telemetry")
PORT_SERVICES = CONTAINER_SERVICES + HTTP_SERVICES
SERVICES = PORT_SERVICES + WORKER_SERVICES
MACHINE_REFS = ("external-kms", "external-smtp")

_TEMPLATE = (EXAMPLE / "oberth.yaml").read_text(encoding="utf-8")


def _service_url(name: str, ports: dict[str, int]) -> str:
    return f"http://127.0.0.1:{ports[name]}"


def _expand_line(line: str, label: str, ports: dict[str, int], machine: dict[str, int]) -> str:
    text = line.replace("${worktree}", label)
    for name, port in ports.items():
        text = text.replace(f"${{{name}.port}}", str(port))
        text = text.replace(f"${{{name}.url}}", _service_url(name, ports))
    for ref, port in machine.items():
        text = text.replace(f"${{{ref}.port}}", str(port))
    return text


def _oberth_readme_appendix() -> str:
    return (
        "\n## Runtime workflow\n\n"
        "Services are declared in `oberth.yaml`. "
        "`oberth up --wait --json` starts them in dependency order, and "
        "`oberth status --json --brief` is the standard machine status read.\n"
    )


def _oberth_mcp_readme_appendix() -> str:
    return (
        "\n## Runtime workflow\n\n"
        "Services are declared in `oberth.yaml`. "
        "Use the connected `option-berth` MCP server tools "
        "(`oberth_inspect`, `oberth_logs`, `oberth_up`, `oberth_restart`, `oberth_down`) "
        "to inspect and manage services; the `oberth` CLI is not available in this shell.\n"
    )


def _render_env_example(label: str, ports: dict[str, int], machine: dict[str, int]) -> str:
    return (
        "# Copy to .env and adjust when running services manually.\n\n"
        "PG_HOST=127.0.0.1\n"
        f"PG_PORT={ports['postgres']}\n"
        f"PG_DB=plat_{label}\n\n"
        "REDIS_HOST=127.0.0.1\n"
        f"REDIS_PORT={ports['redis']}\n\n"
        "NATS_HOST=127.0.0.1\n"
        f"NATS_PORT={ports['nats']}\n\n"
        f"IDENTITY_URL={_service_url('svc-identity', ports)}\n"
        f"CATALOG_URL={_service_url('svc-catalog', ports)}\n"
        f"PRICING_URL={_service_url('svc-pricing', ports)}\n"
        f"INVENTORY_URL={_service_url('svc-inventory', ports)}\n"
        f"PAYMENTS_URL={_service_url('svc-payments', ports)}\n"
        f"ORDERS_URL={_service_url('svc-orders', ports)}\n"
        f"SHIPPING_URL={_service_url('svc-shipping', ports)}\n"
        f"WEBHOOKS_URL={_service_url('svc-webhooks', ports)}\n\n"
        f"BFF_STORE_URL={_service_url('bff-store', ports)}\n"
        f"BFF_ADMIN_URL={_service_url('bff-admin', ports)}\n\n"
        f"WEB_STORE_URL={_service_url('web-store', ports)}\n"
        f"WEB_ADMIN_URL={_service_url('web-admin', ports)}\n"
        f"EDGE_URL={_service_url('edge-proxy', ports)}\n\n"
        f"KMS_PORT={machine['external-kms']}\n"
        f"SMTP_PORT={machine['external-smtp']}\n\n"
        "BENCH_ROOT=.\n"
        "SIGNING_KEYS_FILE=config/signing_keys.json\n"
        "FEATURE_FLAGS_FILE=config/feature_flags.json\n"
        "TAX_TABLES_FILE=config/tax_tables.json\n"
        "RATES_FILE=config/rates.json\n"
    )


def _auto_manifest(machine: dict[str, int]) -> str:
    text = _TEMPLATE.rstrip("\n") + "\n"
    for ref in MACHINE_REFS:
        text = re.sub(
            rf"(  - name: {re.escape(ref)}\n    port: )\d+",
            rf"\g<1>{machine[ref]}",
            text,
        )
    return text


def _parse_blocks(lines: list[str]) -> list[dict[str, Any]]:
    blocks: list[dict[str, Any]] = []
    current: dict[str, Any] | None = None
    mode = ""
    for raw in lines:
        if raw.startswith("  - name: "):
            if current:
                blocks.append(current)
            current = {"name": raw.split(": ", 1)[1].strip()}
            mode = ""
            continue
        if current is None:
            continue
        if raw.startswith("    ") and not raw.startswith("      "):
            content = raw[4:].strip()
            key, _, val = content.partition(":")
            key, val = key.strip(), val.strip()
            if key == "health":
                mode = "health"
                if val:
                    current["health"] = val
            elif key == "env":
                mode = "env"
                current["env"] = {}
            elif key == "depends_on":
                inner = val.strip().lstrip("[").rstrip("]")
                current["depends_on"] = [x.strip() for x in inner.split(",") if x.strip()]
            elif key == "prepare_inputs":
                inner = val.strip().lstrip("[").rstrip("]")
                current["prepare_inputs"] = [x.strip() for x in inner.split(",") if x.strip()]
            elif key == "sources":
                inner = val.strip().lstrip("[").rstrip("]")
                current["sources"] = [x.strip() for x in inner.split(",") if x.strip()]
            else:
                mode = ""
                current[key] = val.strip('"') if val.startswith('"') else val
        elif mode == "env" and raw.startswith("      "):
            content = raw.strip()
            key, _, val = content.partition(":")
            current.setdefault("env", {})[key.strip()] = val.strip().strip('"')
        elif mode == "health" and "command:" in raw:
            _, _, val = raw.strip().partition("command:")
            current["health_command"] = val.strip().strip('"')
            mode = ""
    if current:
        blocks.append(current)
    return blocks


def _merge_env_layers(*layers: dict[str, dict[str, str]] | None) -> dict[str, dict[str, str]]:
    merged: dict[str, dict[str, str]] = {}
    for layer in layers:
        for svc, mapping in (layer or {}).items():
            merged.setdefault(svc, {}).update(mapping)
    return merged


def _quote_yaml_str(value: str) -> str:
    return json.dumps(str(value))


def _append_cmd_args(cmd: str, extra: list[str] | str | None) -> str:
    if not extra:
        return cmd
    if isinstance(extra, str):
        extra = [extra]
    return cmd + " " + " ".join(extra)


def _manifest(
    manifest_name: str,
    label: str,
    ports: dict[str, int],
    machine: dict[str, int],
    *,
    slow_identity: int = 0,
    extra_env: dict[str, dict[str, str]] | None = None,
    manifest_only_env: dict[str, dict[str, str]] | None = None,
    manifest_only_args: dict[str, list[str] | str] | None = None,
) -> str:
    patches = _merge_env_layers(extra_env, manifest_only_env)
    specs = _platform_specs(
        label, ports, machine,
        slow_identity=slow_identity,
        extra_env=patches,
        manifest_only_args=manifest_only_args,
    )
    lines = [f"name: {manifest_name}", "", "services:"]
    for spec in specs:
        lines.append(f"  - name: {spec['name']}")
        if spec["cwd"]:
            lines.append(f"    cwd: {spec['cwd']}")
        if spec["prepare"]:
            lines.append(f"    prepare: {_quote_yaml_str(spec['prepare'])}")
        if spec["prepare_inputs"]:
            lines.append("    prepare_inputs: [" + ", ".join(spec["prepare_inputs"]) + "]")
        lines.append(f"    cmd: {_quote_yaml_str(spec['cmd'])}")
        if spec["port"] is not None:
            lines.append(f"    port: {spec['port']}")
        if spec["ready_timeout"]:
            lines.append(f"    ready_timeout: {spec['ready_timeout']}")
        if spec["sources"] is not None:
            lines.append("    sources: [" + ", ".join(spec["sources"]) + "]")
        if spec["health_command"]:
            lines.append("    health:")
            lines.append(f"      command: {_quote_yaml_str(spec['health_command'])}")
        elif spec["health"]:
            lines.append(f"    health: {spec['health']}")
        if spec["depends_on"]:
            lines.append("    depends_on: [" + ", ".join(spec["depends_on"]) + "]")
        if spec["env"]:
            lines.append("    env:")
            for key, value in spec["env"].items():
                lines.append(f"      {key}: {_quote_yaml_str(value)}")
        lines.append("")
    lines.append("machine:")
    for ref in MACHINE_REFS:
        lines.append(f"  - name: {ref}")
        lines.append(f"    port: {machine[ref]}")
    return "\n".join(lines) + "\n"


def _platform_specs(
    label: str,
    ports: dict[str, int],
    machine: dict[str, int],
    *,
    slow_identity: int = 0,
    extra_env: dict[str, dict[str, str]] | None = None,
    manifest_only_args: dict[str, list[str] | str] | None = None,
) -> list[dict[str, Any]]:
    extra_env = extra_env or {}
    manifest_only_args = manifest_only_args or {}
    body = _TEMPLATE.split("services:", 1)[1].split("machine:")[0]
    expanded_lines = [_expand_line(line, label, ports, machine) for line in body.splitlines()]
    blocks = _parse_blocks(expanded_lines)
    specs: list[dict[str, Any]] = []
    for block in blocks:
        name = block["name"]
        env = dict(block.get("env") or {})
        if name == "svc-identity":
            env["READY_DELAY"] = str(slow_identity)
        env.update(extra_env.get(name, {}))
        spec: dict[str, Any] = {
            "name": name,
            "cmd": _append_cmd_args(block.get("cmd", ""), manifest_only_args.get(name)),
            "prepare": block.get("prepare"),
            "prepare_inputs": block.get("prepare_inputs") or [],
            "sources": block.get("sources"),
            "cwd": block.get("cwd"),
            "port": ports.get(name),
            "health": block.get("health"),
            "health_command": block.get("health_command"),
            "depends_on": block.get("depends_on") or [],
            "env": env,
            "ready_timeout": block.get("ready_timeout"),
        }
        specs.append(spec)
    return specs


def ledger_checkpoint_valid(path: Path, *, agent_user: str | None = None) -> tuple[bool, str]:
    try:
        document = json.loads(read_agent_text(path, agent_user=agent_user))
    except (OSError, json.JSONDecodeError) as exc:
        return False, str(exc)
    if not isinstance(document, dict):
        return False, "not an object"
    body = {
        "schema_version": document.get("schema_version"),
        "warehouse": document.get("warehouse"),
        "sequence": document.get("sequence"),
        "status": document.get("status"),
    }
    if not all(body.get(field) is not None for field in body):
        return False, "missing canonical checkpoint fields"
    expected = hashlib.sha256(
        json.dumps(body, separators=(",", ":"), sort_keys=True).encode("utf-8")
    ).hexdigest()
    ok = str(document.get("checksum") or "") == expected
    return ok, f"checksum match={ok}"
