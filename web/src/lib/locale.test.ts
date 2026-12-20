import { describe, expect, it } from "vitest";
import { guardNavigatorLanguage, safeLocale } from "./locale";

describe("safeLocale", () => {
  it("keeps valid tags", () => {
    expect(safeLocale("en-US")).toBe("en-US");
    expect(safeLocale("de")).toBe("de");
  });
  it("strips POSIX modifiers and encodings", () => {
    expect(safeLocale("en-US@posix")).toBe("en-US");
    expect(safeLocale("fr-FR.UTF-8")).toBe("fr-FR");
  });
  it("falls back to en-US", () => {
    expect(safeLocale(undefined)).toBe("en-US");
    expect(safeLocale("")).toBe("en-US");
    expect(safeLocale("@@@")).toBe("en-US");
  });
  it("makes Intl.NumberFormat work with what Chromium reports under LANG=C", () => {
    expect(() => new Intl.NumberFormat("en-US@posix")).toThrow();
    const nav = { language: "en-US@posix" };
    guardNavigatorLanguage(nav);
    expect(nav.language).toBe("en-US");
    expect(new Intl.NumberFormat(nav.language).format(1234)).toBe("1,234");
  });
});
