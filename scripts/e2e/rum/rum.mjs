// Drives the RUM SDK in headless Chromium (run by rum.sh inside the
// Playwright image). Prints a JSON report and exits 1 on a failed check.
import { chromium } from "playwright";

const nex = process.env.NEX_URL ?? "http://nex:8080";
const key = process.env.NEX_KEY;
const readKey = process.env.NEX_READ_KEY;
// The server's /v1/rum counters: Playwright does not reliably report the
// outcome of sendBeacon requests sent while a page unloads.
const rumStats = async () => {
  const r = await fetch(nex + "/api/v1/status", { headers: { Authorization: "Bearer " + readKey } });
  return (await r.json()).rum;
};
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const checks = [];
const check = (name, ok, detail) => {
  checks.push({ name, ok: !!ok, detail });
  console.error(`${ok ? "PASS" : "FAIL"} ${name}${detail === undefined ? "" : " " + JSON.stringify(detail)}`);
};

const browser = await chromium.launch();

async function visit(origin) {
  const ctx = await browser.newContext();
  const page = await ctx.newPage();
  const consoleErrors = [];
  const pageErrors = [];
  const beacons = []; // [method, status]
  page.on("console", (m) => m.type() === "error" && consoleErrors.push(m.text()));
  page.on("pageerror", (e) => pageErrors.push(String(e.message)));
  ctx.on("requestfinished", async (req) => {
    if (!req.url().startsWith(nex + "/v1/rum")) return;
    const res = await req.response();
    beacons.push([req.method(), res?.status() ?? 0]);
  });
  ctx.on("requestfailed", (req) => {
    if (req.url().startsWith(nex + "/v1/rum")) beacons.push([req.method(), "failed: " + req.failure()?.errorText]);
  });
  await page.goto(origin + "/", { waitUntil: "load" });
  await page.waitForFunction(() => window.nexRum?.version === "1", null, { timeout: 15000 });
  return { ctx, page, consoleErrors, pageErrors, beacons };
}

// 1. Allowed origin: everything is accepted.
{
  const before = await rumStats();
  const v = await visit("http://localhost:3000");
  const tp = await v.page.evaluate(async () => {
    const r = await (await fetch("/api/orders/12345?secret=x")).json();
    await window.e2e.calls();
    return r.traceparent;
  });
  check("same-origin fetch gets a traceparent header", /^00-[0-9a-f]{32}-[0-9a-f]{16}-01$/.test(tp ?? ""), tp);
  await v.page.evaluate(() => window.e2e.shift());
  await v.page.click("#big"); // an interaction for INP
  await v.page.evaluate(() => window.e2e.boom());
  await sleep(500);
  await v.page.evaluate(() => window.nexRum.flush()); // fetch transport
  await sleep(1000);
  await v.page.evaluate(() => window.e2e.route()); // SPA route change
  await sleep(1500);
  await v.page.goto("about:blank"); // pagehide: vitals + sendBeacon
  await sleep(2000);

  // A JSON beacon from this origin needs a CORS preflight.
  const p = await (async () => {
    const page = await v.ctx.newPage();
    await page.goto("http://localhost:3000/");
    return page.evaluate(
      async ([nex, key]) => {
        try {
          const r = await fetch(nex + "/v1/rum", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ key, events: [{ t: "error", ts: Date.now(), route: "/json", kind: "Error", msg: "json beacon" }] }),
          });
          return { status: r.status, body: await r.text() };
        } catch (e) {
          return { error: String(e) };
        }
      },
      [nex, key],
    );
  })();
  check("JSON beacon after CORS preflight is accepted", p.status === 202, p);

  await v.ctx.close();
  await sleep(1000);
  const after = await rumStats();
  const d = { beacons: after.beacons - before.beacons, rejected: after.rejected - before.rejected, dropped: after.dropped - before.dropped };
  // flush() (fetch), pagehide (sendBeacon), the JSON beacon, the second page's unload
  check("beacons from the allowed origin were accepted", d.beacons >= 3 && d.rejected === 0 && d.dropped === 0, d);
  check("page errors are the test's own", v.pageErrors.every((e) => /e2e (boom|rejection)/.test(e)), v.pageErrors);
  const unexpected = v.consoleErrors.filter((e) => !/404 \(Not Found\)/.test(e));
  check("no console errors from the SDK", unexpected.length === 0, v.consoleErrors);
}

// 2. Another origin: the token is refused there.
{
  const before = await rumStats();
  const v = await visit("http://127.0.0.1:3001");
  await v.page.evaluate(() => window.e2e.calls());
  await v.page.evaluate(() => window.nexRum.flush());
  await sleep(1500);
  const after = await rumStats();
  const d = { beacons: after.beacons - before.beacons, rejected: after.rejected - before.rejected };
  check("beacons from an unlisted origin are refused", d.beacons === 0 && d.rejected >= 1, { ...d, seen: v.beacons });
  // The refusal carries no CORS headers, so the browser reports a failed
  // request on the console; that is expected here.
  await v.ctx.close();
}

await browser.close();
const failed = checks.filter((c) => !c.ok);
console.log(JSON.stringify({ passed: checks.length - failed.length, failed: failed.length, checks }, null, 2));
process.exit(failed.length ? 1 : 0);
