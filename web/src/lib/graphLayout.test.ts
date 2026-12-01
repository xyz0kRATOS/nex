import { describe, expect, it } from "vitest";
import { edgePath, layoutGraph } from "./graphLayout";

describe("layoutGraph", () => {
  it("puts callers left of callees", () => {
    const l = layoutGraph(
      ["gateway", "checkout", "payments", "db", "loadgen"],
      [
        { from: "gateway", to: "checkout" },
        { from: "checkout", to: "payments" },
        { from: "payments", to: "db" },
        { from: "gateway", to: "payments" }, // skip edge: payments still after checkout
      ],
    );
    const layer = (id: string) => l.nodes.get(id)!.layer;
    expect([layer("gateway"), layer("checkout"), layer("payments"), layer("db")]).toEqual([0, 1, 2, 3]);
    expect(layer("loadgen")).toBe(0); // isolated node
    expect(l.nodes.get("checkout")!.x).toBeGreaterThan(l.nodes.get("gateway")!.x);
    expect(l.backEdges.size).toBe(0);
  });

  it("breaks cycles instead of looping", () => {
    const l = layoutGraph(
      ["a", "b", "c"],
      [
        { from: "a", to: "b" },
        { from: "b", to: "c" },
        { from: "c", to: "a" },
      ],
    );
    expect(l.backEdges.size).toBe(1);
    const layers = ["a", "b", "c"].map((n) => l.nodes.get(n)!.layer);
    expect(new Set(layers).size).toBe(3);
  });

  it("orders a column to follow its parents (fewer crossings)", () => {
    // Two chains: x1 -> y1 and x2 -> y2. y's order should match x's.
    const l = layoutGraph(
      ["x1", "x2", "y2", "y1"],
      [
        { from: "x1", to: "y1" },
        { from: "x2", to: "y2" },
      ],
    );
    const idx = (n: string) => l.nodes.get(n)!.index;
    expect(idx("y1") < idx("y2")).toBe(idx("x1") < idx("x2"));
  });

  it("ignores self-loops and includes edge-only nodes", () => {
    const l = layoutGraph(
      ["svc"],
      [
        { from: "svc", to: "svc" },
        { from: "svc", to: "postgresql" },
      ],
    );
    expect(l.nodes.has("postgresql")).toBe(true);
    expect(l.nodes.get("postgresql")!.layer).toBe(1);
  });

  it("draws forward edges right-to-left sides and back edges as arcs", () => {
    const l = layoutGraph(["a", "b"], [{ from: "a", to: "b" }]);
    const a = l.nodes.get("a")!;
    const b = l.nodes.get("b")!;
    expect(edgePath(a, b, false).startsWith(`M ${a.x + 190} `)).toBe(true);
    expect(edgePath(b, a, true)).toContain(" C ");
  });
});
