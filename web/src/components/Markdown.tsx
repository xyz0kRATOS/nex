import { Fragment } from "react";
import { parseBlocks, type Inline } from "../lib/markdown";

function Inlines({ parts }: { parts: Inline[] }) {
  return (
    <>
      {parts.map((p, i) => {
        switch (p.t) {
          case "bold":
            return <strong key={i}>{p.v}</strong>;
          case "code":
            return (
              <code key={i} className="mono">
                {p.v}
              </code>
            );
          case "link":
            return (
              <a key={i} href={p.href} target="_blank" rel="noopener noreferrer nofollow">
                {p.v}
              </a>
            );
          default:
            return <Fragment key={i}>{p.v}</Fragment>;
        }
      })}
    </>
  );
}

/** Renders notes and model output safely (text nodes only, no HTML). */
export function Markdown({ text, className }: { text: string; className?: string }) {
  return (
    <div className={`md ${className ?? ""}`}>
      {parseBlocks(text).map((b, i) =>
        b.t === "ul" ? (
          <ul key={i}>
            {b.items.map((it, j) => (
              <li key={j}>
                <Inlines parts={it} />
              </li>
            ))}
          </ul>
        ) : (
          <p key={i}>
            {b.lines.map((l, j) => (
              <Fragment key={j}>
                {j > 0 && <br />}
                <Inlines parts={l} />
              </Fragment>
            ))}
          </p>
        ),
      )}
    </div>
  );
}
