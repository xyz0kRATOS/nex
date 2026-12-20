// A tiny, safe subset of markdown for notes and model-written text:
// paragraphs, "- " lists, **bold**, `code` and bare http(s) links. It
// produces data, never HTML: the Markdown component renders it as React text
// nodes, so nothing in the source can inject markup or script.

export type Inline =
  | { t: "text"; v: string }
  | { t: "bold"; v: string }
  | { t: "code"; v: string }
  | { t: "link"; v: string; href: string };

export type Block = { t: "p"; lines: Inline[][] } | { t: "ul"; items: Inline[][] };

/** Returns the URL if it is an absolute http(s) link, else null. */
export function safeHref(raw: string): string | null {
  try {
    const u = new URL(raw);
    return u.protocol === "http:" || u.protocol === "https:" ? u.href : null;
  } catch {
    return null;
  }
}

const INLINE = /\*\*([^*\n]+)\*\*|`([^`\n]+)`|(https?:\/\/[^\s<>"'`]+)/g;

export function parseInline(s: string): Inline[] {
  const out: Inline[] = [];
  let last = 0;
  const push = (v: string) => {
    if (!v) return;
    const prev = out[out.length - 1];
    if (prev?.t === "text") prev.v += v;
    else out.push({ t: "text", v });
  };
  for (const m of s.matchAll(INLINE)) {
    push(s.slice(last, m.index));
    if (m[1] !== undefined) out.push({ t: "bold", v: m[1] });
    else if (m[2] !== undefined) out.push({ t: "code", v: m[2] });
    else {
      // Trailing punctuation belongs to the sentence, not the link.
      const raw = m[3]!.replace(/[.,;:!?)\]]+$/, "");
      const href = safeHref(raw);
      if (href) out.push({ t: "link", v: raw, href });
      else push(raw);
      push(m[3]!.slice(raw.length));
    }
    last = m.index + m[0].length;
  }
  push(s.slice(last));
  return out;
}

const BULLET = /^\s*[-*•]\s+/;

export function parseBlocks(src: string): Block[] {
  const blocks: Block[] = [];
  let cur: Block | null = null;
  for (const line of src.replace(/\r\n?/g, "\n").split("\n")) {
    if (!line.trim()) {
      cur = null;
      continue;
    }
    if (BULLET.test(line)) {
      if (cur?.t !== "ul") {
        cur = { t: "ul", items: [] };
        blocks.push(cur);
      }
      cur.items.push(parseInline(line.replace(BULLET, "")));
      continue;
    }
    if (cur?.t !== "p") {
      cur = { t: "p", lines: [] };
      blocks.push(cur);
    }
    cur.lines.push(parseInline(line.trim()));
  }
  return blocks;
}
