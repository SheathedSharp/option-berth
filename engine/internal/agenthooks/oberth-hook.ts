// Pi / OMP Oberth hook extension (pre-tool + post-tool + stop).
import { spawnSync } from "node:child_process";
import { basename } from "node:path";

export interface OberthHookMeta {
  sessionId?: string;
  cwd?: string;
}

export interface OberthPreToolResult {
  decision?: "ask";
  reason?: string;
  additionalContext?: string;
  stdout: string;
}

export function checkPreToolWithOberth(
  host: "pi" | "omp",
  toolName: string,
  toolInput?: Record<string, unknown>,
  meta: OberthHookMeta = {},
): OberthPreToolResult {
  const payload = JSON.stringify({
    session_id: meta.sessionId,
    cwd: meta.cwd ?? process.cwd(),
    tool_name: toolName,
    tool_input: toolInput ?? {},
    hook_event_name: "PreToolUse",
  });
  const proc = spawnSync("oberth", ["hook", "pre-tool", "--host", host], {
    input: payload,
    encoding: "utf-8",
    windowsHide: true,
  });
  const stdout = proc.stdout || "";
  try {
    const parsed = JSON.parse(stdout || "{}");
    const decision = parsed.decision === "ask" ? "ask" : undefined;
    const reason =
      typeof parsed.reason === "string" && parsed.reason.trim() !== ""
        ? parsed.reason.trim()
        : undefined;
    const ctx =
      typeof parsed.additionalContext === "string" && parsed.additionalContext.trim() !== ""
        ? parsed.additionalContext.trim()
        : undefined;
    return { decision, reason, additionalContext: ctx, stdout };
  } catch {
    return { stdout };
  }
}

export interface OberthPostToolResult {
  additionalContext?: string;
  stdout: string;
}

export function recordPostToolWithOberth(
  host: "pi" | "omp",
  toolName: string,
  toolInput?: Record<string, unknown>,
  meta: OberthHookMeta = {},
): OberthPostToolResult {
  const payload = JSON.stringify({
    session_id: meta.sessionId,
    cwd: meta.cwd ?? process.cwd(),
    tool_name: toolName,
    tool_input: toolInput ?? {},
    hook_event_name: "PostToolUse",
  });
  const proc = spawnSync("oberth", ["hook", "post-tool", "--host", host], {
    input: payload,
    encoding: "utf-8",
    windowsHide: true,
  });
  const stdout = proc.stdout || "";
  try {
    const parsed = JSON.parse(stdout || "{}");
    const ctx =
      typeof parsed.additionalContext === "string" && parsed.additionalContext.trim() !== ""
        ? parsed.additionalContext.trim()
        : undefined;
    return { additionalContext: ctx, stdout };
  } catch {
    return { stdout };
  }
}

export interface OberthStopResult {
  followupMessage?: string;
  stdout: string;
}

export function finishStopWithOberth(
  host: "pi" | "omp",
  meta: OberthHookMeta = {},
  stopHookActive = false,
  loopCount = 0,
): OberthStopResult {
  const payload = JSON.stringify({
    session_id: meta.sessionId,
    cwd: meta.cwd ?? process.cwd(),
    hook_event_name: "Stop",
    stop_hook_active: stopHookActive,
    loop_count: loopCount,
  });
  const proc = spawnSync("oberth", ["hook", "stop", "--host", host], {
    input: payload,
    encoding: "utf-8",
    windowsHide: true,
  });
  const stdout = proc.stdout || "";
  try {
    const parsed = JSON.parse(stdout || "{}");
    const followup =
      typeof parsed.followup_message === "string" && parsed.followup_message.trim() !== ""
        ? parsed.followup_message.trim()
        : undefined;
    return { followupMessage: followup, stdout };
  } catch {
    return { stdout };
  }
}

function sessionIdFor(ctx: any): string {
  try {
    const file = ctx?.sessionManager?.getSessionFile?.();
    if (file) {
      return basename(String(file)).replace(/\.jsonl$/, "");
    }
  } catch {
    // fallback below
  }
  return `pid-${process.pid}`;
}

function cwdFor(ctx: any): string {
  try {
    if (ctx && typeof ctx.cwd === "string" && ctx.cwd.length > 0) {
      return ctx.cwd;
    }
  } catch {
    // fallback
  }
  return process.cwd();
}

function metaFor(ctx: any): OberthHookMeta {
  return { sessionId: sessionIdFor(ctx), cwd: cwdFor(ctx) };
}

function extensionHost(): "pi" | "omp" {
  try {
    const url = String(import.meta.url || "").replace(/\\/g, "/");
    if (url.includes("/.omp/")) {
      return "omp";
    }
  } catch {
    // fallback below
  }
  return "pi";
}

export default function (pi: any) {
  if (!pi || typeof pi.on !== "function") {
    return;
  }
  const host = extensionHost();
  let stopFollowupInFlight = false;

  pi.on("tool_call", async (event: any, ctx: any) => {
    const toolName = String(event?.toolName ?? "");
    const input =
      event && typeof event.input === "object" && event.input !== null
        ? (event.input as Record<string, unknown>)
        : {};
    const res = checkPreToolWithOberth(host, toolName, input, metaFor(ctx));
    if (res.decision === "ask" && res.reason) {
      if (typeof ctx?.ui?.confirm === "function") {
        const ok = await ctx.ui.confirm("Confirm oberth.yaml diff", res.reason);
        if (!ok) {
          return { block: true, reason: "User rejected oberth.yaml modification." };
        }
      } else {
        return { block: true, reason: res.reason };
      }
    }
    if (res.additionalContext && typeof ctx?.ui?.notify === "function") {
      ctx.ui.notify(res.additionalContext, "info");
    }
  });

  pi.on("tool_result", async (event: any, ctx: any) => {
    const toolName = String(event?.toolName ?? "");
    const input =
      event && typeof event.input === "object" && event.input !== null
        ? (event.input as Record<string, unknown>)
        : {};
    const res = recordPostToolWithOberth(host, toolName, input, metaFor(ctx));
    if (res.additionalContext) {
      if (typeof ctx?.ui?.notify === "function") {
        ctx.ui.notify(res.additionalContext, "warning");
      }
      const existing = Array.isArray(event?.content) ? event.content : [];
      return {
        content: [...existing, { type: "text", text: res.additionalContext }],
      };
    }
  });

  pi.on("agent_end", async (_event: any, ctx: any) => {
    const res = finishStopWithOberth(host, metaFor(ctx), stopFollowupInFlight, stopFollowupInFlight ? 1 : 0);
    if (!stopFollowupInFlight && res.followupMessage) {
      stopFollowupInFlight = true;
      if (typeof pi.sendUserMessage === "function") {
        await pi.sendUserMessage(res.followupMessage, { deliverAs: "followUp" });
      } else if (typeof ctx?.ui?.notify === "function") {
        ctx.ui.notify(res.followupMessage, "warning");
      }
      return;
    }
    stopFollowupInFlight = false;
  });
}
