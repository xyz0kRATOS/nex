import { describe, expect, it } from "vitest";
import { guardNavigatorLanguage, usableLocale } from "./intlGuard";

describe("usableLocale", () => {
  it("keeps valid tags and replaces invalid or missing ones", () => {
    expect(usableLocale("de-DE")).toBe("de-DE");
    expect(usableLocale("C")).toBe("en-US");
    expect(usableLocale("")).toBe("en-US");
    expect(usableLocale(undefined)).toBe("en-US");
  });

  it("patches a navigator whose language Intl rejects", () => {
    const nav = { language: "C" } as unknown as Navigator;
    guardNavigatorLanguage(nav);
    expect(nav.language).toBe("en-US");
    expect(() => new Intl.NumberFormat(nav.language)).not.toThrow();
    const ok = { language: "fr-FR" } as unknown as Navigator;
    guardNavigatorLanguage(ok);
    expect(ok.language).toBe("fr-FR");
  });
});
