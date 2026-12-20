import { describe, expect, it } from "vitest";
import { parseBlocks, parseInline, safeHref } from "./markdown";

describe("safeHref", () => {
  it("allows only absolute http(s) links", () => {
    expect(safeHref("https://wiki.example.com/pm?id=1")).toBe("https://wiki.example.com/pm?id=1");
    expect(safeHref("http://x.io")).toBe("http://x.io/");
    for (const bad of [
      "javascript:alert(1)",
      "JAVASCRIPT:alert(1)",
      "data:text/html,<b>",
      "/relative",
      "vbscript:x",
      "",
    ]) {
      expect(safeHref(bad)).toBeNull();
    }
  });
});

describe("parseInline", () => {
  it("finds bold, code and links and keeps the rest as text", () => {
    expect(parseInline("Roll back **payments** with `kubectl undo`, see https://x.io/pm.")).toEqual([
      { t: "text", v: "Roll back " },
      { t: "bold", v: "payments" },
      { t: "text", v: " with " },
      { t: "code", v: "kubectl undo" },
      { t: "text", v: ", see " },
      { t: "link", v: "https://x.io/pm", href: "https://x.io/pm" },
      { t: "text", v: "." },
    ]);
  });
  it("never turns markup into anything but text", () => {
    const parts = parseInline('<img src=x onerror="alert(1)"> <script>x</script> javascript:alert(1)');
    expect(parts).toEqual([
      { t: "text", v: '<img src=x onerror="alert(1)"> <script>x</script> javascript:alert(1)' },
    ]);
  });
  it("leaves unmatched markers alone", () => {
    expect(parseInline("a ** b ` c")).toEqual([{ t: "text", v: "a ** b ` c" }]);
  });
});

describe("parseBlocks", () => {
  it("groups paragraphs and lists", () => {
    const blocks = parseBlocks(
      "**What happened.** pay failed\nsecond line\n\n**Next steps**\n- roll back\n* check db\n\nend",
    );
    expect(blocks.map((b) => b.t)).toEqual(["p", "p", "ul", "p"]);
    expect(blocks[0]).toEqual({
      t: "p",
      lines: [
        [
          { t: "bold", v: "What happened." },
          { t: "text", v: " pay failed" },
        ],
        [{ t: "text", v: "second line" }],
      ],
    });
    expect(blocks[2]).toEqual({
      t: "ul",
      items: [[{ t: "text", v: "roll back" }], [{ t: "text", v: "check db" }]],
    });
  });
  it("handles CRLF and empty input", () => {
    expect(parseBlocks("a\r\nb")).toHaveLength(1);
    expect(parseBlocks("")).toEqual([]);
  });
});
