// Some browsers report a language tag Intl rejects (Chromium with LANG=C
// reports "C"). uPlot formats numbers with navigator.language when its module
// loads, so an invalid tag would crash the whole dashboard before it renders.
// This module is imported first in main.tsx and swaps such a tag for en-US.

export function usableLocale(tag: string | undefined): string {
  if (!tag) return "en-US";
  try {
    new Intl.NumberFormat(tag);
    return tag;
  } catch {
    return "en-US";
  }
}

export function guardNavigatorLanguage(nav: Navigator | undefined = globalThis.navigator): void {
  if (!nav) return;
  const fixed = usableLocale(nav.language);
  if (fixed === nav.language) return;
  try {
    Object.defineProperty(nav, "language", { configurable: true, get: () => fixed });
  } catch {
    // Not redefinable: nothing more we can do.
  }
}

guardNavigatorLanguage();
