// Pure data helpers for charts (no DOM), so they are easy to unit test.

/**
 * Align several [t, v] series onto a shared x axis (union of timestamps),
 * filling missing points with null, as uPlot requires.
 */
export function alignSeries(series: [number, number][][]): [number[], ...(number | null)[][]] {
  const xs = Array.from(new Set(series.flatMap((s) => s.map((p) => p[0])))).sort((a, b) => a - b);
  const idx = new Map(xs.map((x, i) => [x, i]));
  const ys = series.map((s) => {
    const arr: (number | null)[] = new Array(xs.length).fill(null);
    for (const [t, v] of s) {
      const i = idx.get(t);
      if (i !== undefined) arr[i] = v;
    }
    return arr;
  });
  return [xs, ...ys];
}
