// W3C Trace Context ids for page views and fetch calls.

type Fill = (a: Uint8Array<ArrayBuffer>) => Uint8Array<ArrayBuffer>;

const cryptoFill: Fill = (a) => crypto.getRandomValues(a);

/** Random lowercase hex id of `bytes` bytes, never all zeros (invalid in Trace Context). */
export function randomHex(bytes: number, fill: Fill = cryptoFill): string {
  const a = fill(new Uint8Array(bytes));
  if (a.every((b) => b === 0)) a[bytes - 1] = 1;
  let s = "";
  for (const b of a) s += (b < 16 ? "0" : "") + b.toString(16);
  return s;
}

/** traceparent header value for a sampled span. */
export const traceparent = (trace: string, span: string): string => `00-${trace}-${span}-01`;
