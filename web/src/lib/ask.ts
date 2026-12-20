import type { AskAnswer } from "../api/types";

/** Compact one-line view of a tool call's input, e.g. `service=pay from=now-2h`. */
export function toolInputSummary(input: unknown, max = 160): string {
  if (!input || typeof input !== "object" || Array.isArray(input)) return "";
  const parts = Object.entries(input as Record<string, unknown>)
    .filter(([, v]) => v !== "" && v !== null && v !== undefined && v !== false)
    .map(([k, v]) => `${k}=${typeof v === "string" ? v : JSON.stringify(v)}`);
  const s = parts.join(" ");
  return s.length > max ? s.slice(0, max - 1) + "…" : s;
}

/** Explains why an answer stopped early, if it did. */
export function askStopNote(a: Pick<AskAnswer, "stopped">): string | null {
  switch (a.stopped) {
    case "max_steps":
      return "Stopped at the query limit for one question (server.ai.ask_max_steps); the answer may be incomplete.";
    case "token_budget":
      return "Stopped at the token budget for one question (server.ai.ask_token_budget); the answer may be incomplete.";
    default:
      return null;
  }
}
