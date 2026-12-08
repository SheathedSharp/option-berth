// Pi / OMP Oberth hook extension (post-tool + stop).
import { spawnSync } from "node:child_process";
import { basename } from "node:path";

export interface OberthHookMeta {
  sessionId?: string;
  cwd?: string;
}

export function recordPostToolWithOberth(
  host: "pi" | "omp",
  toolName: string,
  meta: OberthHookMeta = {},
) {
  const payload = JSON.stringify({
    session_id: meta.sessionId,
    cwd: meta.cwd ?? process.cwd(),
    tool_name: toolName,
    hook_event_name: "PostToolUse",
  });
  spawnSync("oberth", ["hook", "post-tool", "--host", host], {
    input: payload,
    encoding: "utf-8",
    windowsHide: true,
  });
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
      typeof parsed.followup_message === "string" ? parsed.followup_message : undefined;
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

function extensionHost(pi: any): "pi" | "omp" {
  const cwd = process.cwd().replace(/\\/g, "/");
  if (cwd.includes("/.omp/")) {
    return "omp";
  }
  return "pi";
}

export default function (pi: any) {
  if (!pi || typeof pi.on !== "function") {
    return;
  }
  const host = extensionHost(pi);
  let stopFollowupInFlight = false;

  pi.on("tool_result", async (event: any, ctx: any) => {
    const toolName = String(event?.toolName ?? "");
    recordPostToolWithOberth(host, toolName, metaFor(ctx));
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