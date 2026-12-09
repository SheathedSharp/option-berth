from __future__ import annotations

import dataclasses
import json
from pathlib import Path
from typing import Any

from oberth_eval.models import TokenUsage

ACTION_ITEM_TYPES = {
    "command_execution", "file_change", "mcp_tool_call", "web_search",
    "patch", "apply_patch", "computer_call", "computer_use",
}
def _json_lines(path: Path) -> list[Any]:
    text = path.read_text(encoding="utf-8", errors="replace") if path.exists() else ""
    objects: list[Any] = []
    for line in text.splitlines():
        line = line.strip()
        if not line:
            continue
        try:
            objects.append(json.loads(line))
        except json.JSONDecodeError:
            continue
    if objects:
        return objects
    try:
        doc = json.loads(text)
    except json.JSONDecodeError:
        return []
    return doc if isinstance(doc, list) else [doc]
@dataclasses.dataclass(frozen=True)
class AgentTrace:
    """What an agent's own event stream says about its run.

    ``error`` is the agent's verdict that the run failed, read from the stream
    rather than inferred from the exit code. It lives in the same value as
    ``steps`` and ``final`` so a caller cannot take the scored fields and
    silently drop the diagnosis: an agent that reports "API Error:
    400 ..." after eight tool calls did fail, and a harness that counts only
    exit codes records it as a clean run that happened to finish early.

    ``steps is None`` means the stream was unreadable — a different fact from
    "the agent took no action", which is ``steps == 0``.
    """

    steps: int | None
    final: str | None
    error: str | None = None
    # Provider-reported consumption for the whole run. ``None`` means the
    # stream did not say, which is a different fact from a zero-token run.
    tokens: TokenUsage | None = None
def _error_text(value: Any) -> str | None:
    """Render whatever shape a provider uses for an error as one line."""
    if isinstance(value, str):
        return value.strip() or None
    if isinstance(value, dict):
        for key in ("message", "error", "detail"):
            text = _error_text(value.get(key))
            if text:
                return text
    return None
def _token_int(value: Any) -> int | None:
    if isinstance(value, bool):
        return None
    if isinstance(value, int):
        return value
    if isinstance(value, float):
        return int(value)
    return None
def _token_float(value: Any) -> float | None:
    if isinstance(value, bool):
        return None
    if isinstance(value, (int, float)):
        return float(value)
    return None
def _first_token(*values: Any) -> int | None:
    """The first counter that was actually reported.

    ``0 or x`` would silently skip a real zero, so presence is decided by the
    type check rather than by truthiness.
    """
    for value in values:
        number = _token_int(value)
        if number is not None:
            return number
    return None
def _first_float(*values: Any) -> float | None:
    """The first float counter that was actually reported (preserves 0.0)."""
    for value in values:
        number = _token_float(value)
        if number is not None:
            return number
    return None
def token_usage(usage: Any) -> TokenUsage | None:
    """Normalize one provider usage object; ``None`` when it is not an object.

    The two protocols name the cache counters differently (Anthropic
    ``cache_read_input_tokens`` / ``cache_creation_input_tokens``, OpenAI
    ``cached_input_tokens``), so both spellings are read here and the meaning
    of each counter is fixed once.
    """
    if not isinstance(usage, dict):
        return None
    tokens = TokenUsage(
        input_tokens=_first_token(usage.get("input_tokens")),
        output_tokens=_first_token(usage.get("output_tokens")),
        cache_read_tokens=_first_token(
            usage.get("cache_read_input_tokens"),
            usage.get("cache_read_tokens"),
            usage.get("cached_input_tokens"),
        ),
        cache_write_tokens=_first_token(
            usage.get("cache_creation_input_tokens"),
            usage.get("cache_write_tokens"),
        ),
        cost_usd=_first_float(usage.get("total_cost_usd"), usage.get("cost_usd")),
    )
    return tokens if tokens.has_data() else None
def sum_tokens(items: list[TokenUsage | None]) -> TokenUsage | None:
    """Add up per-event usage records, keeping unreported fields unreported."""
    present = [item for item in items if item is not None]
    if not present:
        return None

    def total(attribute: str) -> int | float | None:
        values = [
            getattr(item, attribute) for item in present
            if getattr(item, attribute) is not None
        ]
        return sum(values) if values else None

    return TokenUsage(
        input_tokens=total("input_tokens"),
        output_tokens=total("output_tokens"),
        cache_read_tokens=total("cache_read_tokens"),
        cache_write_tokens=total("cache_write_tokens"),
        total_tokens=total("total_tokens"),
        cost_usd=total("cost_usd"),
    )
def _anthropic_total(tokens: TokenUsage) -> TokenUsage:
    """Total tokens for an Anthropic-shaped usage object.

    ``input_tokens`` there excludes everything that was read from or written to
    the prompt cache, so a total that only adds input and output understates a
    long cached conversation by an order of magnitude.
    """
    if tokens.input_tokens is None and tokens.output_tokens is None:
        return tokens
    tokens.total_tokens = (
        (tokens.input_tokens or 0) + (tokens.output_tokens or 0)
        + (tokens.cache_read_tokens or 0) + (tokens.cache_write_tokens or 0)
    )
    return tokens
def _openai_total(tokens: TokenUsage) -> TokenUsage:
    """Total tokens for an OpenAI-shaped usage object.

    ``cached_input_tokens`` is a *subset* of ``input_tokens`` there, so adding
    it again would double count the cached prefix.
    """
    if tokens.input_tokens is None and tokens.output_tokens is None:
        return tokens
    tokens.total_tokens = (tokens.input_tokens or 0) + (tokens.output_tokens or 0)
    return tokens
def _model_usage_tokens(raw: Any) -> TokenUsage | None:
    """Parse Claude Code's session-cumulative ``modelUsage`` map (or flat dict).

    Claude Code emits ``modelUsage`` keyed by model name with camelCase
    counters (``inputTokens``, ``outputTokens``, ``cacheReadInputTokens``,
    ``cacheCreationInputTokens``, ``costUSD``) representing cumulative session
    totals across all turns and Stop-hook continuations.
    """
    if not isinstance(raw, dict) or not raw:
        return None
    flat = token_usage(raw)
    if flat is not None:
        return _anthropic_total(flat)
    per_model: list[TokenUsage] = []
    for entry in raw.values():
        if not isinstance(entry, dict):
            continue
        item = TokenUsage(
            input_tokens=_first_token(entry.get("inputTokens"), entry.get("input_tokens")),
            output_tokens=_first_token(entry.get("outputTokens"), entry.get("output_tokens")),
            cache_read_tokens=_first_token(
                entry.get("cacheReadInputTokens"),
                entry.get("cache_read_input_tokens"),
                entry.get("cache_read_tokens"),
            ),
            cache_write_tokens=_first_token(
                entry.get("cacheCreationInputTokens"),
                entry.get("cache_creation_input_tokens"),
                entry.get("cache_write_tokens"),
            ),
            cost_usd=_first_float(entry.get("costUSD"), entry.get("total_cost_usd"), entry.get("cost_usd")),
        )
        if item.has_data():
            per_model.append(_anthropic_total(item))
    if not per_model:
        return None
    merged = sum_tokens(per_model)
    return _anthropic_total(merged) if merged is not None else None


def parse_claude(path: Path) -> AgentTrace:
    steps = 0
    final = None
    error = None
    parsed = False
    result_usages: list[TokenUsage] = []
    latest_model_usage: TokenUsage | None = None
    latest_total_cost: float | None = None
    assistant_tokens: list[TokenUsage | None] = []
    seen_messages: set[str] = set()
    last_assistant_id: str | None = None
    last_assistant_texts: list[str] = []
    last_assistant_has_tool = False
    pre_stop_answers: list[str] = []
    for obj in _json_lines(path):
        if not isinstance(obj, dict):
            continue
        parsed = True
        if obj.get("type") == "assistant":
            message = obj.get("message") or {}
            message_id = str(message.get("id") or "")
            if not message_id or message_id != last_assistant_id:
                last_assistant_id = message_id
                last_assistant_texts = []
                last_assistant_has_tool = False
            for block in message.get("content") or []:
                if not isinstance(block, dict):
                    continue
                if block.get("type") == "tool_use":
                    steps += 1
                    last_assistant_has_tool = True
                elif block.get("type") == "text" and isinstance(block.get("text"), str) and block["text"].strip():
                    last_assistant_texts.append(block["text"])
            # Fallback telemetry: one usage record per assistant message, with
            # the same message replayed once per turn, so the id dedupes it.
            if not message_id or message_id not in seen_messages:
                seen_messages.add(message_id)
                use = token_usage(message.get("usage"))
                if use is not None:
                    assistant_tokens.append(_anthropic_total(use))
        elif obj.get("type") == "user":
            for block in (obj.get("message") or {}).get("content") or []:
                if isinstance(block, dict) and block.get("type") == "text":
                    if str(block.get("text") or "").lstrip().startswith("Stop hook feedback:"):
                        if last_assistant_texts and not last_assistant_has_tool:
                            candidate = "\n".join(last_assistant_texts)
                            if candidate.strip() and not any(
                                prev.strip() == candidate.strip() for prev in pre_stop_answers
                            ):
                                pre_stop_answers.append(candidate)
                        break
            last_assistant_id = None
            last_assistant_texts = []
            last_assistant_has_tool = False
        elif obj.get("type") == "result":
            if isinstance(obj.get("result"), str):
                final = obj["result"]
            # The result event carries the agent's own pass/fail verdict. An
            # agent that hit an upstream 400 still prints a `result` line, so
            # reading only its text turns the error message into the answer.
            if obj.get("is_error"):
                error = _error_text(obj.get("error")) or _error_text(obj.get("result")) or "agent reported an error"
            use = token_usage(obj.get("usage"))
            if use is not None:
                result_usages.append(_anthropic_total(use))
            model_use = _model_usage_tokens(obj.get("modelUsage"))
            if model_use is not None:
                latest_model_usage = model_use
            cost = _token_float(obj.get("total_cost_usd"))
            if cost is not None:
                latest_total_cost = cost
    if pre_stop_answers:
        tail = final or ""
        kept = [ans for ans in pre_stop_answers if ans.strip() and ans.strip() not in tail]
        parts = kept + ([final] if final and final.strip() else [])
        final = "\n\n".join(parts) if parts else final
    result_tokens: TokenUsage | None = None
    if latest_model_usage is not None and latest_model_usage.total_tokens is not None:
        result_tokens = latest_model_usage
    elif result_usages:
        merged_segments = sum_tokens(result_usages)
        if merged_segments is not None:
            result_tokens = _anthropic_total(merged_segments)
    if latest_total_cost is not None:
        if result_tokens is None:
            result_tokens = TokenUsage()
        result_tokens.cost_usd = latest_total_cost
    assistant_fallback = sum_tokens(assistant_tokens)
    if result_tokens is not None and result_tokens.total_tokens is None and assistant_fallback is not None:
        # A `result` line that carries only `total_cost_usd` must not drop the
        # per-message token counts already accumulated from assistant turns.
        if result_tokens.cost_usd is not None:
            assistant_fallback.cost_usd = result_tokens.cost_usd
        tokens = assistant_fallback
    else:
        tokens = result_tokens or assistant_fallback
    return AgentTrace(steps if parsed else None, final, error, tokens)
def parse_codex(path: Path) -> AgentTrace:
    steps = 0
    final = None
    terminal_error = None
    transient_error = None
    parsed = False
    seen: set[str] = set()
    tokens: list[TokenUsage | None] = []
    trailing_messages: list[str] = []
    objects = _json_lines(path)
    completed_ids = {
        str((obj.get("item") or {}).get("id"))
        for obj in objects
        if isinstance(obj, dict) and obj.get("type") == "item.completed"
    }
    for obj in objects:
        if not isinstance(obj, dict):
            continue
        parsed = True
        item = obj.get("item") if isinstance(obj.get("item"), dict) else {}
        item_type = item.get("type")
        item_id = str(item.get("id") or "")
        event_type = obj.get("type")
        if event_type in ("item.started", "item.completed") and item_type in ACTION_ITEM_TYPES:
            trailing_messages.clear()
        if event_type == "item.completed":
            if item_type in ACTION_ITEM_TYPES:
                steps += 1
            if item_type == "agent_message" and isinstance(item.get("text"), str):
                final = item["text"]
                stripped = item["text"].strip()
                if stripped and (not trailing_messages or trailing_messages[-1].strip() != stripped):
                    trailing_messages.append(item["text"])
        elif event_type == "item.started" and item_type in ACTION_ITEM_TYPES:
            if item_id and item_id in completed_ids:
                continue
            if item_id and item_id in seen:
                continue
            seen.add(item_id)
            steps += 1
        elif event_type == "turn.completed":
            transient_error = None
            if isinstance(obj.get("message"), str):
                if not trailing_messages:
                    final = obj["message"]
                else:
                    msg = obj["message"]
                    if msg.strip() and (not trailing_messages or trailing_messages[-1].strip() != msg.strip()):
                        trailing_messages.append(msg)
            use = token_usage(obj.get("usage"))
            if use is not None:
                cost = _token_float(obj.get("total_cost_usd"))
                if cost is None:
                    cost = _token_float(obj.get("cost_usd"))
                if cost is not None:
                    use.cost_usd = cost
                tokens.append(_openai_total(use))
        elif event_type in ("turn.failed", "error", "stream_error"):
            # Codex reports a failed turn as its own event rather than a
            # non-zero exit with no steps, so the failure has to be read here.
            # Mid-turn reconnect errors are transient until turn.completed clears them.
            msg = _error_text(obj) or _error_text(item) or "agent reported a failed turn"
            if event_type == "turn.failed":
                terminal_error = msg
            elif msg.strip().lower().startswith("reconnecting"):
                transient_error = msg
            else:
                terminal_error = msg
    if trailing_messages:
        final = "\n\n".join(trailing_messages)
    error = terminal_error or transient_error
    return AgentTrace(steps if parsed else None, final, error, sum_tokens(tokens))


_MCP_CLAUDE_PREFIXES = ("mcp__option-berth__", "mcp__option_berth__")
_MCP_CODEX_SERVERS = frozenset({"option-berth", "option_berth"})


def _payload_bytes(value: Any) -> int:
    if value is None:
        return 0
    if isinstance(value, str):
        return len(value.encode("utf-8"))
    try:
        return len(json.dumps(value, ensure_ascii=False).encode("utf-8"))
    except (TypeError, ValueError):
        return len(str(value).encode("utf-8"))


def _strip_mcp_tool_name(name: str) -> str | None:
    for prefix in _MCP_CLAUDE_PREFIXES:
        if name.startswith(prefix):
            return name[len(prefix):]
    return None


def extract_mcp_telemetry(path: Path, agent_id: str) -> dict[str, Any]:
    """Count option-berth MCP tool calls and response bytes from a provider trace."""
    tools: dict[str, int] = {}
    calls = 0
    response_bytes = 0
    objects = _json_lines(path)

    if agent_id == "claude":
        tool_ids: dict[str, str] = {}
        seen_use_ids: set[str] = set()
        seen_result_ids: set[str] = set()
        for obj in objects:
            if not isinstance(obj, dict):
                continue
            kind = obj.get("type")
            if kind == "assistant":
                for block in (obj.get("message") or {}).get("content") or []:
                    if not isinstance(block, dict) or block.get("type") != "tool_use":
                        continue
                    short = _strip_mcp_tool_name(str(block.get("name") or ""))
                    if not short:
                        continue
                    use_id = str(block.get("id") or "")
                    if use_id and use_id in seen_use_ids:
                        continue
                    if use_id:
                        seen_use_ids.add(use_id)
                        tool_ids[use_id] = short
                    calls += 1
                    tools[short] = tools.get(short, 0) + 1
            elif kind == "user":
                for block in (obj.get("message") or {}).get("content") or []:
                    if not isinstance(block, dict) or block.get("type") != "tool_result":
                        continue
                    use_id = str(block.get("tool_use_id") or "")
                    if not use_id or use_id not in tool_ids or use_id in seen_result_ids:
                        continue
                    seen_result_ids.add(use_id)
                    response_bytes += _payload_bytes(block.get("content"))
    elif agent_id == "codex":
        completed_ids = {
            str((obj.get("item") or {}).get("id"))
            for obj in objects
            if isinstance(obj, dict) and obj.get("type") == "item.completed"
        }
        seen_ids: set[str] = set()
        for obj in objects:
            if not isinstance(obj, dict):
                continue
            event_type = obj.get("type")
            if event_type not in ("item.completed", "item.started"):
                continue
            item = obj.get("item")
            if not isinstance(item, dict) or item.get("type") != "mcp_tool_call":
                continue
            item_id = str(item.get("id") or "")
            if event_type == "item.started" and item_id and item_id in completed_ids:
                continue
            if item_id:
                if item_id in seen_ids:
                    continue
                seen_ids.add(item_id)
            server = str(item.get("server") or "")
            tool_name = str(item.get("tool") or item.get("name") or "")
            if server not in _MCP_CODEX_SERVERS and not tool_name.startswith("oberth_"):
                continue
            short = _strip_mcp_tool_name(tool_name) or tool_name or "unknown"
            calls += 1
            tools[short] = tools.get(short, 0) + 1
            if "result" in item:
                response_bytes += _payload_bytes(item.get("result"))
            elif "error" in item:
                response_bytes += _payload_bytes(item.get("error"))

    return {
        "mcp_calls": calls,
        "mcp_tools": dict(sorted(tools.items())),
        "mcp_response_bytes": response_bytes,
    }
