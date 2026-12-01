// Layered (left-to-right) graph layout for the service map, dependency-free.
// Callers end up left of what they call: cycles are broken by ignoring back
// edges for layering, nodes get the column of their longest path from a
// source, and a few barycenter sweeps reduce edge crossings.

export interface LayoutEdge {
  from: string;
  to: string;
}

export interface Placed {
  id: string;
  layer: number;
  index: number;
  x: number;
  y: number;
}

export interface Layout {
  nodes: Map<string, Placed>;
  width: number;
  height: number;
  /** Edges that point backwards (cycles), drawn as arcs. */
  backEdges: Set<string>;
}

export interface LayoutOptions {
  nodeWidth: number;
  nodeHeight: number;
  colGap: number;
  rowGap: number;
  padding: number;
}

export const DEFAULT_LAYOUT: LayoutOptions = {
  nodeWidth: 190,
  nodeHeight: 56,
  colGap: 90,
  rowGap: 22,
  padding: 24,
};

export const edgeKey = (e: LayoutEdge) => `${e.from}\u0000${e.to}`;

export function layoutGraph(
  ids: string[],
  edges: LayoutEdge[],
  opts: LayoutOptions = DEFAULT_LAYOUT,
): Layout {
  const nodes = Array.from(new Set([...ids, ...edges.flatMap((e) => [e.from, e.to])])).sort();
  const out = new Map<string, string[]>();
  for (const n of nodes) out.set(n, []);
  for (const e of edges) if (e.from !== e.to) out.get(e.from)!.push(e.to);

  // 1. Back edges via DFS (iterative order is deterministic: sorted ids).
  const back = new Set<string>();
  const state = new Map<string, 0 | 1 | 2>(); // 0 new, 1 on stack, 2 done
  const dfs = (n: string) => {
    state.set(n, 1);
    for (const m of [...(out.get(n) ?? [])].sort()) {
      const s = state.get(m) ?? 0;
      if (s === 1) back.add(edgeKey({ from: n, to: m }));
      else if (s === 0) dfs(m);
    }
    state.set(n, 2);
  };
  const indeg = new Map(nodes.map((n) => [n, 0]));
  for (const e of edges) if (e.from !== e.to) indeg.set(e.to, (indeg.get(e.to) ?? 0) + 1);
  for (const n of nodes.filter((n) => indeg.get(n) === 0)) if (!state.get(n)) dfs(n);
  for (const n of nodes) if (!state.get(n)) dfs(n);

  const forward = edges.filter((e) => e.from !== e.to && !back.has(edgeKey(e)));

  // 2. Longest-path layering over the acyclic forward edges.
  const layer = new Map<string, number>(nodes.map((n) => [n, 0]));
  for (let changed = true, guard = 0; changed && guard < nodes.length + 1; guard++) {
    changed = false;
    for (const e of forward) {
      const want = (layer.get(e.from) ?? 0) + 1;
      if ((layer.get(e.to) ?? 0) < want) {
        layer.set(e.to, want);
        changed = true;
      }
    }
  }
  const layers: string[][] = [];
  for (const n of nodes) {
    const l = layer.get(n) ?? 0;
    (layers[l] ??= []).push(n);
  }

  // 3. Barycenter ordering: alternate sweeps using neighbours' positions.
  const pos = new Map<string, number>();
  const setPos = () => layers.forEach((l) => l.forEach((n, i) => pos.set(n, i)));
  setPos();
  const preds = new Map<string, string[]>(nodes.map((n) => [n, []]));
  const succs = new Map<string, string[]>(nodes.map((n) => [n, []]));
  for (const e of forward) {
    preds.get(e.to)!.push(e.from);
    succs.get(e.from)!.push(e.to);
  }
  const bary = (n: string, nb: string[]) =>
    nb.length ? nb.reduce((s, m) => s + (pos.get(m) ?? 0), 0) / nb.length : (pos.get(n) ?? 0);
  for (let sweep = 0; sweep < 6; sweep++) {
    const down = sweep % 2 === 0;
    const order = down ? layers.slice(1) : layers.slice(0, -1).reverse();
    for (const l of order) {
      l.sort((a, b) => {
        const d =
          bary(a, down ? preds.get(a)! : succs.get(a)!) - bary(b, down ? preds.get(b)! : succs.get(b)!);
        return d !== 0 ? d : a.localeCompare(b);
      });
      l.forEach((n, i) => pos.set(n, i));
    }
  }

  // 4. Coordinates: columns left to right, each column centred vertically.
  const maxRows = Math.max(1, ...layers.map((l) => l.length));
  const colH = (rows: number) => rows * opts.nodeHeight + (rows - 1) * opts.rowGap;
  const height = colH(maxRows) + 2 * opts.padding;
  const placed = new Map<string, Placed>();
  layers.forEach((l, li) => {
    const top = opts.padding + (colH(maxRows) - colH(l.length)) / 2;
    l.forEach((n, i) =>
      placed.set(n, {
        id: n,
        layer: li,
        index: i,
        x: opts.padding + li * (opts.nodeWidth + opts.colGap),
        y: top + i * (opts.nodeHeight + opts.rowGap),
      }),
    );
  });
  const width =
    2 * opts.padding +
    Math.max(1, layers.length) * opts.nodeWidth +
    (Math.max(1, layers.length) - 1) * opts.colGap;
  return { nodes: placed, width, height, backEdges: back };
}

/** SVG path for an edge between two placed nodes. */
export function edgePath(a: Placed, b: Placed, back: boolean, opts: LayoutOptions = DEFAULT_LAYOUT): string {
  const ay = a.y + opts.nodeHeight / 2;
  const by = b.y + opts.nodeHeight / 2;
  if (back || b.layer <= a.layer) {
    // Arc above both nodes, from a's top to b's top.
    const x1 = a.x + opts.nodeWidth / 2;
    const x2 = b.x + opts.nodeWidth / 2;
    const top = Math.min(a.y, b.y) - 28;
    return `M ${x1} ${a.y} C ${x1} ${top}, ${x2} ${top}, ${x2} ${b.y}`;
  }
  const x1 = a.x + opts.nodeWidth;
  const x2 = b.x;
  const mid = (x1 + x2) / 2;
  return `M ${x1} ${ay} C ${mid} ${ay}, ${mid} ${by}, ${x2} ${by}`;
}
