// Serves page.html on two origins (both are "the shop"; only the first is
// listed on the browser token) plus a few API routes the page calls.
import { createServer } from "node:http";
import { readFileSync } from "node:fs";

const nex = process.env.NEX_URL ?? "http://nex:8080";
const key = process.env.NEX_KEY ?? "";
const page = readFileSync(new URL("./page.html", import.meta.url), "utf8")
  .replaceAll("__NEX__", nex)
  .replaceAll("__KEY__", key);

const handler = (req, res) => {
  const path = req.url.split("?")[0];
  if (path.startsWith("/api/")) {
    res.writeHead(200, { "Content-Type": "application/json" });
    return res.end(JSON.stringify({ ok: true, traceparent: req.headers.traceparent ?? null }));
  }
  if (path === "/" || path.startsWith("/checkout")) {
    res.writeHead(200, { "Content-Type": "text/html" });
    return res.end(page);
  }
  res.writeHead(404);
  res.end("not found");
};
for (const port of [3000, 3001]) createServer(handler).listen(port);
console.log("serving on :3000 and :3001");
