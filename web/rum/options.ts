import type { Options } from "./rum";

/** Options from the script tag's data-* attributes, if it has a key. */
export function optionsFrom(s: HTMLScriptElement | null): Options | undefined {
  const d = s?.dataset;
  if (!d?.key) return;
  const list = (v?: string) =>
    v
      ?.split(",")
      .map((x) => x.trim())
      .filter(Boolean);
  return {
    key: d.key,
    endpoint: d.endpoint,
    sampleRate: d.sampleRate ? Number(d.sampleRate) : undefined,
    traceOrigins: list(d.traceOrigins),
    trackFetch: d.trackFetch !== "false",
    respectDnt: d.respectDnt !== "false",
    disabled: "disable" in d,
  };
}
