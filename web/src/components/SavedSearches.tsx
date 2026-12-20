import { useEffect, useRef, useState, type FormEvent, type ReactNode } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "../api/client";
import type { SavedSearch } from "../api/types";
import { useMe } from "../lib/auth";
import { useRange, useSetSearch } from "../lib/hooks";
import { ErrorBox } from "./common";

/** A button with a popover that closes on outside clicks. */
function Popover({
  label,
  title,
  width,
  children,
}: {
  label: ReactNode;
  title?: string;
  width: number;
  children: (close: () => void) => ReactNode;
}) {
  const [open, setOpen] = useState(false);
  const box = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!open) return;
    const close = (e: MouseEvent) => {
      if (box.current && !box.current.contains(e.target as Node)) setOpen(false);
    };
    document.addEventListener("mousedown", close);
    return () => document.removeEventListener("mousedown", close);
  }, [open]);
  return (
    <div className="rel" ref={box}>
      <button type="button" className="btn" title={title} onClick={() => setOpen(!open)}>
        {label}
      </button>
      {open && (
        <div className="popover" style={{ right: 0, top: 36, width, maxHeight: 400, overflow: "auto" }}>
          {children(() => setOpen(false))}
        </div>
      )}
    </div>
  );
}

function SaveForm({ q, isAdmin, onSaved }: { q: string; isAdmin: boolean; onSaved: () => void }) {
  const qc = useQueryClient();
  const { range } = useRange();
  const [name, setName] = useState("");
  const [shared, setShared] = useState(false);
  const create = useMutation({
    mutationFn: () =>
      api.post<SavedSearch>("/saved-searches", {
        name,
        query: q,
        shared,
        ...(range.range ? { range: range.range } : { from: range.from, to: range.to }),
      }),
    onSuccess: () => {
      void qc.invalidateQueries({ queryKey: ["saved-searches"] });
      onSaved();
    },
  });
  return (
    <form
      onSubmit={(e: FormEvent) => {
        e.preventDefault();
        create.mutate();
      }}
    >
      <div className="field" style={{ marginBottom: 8 }}>
        <label htmlFor="saved-name">Name</label>
        <input
          id="saved-name"
          className="input"
          autoFocus
          value={name}
          onChange={(e) => setName(e.target.value)}
        />
      </div>
      <div className="help" style={{ marginBottom: 8 }}>
        Saves <code>{q || "(everything)"}</code> with the current time range.
      </div>
      {isAdmin && (
        <label className="muted" style={{ display: "flex", gap: 6, marginBottom: 8 }}>
          <input type="checkbox" checked={shared} onChange={(e) => setShared(e.target.checked)} />
          share with everyone
        </label>
      )}
      {create.error && <ErrorBox error={create.error} />}
      <button className="btn primary" type="submit" disabled={!name.trim() || create.isPending}>
        Save
      </button>
    </form>
  );
}

function SavedList({ isAdmin, onOpen }: { isAdmin: boolean; onOpen: () => void }) {
  const qc = useQueryClient();
  const setSearch = useSetSearch();
  const searches = useQuery({
    queryKey: ["saved-searches"],
    queryFn: () => api.get<{ searches: SavedSearch[] }>("/saved-searches"),
  });
  const remove = useMutation({
    mutationFn: (id: number) => api.del(`/saved-searches/${id}`),
    onSuccess: () => void qc.invalidateQueries({ queryKey: ["saved-searches"] }),
  });
  const open = (s: SavedSearch) => {
    setSearch({
      q: s.query || undefined,
      live: undefined,
      range: s.range || undefined,
      from: s.range ? undefined : s.from,
      to: s.range ? undefined : s.to,
    });
    onOpen();
  };
  if (searches.error) return <ErrorBox error={searches.error} />;
  if (!searches.data?.searches.length) return <div className="help">No saved searches yet.</div>;
  return (
    <>
      {searches.data.searches.map((s) => (
        <div key={s.id} style={{ display: "flex", gap: 6, alignItems: "center", padding: "4px 0" }}>
          <button
            type="button"
            style={{ flex: 1, minWidth: 0 }}
            className="link truncate"
            title={s.query}
            onClick={() => open(s)}
          >
            {s.name}
          </button>
          {s.shared && <span className="badge">shared</span>}
          <span className="faint">{s.range ? `last ${s.range}` : s.from ? "fixed" : ""}</span>
          {(s.mine || isAdmin) && (
            <button
              type="button"
              className="btn"
              title="Delete"
              onClick={() => {
                if (window.confirm(`Delete "${s.name}"?`)) remove.mutate(s.id);
              }}
            >
              ×
            </button>
          )}
        </div>
      ))}
      {remove.error && <ErrorBox error={remove.error} />}
    </>
  );
}

/** "Save" and "Saved ▾" buttons for the Logs page. */
export function SavedSearches({ q }: { q: string }) {
  const me = useMe();
  const isAdmin = me.data?.role === "admin";
  return (
    <>
      {me.data?.email && (
        <Popover label="☆ Save" title="Save this search" width={300}>
          {(close) => <SaveForm q={q} isAdmin={isAdmin} onSaved={close} />}
        </Popover>
      )}
      <Popover label="Saved ▾" width={340}>
        {(close) => <SavedList isAdmin={isAdmin} onOpen={close} />}
      </Popover>
    </>
  );
}
