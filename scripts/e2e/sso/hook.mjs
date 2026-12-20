// Webhook receiver for sso.sh: records every request and checks nex's
// signature the way docs/alerts.md tells receivers to.
//
//   POST /hook       generic webhook (signature checked with HOOK_SECRET)
//   POST /slack      Slack-compatible incoming webhook (records the payload)
//   POST /flaky      answers 503 while "fail" > 0 (then 200), to test retries
//   POST /bad        always 400 (not retried)
//   POST /redirect   302 to /hook (nex must not follow it)
//   POST /control    {"fail": N} sets the /flaky failure budget
//   GET  /records    everything received, as JSON
//   DELETE /records  forget it
import { createServer } from "node:http";
import { createHmac, timingSafeEqual } from "node:crypto";

const secret = process.env.HOOK_SECRET ?? "";
let records = [];
let fail = 0;

function verify(headers, raw) {
  const ts = headers["x-nex-timestamp"];
  const sig = headers["x-nex-signature"] ?? "";
  if (!ts || !sig.startsWith("sha256=")) return "unsigned";
  const expected = createHmac("sha256", secret).update(`${ts}.`).update(raw).digest("hex");
  const got = Buffer.from(sig.slice("sha256=".length), "utf8");
  const want = Buffer.from(expected, "utf8");
  if (got.length !== want.length || !timingSafeEqual(got, want)) return "bad";
  if (Math.abs(Date.now() / 1000 - Number(ts)) > 300) return "stale";
  return "ok";
}

createServer((req, res) => {
  const chunks = [];
  req.on("data", (c) => chunks.push(c));
  req.on("end", () => {
    const raw = Buffer.concat(chunks);
    const path = req.url.split("?")[0];
    const reply = (code, body = "") => {
      res.writeHead(code, { "content-type": "application/json" });
      res.end(body);
    };
    if (req.method === "GET" && path === "/records") return reply(200, JSON.stringify(records));
    if (req.method === "DELETE" && path === "/records") {
      records = [];
      return reply(204);
    }
    if (path === "/control") {
      fail = JSON.parse(raw.toString() || "{}").fail ?? 0;
      return reply(200, JSON.stringify({ fail }));
    }
    let body = null;
    try {
      body = JSON.parse(raw.toString());
    } catch {
      body = raw.toString();
    }
    const rec = { at: Date.now(), method: req.method, path, headers: req.headers, body, status: 200 };
    if (path === "/hook") rec.signature = verify(req.headers, raw);
    if (path === "/flaky" && fail > 0) {
      fail--;
      rec.status = 503;
    }
    if (path === "/bad") rec.status = 400;
    records.push(rec);
    if (path === "/redirect") {
      res.writeHead(302, { location: "/hook" });
      return res.end();
    }
    reply(rec.status, rec.status === 200 ? "ok" : "");
  });
}).listen(9000, () => console.log("hook receiver on :9000"));
