/**
 * A BCP 47 tag Intl accepts, from a browser-reported one. Chromium on Linux
 * with LANG=C (containers, CI runners, kiosks) reports "en-US@posix", which
 * Intl rejects; uPlot formats numbers with navigator.language when it is
 * imported, so a bad tag left the whole dashboard blank.
 */
export function safeLocale(tag: string | undefined): string {
  for (const t of [tag, tag?.split(/[@.]/)[0]]) {
    if (!t) continue;
    try {
      const [canonical] = Intl.getCanonicalLocales(t);
      if (canonical) return canonical;
    } catch {
      // try the next candidate
    }
  }
  return "en-US";
}

/** Replaces navigator.language with safeLocale(navigator.language) when they differ. */
export function guardNavigatorLanguage(nav: { language: string } | undefined): void {
  if (!nav) return;
  const fixed = safeLocale(nav.language);
  if (fixed !== nav.language) Object.defineProperty(nav, "language", { value: fixed, configurable: true });
}
