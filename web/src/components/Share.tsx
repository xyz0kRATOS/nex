import { useState } from "react";
import { useLocation, useRouter } from "@tanstack/react-router";
import { buildUrl } from "../api/client";
import { useSearchParams } from "../lib/hooks";
import { shareUrl } from "../lib/share";

/** Copies a link to the current view with the time range pinned to absolute times. */
export function CopyLinkButton() {
  const router = useRouter();
  const loc = useLocation();
  const search = useSearchParams();
  const [copied, setCopied] = useState(false);
  const copy = async () => {
    const url = shareUrl(window.location.origin, loc.pathname, search, Date.now(), (s) =>
      router.options.stringifySearch(s),
    );
    try {
      await navigator.clipboard.writeText(url);
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    } catch {
      window.prompt("Copy this link", url);
    }
  };
  return (
    <button
      className="btn"
      title="Copy a link to this view (relative ranges become absolute)"
      onClick={() => void copy()}
    >
      {copied ? "✓ Copied" : "🔗 Copy link"}
    </button>
  );
}

type Params = Record<string, string | number | boolean | undefined | null>;

/** CSV and JSON download links for an API list endpoint (format=csv|json). */
export function ExportLinks({ path, params }: { path: string; params: Params }) {
  return (
    <span className="btn-group" title="Download">
      <a className="btn" href={buildUrl(path, { ...params, format: "csv" })} download>
        ⤓ CSV
      </a>
      <a className="btn" href={buildUrl(path, { ...params, format: "json" })} download>
        JSON
      </a>
    </span>
  );
}
