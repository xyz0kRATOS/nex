// Dashboard walkthrough in headless Chromium, driven by ui.sh (see README.md).
// Every page and user-facing action, as a user would do them. Each step fails
// on console errors, uncaught exceptions and unexpected 4xx/5xx responses,
// and leaves a screenshot in $SHOTS.
import { chromium } from "playwright";
import { mkdirSync, readFileSync } from "node:fs";
import net from "node:net";

// The server as the browser container and the server itself reach it (uptime checks target it).
const SERVER = process.env.NEX_URL ?? "http://nex-server:8080";
const ADMIN = process.env.NEX_ADMIN_EMAIL ?? "admin@localhost";
const PASSWORD = process.env.NEX_ADMIN_PASSWORD ?? "e2e-admin-password";
const HOOK = process.env.HOOK_URL ?? "http://hook:8080/nex";
const SHOTS = process.env.SHOTS ?? "/shots";
const RUN = Date.now().toString(36);
const SHOP = "http://shop.example.com"; // a made-up site, served by the browser itself (page.route) // unique names when re-run against the same server
mkdirSync(SHOTS, { recursive: true });

// Open the dashboard through localhost, a secure context like any HTTPS
// deployment, so the copy buttons use the clipboard API (on plain http to
// another host they fall back to a prompt).
const server = new URL(SERVER);
let BASE = SERVER.replace(/\/$/, "");
if (!["localhost", "127.0.0.1"].includes(server.hostname)) {
  const port = 18181;
  await new Promise((ok) =>
    net
      .createServer((c) => {
        const s = net.connect(Number(server.port || 80), server.hostname);
        c.pipe(s).pipe(c);
        c.on("error", () => s.destroy());
        s.on("error", () => c.destroy());
      })
      .listen(port, "127.0.0.1", ok),
  );
  BASE = `http://localhost:${port}`;
}

const browser = await chromium.launch();

const results = [];
let problems = [];
let shot = 0;
let prompts = []; // answers for window.prompt, in order
let lastDialog = "";

async function newPage(opts = {}) {
  const ctx = await browser.newContext({
    viewport: { width: 1440, height: 900 },
    acceptDownloads: true,
    permissions: ["clipboard-read", "clipboard-write"],
    ...opts,
  });
  const page = await ctx.newPage();
  page.setDefaultTimeout(15_000);
  page.on("console", (m) => {
    if (m.type() === "error") problems.push(`console: ${m.text()}`);
  });
  page.on("pageerror", (e) => problems.push(`uncaught: ${e.message}`));
  page.on("response", (r) => {
    if (r.status() >= 400) problems.push(`HTTP ${r.status()} ${r.request().method()} ${new URL(r.url()).pathname}`);
  });
  page.on("dialog", async (d) => {
    lastDialog = d.message();
    if (d.type() === "prompt") await d.accept(prompts.length ? prompts.shift() : d.defaultValue());
    else await d.accept();
  });
  return page;
}

/** Runs one check. allow: regexps for problems the step expects (a refused request, say). */
async function step(page, name, fn, { allow = [] } = {}) {
  problems = [];
  let note = "";
  let ok = true;
  try {
    note = (await fn()) ?? "";
  } catch (e) {
    ok = false;
    note = String(e.message ?? e).split("\n")[0];
  }
  await page.waitForTimeout(300);
  // Requests cancelled by a navigation are not errors.
  const unexpected = problems.filter(
    (p) => !allow.some((re) => re.test(p)) && !/net::ERR_ABORTED|Failed to load resource: net::ERR/.test(p),
  );
  // The browser logs every 4xx/5xx response as a console error; keep the HTTP line only.
  const allowedHttp = problems.filter((p) => p.startsWith("HTTP") && allow.some((re) => re.test(p)));
  const real = unexpected.filter(
    (p) => !(p.startsWith("console: Failed to load resource") && (allowedHttp.length || unexpected.some((q) => q.startsWith("HTTP")))),
  );
  if (real.length) {
    ok = false;
    note = [note, ...real].filter(Boolean).join(" | ");
  }
  shot++;
  const file = `${String(shot).padStart(2, "0")}-${name.replace(/[^a-z0-9]+/gi, "-").toLowerCase()}.png`;
  await page.screenshot({ path: `${SHOTS}/${file}`, fullPage: true }).catch(() => {});
  results.push({ name, ok, note });
  console.log(`${ok ? "PASS" : "FAIL"} ${name}${note ? ` (${note})` : ""}`);
  return ok;
}

const expect = (cond, msg) => {
  if (!cond) throw new Error(msg);
};
const settle = (page) => page.waitForLoadState("networkidle", { timeout: 10_000 }).catch(() => {});
async function go(page, path) {
  await page.goto(BASE + path);
  await settle(page);
}
const main = (page) => page.locator("main .content");
/** The input/select/textarea of a .field whose <label> reads `label`. */
const field = (scope, label) =>
  scope
    .locator(".field")
    .filter({ has: scope.locator("label", { hasText: label }) })
    .locator("input, select, textarea")
    .first();
const button = (scope, name, exact = true) => scope.getByRole("button", { name, exact });
async function noErrorBox(page) {
  const errs = await page.locator("main .error-box, main .form-actions .err").allInnerTexts();
  expect(!errs.length, `error shown: ${errs.join("; ")}`);
}
async function download(page, locator) {
  const [d] = await Promise.all([page.waitForEvent("download"), locator.click()]);
  const path = await d.path();
  return { name: d.suggestedFilename(), body: readFileSync(path, "utf8") };
}
const serviceRow = (page, name) =>
  main(page).locator("table.data tbody tr").filter({ hasText: new RegExp(`^\\s*${name}\\b`) }).first();
/** Waits until the page content matches re (data loads after the request settles). */
async function waitText(page, re, timeout = 15_000) {
  const end = Date.now() + timeout;
  while (!re.test(await main(page).innerText())) {
    if (Date.now() > end) throw new Error(`no ${re} on the page`);
    await page.waitForTimeout(250);
  }
}
async function signIn(page, email, password) {
  await page.fill("#email", email);
  await page.fill("#password", password);
  await page.click("button[type=submit]");
}

// ===================================================================== auth
const page = await newPage();

await step(page, "deep link redirects to login", async () => {
  await go(page, "/traces?service=checkout");
  await page.waitForURL(/\/login\?redirect=/);
  expect(decodeURIComponent(page.url()).includes("redirect=/traces?service=checkout"), page.url());
}, { allow: [/HTTP 401 GET \/api\/v1\/me/, /401/] });

await step(page, "login: wrong password refused", async () => {
  await signIn(page, ADMIN, "not-the-password");
  await page.getByRole("alert").waitFor();
  const msg = await page.getByRole("alert").innerText();
  expect(/invalid|incorrect|wrong/i.test(msg), `message: ${msg}`);
  expect(page.url().includes("/login"), "left the login page");
  return msg;
}, { allow: [/HTTP 401 POST \/api\/v1\/auth\/login/, /401/] });

await step(page, "login: right password follows the deep link", async () => {
  await page.fill("#password", PASSWORD);
  await page.click("button[type=submit]");
  await page.waitForURL(/\/traces\?service=checkout/);
  await settle(page);
  expect(await page.locator(".sidebar").getByText("Users").isVisible(), "admin section missing");
});

// ==================================================================== pages
await step(page, "services list", async () => {
  await page.locator(".sidebar").getByRole("link", { name: "Services" }).click();
  await settle(page);
  await serviceRow(page, "checkout").waitFor();
  await noErrorBox(page);
});

await step(page, "services: sort by error rate", async () => {
  // Sorted by error rate, worst first, by default: one click flips it, then by p95.
  await main(page).locator("th", { hasText: "Error rate" }).first().click();
  await main(page).locator("th", { hasText: /Error rate ↑/ }).first().waitFor();
  await main(page).locator("th", { hasText: "p95" }).first().click();
  await main(page).locator("th", { hasText: /p95 ↓/ }).first().waitFor();
  await settle(page);
  await noErrorBox(page);
});

await step(page, "service detail", async () => {
  await serviceRow(page, "checkout").click();
  await page.waitForURL(/\/services\/checkout/);
  await settle(page);
  await page.locator(".uplot").first().waitFor();
  await noErrorBox(page);
  const n = await page.locator(".uplot").count();
  expect(n >= 3, `only ${n} charts`);
  return `${n} charts`;
});

await step(page, "service detail: RED CSV + JSON download", async () => {
  const csv = await download(page, main(page).getByRole("link", { name: "⤓ CSV" }).first());
  expect(csv.body.split("\n")[0].includes(","), `csv header: ${csv.body.slice(0, 80)}`);
  const json = await download(page, main(page).getByRole("link", { name: "JSON" }).first());
  JSON.parse(json.body);
  return `${csv.name}, ${json.name}`;
});

await step(page, "dependency page from the service", async () => {
  // The dependencies table: checkout calls payments.
  await main(page).locator("tr.clickable", { hasText: "payments" }).first().click();
  await page.waitForURL(/\/dependencies\?/);
  await settle(page);
  await page.locator(".uplot").first().waitFor();
  await noErrorBox(page);
});

await step(page, "service map", async () => {
  await go(page, "/map");
  await main(page).locator("svg").first().waitFor();
  await main(page).getByText("payments", { exact: true }).first().click();
  await settle(page);
  await noErrorBox(page);
});

await step(page, "logs: search", async () => {
  await go(page, "/logs");
  await page.getByLabel("Log query").fill("service:checkout level:>=info");
  await page.locator(".toolbar form").getByRole("button", { name: "Search" }).click();
  await page.waitForURL(/q=service/);
  await settle(page);
  await main(page).locator("table.data tbody tr").first().waitFor();
  const n = await main(page).locator("table.data tbody tr").count();
  expect(n > 0, "no rows");
  return `${n} rows`;
});

await step(page, "logs: syntax help and row details", async () => {
  await button(page, "Syntax").click();
  await page.getByText("Search syntax").waitFor();
  await main(page).locator("table.data tbody tr").first().click();
  await page.waitForTimeout(500);
  await noErrorBox(page);
});

await step(page, "logs: CSV + JSON export", async () => {
  const csv = await download(page, main(page).getByRole("link", { name: "⤓ CSV" }).first());
  expect(csv.body.split("\n").length > 2, "csv has no rows");
  const json = await download(page, main(page).getByRole("link", { name: "JSON" }).first());
  JSON.parse(json.body);
  return `${csv.body.split("\n").length - 1} csv lines`;
});

await step(page, "logs: save a search, open it from Saved", async () => {
  await button(page, "☆ Save").click();
  await page.locator(".popover input").first().fill(`ui checkout ${RUN}`);
  await page.locator(".popover").getByRole("button", { name: "Save" }).click();
  await page.locator(".popover").waitFor({ state: "detached" });
  expect(page.url().includes("q=service"), `query lost after saving: ${page.url()}`);
  await go(page, "/logs");
  await button(page, "Saved ▾").click();
  await page.locator(".popover").getByText(`ui checkout ${RUN}`).click();
  await page.waitForURL(/q=service/);
  expect((await page.getByLabel("Log query").inputValue()).includes("service:checkout"), "query not restored");
});

await step(page, "copy link (clipboard)", async () => {
  await button(page, "🔗 Copy link").click();
  await page.getByRole("button", { name: "✓ Copied" }).waitFor();
  const url = await page.evaluate(() => navigator.clipboard.readText());
  expect(url.startsWith(BASE + "/logs") && /from=\d/.test(url) && !url.includes("now-"), `copied: ${url}`);
  return url;
});

await step(page, "logs: live tail", async () => {
  await button(page, "Live tail").click();
  await page.waitForURL(/live=1/);
  await waitText(page, /Live\s+[1-9]\d* lines/, 20_000);
  await button(page, "❚❚ Pause").click();
  await button(page, "Clear").click();
  await noErrorBox(page);
});

await step(page, "errors: patterns and their logs", async () => {
  await go(page, "/errors");
  const row = main(page).locator("table.data tbody tr").first();
  await row.waitFor({ timeout: 15_000 });
  await row.click();
  await settle(page);
  await noErrorBox(page);
});

let traceUrl = "";
await step(page, "traces: search", async () => {
  await go(page, "/traces");
  await main(page).locator("form select").first().selectOption("gateway");
  await page.getByPlaceholder(/min duration/).fill("1ms");
  await button(page, "Apply").click();
  await page.waitForURL(/service=gateway/);
  await settle(page);
  await main(page).locator("table.data tbody tr").first().waitFor();
  return `${await main(page).locator("table.data tbody tr").count()} traces`;
});

await step(page, "traces: errors only, slowest first, export", async () => {
  await main(page).getByLabel("errors only").check();
  await page.waitForURL(/errors=1/);
  await button(page, "Slowest").click();
  await page.waitForURL(/sort=duration/);
  await settle(page);
  await main(page).locator("table.data tbody tr").first().waitFor();
  const csv = await download(page, main(page).getByRole("link", { name: "⤓ CSV" }).first());
  expect(csv.body.length > 0, "empty csv");
});

await step(page, "trace detail: waterfall, span panel, linked logs", async () => {
  await main(page).locator("table.data tbody tr").first().click();
  await page.waitForURL(/\/traces\/[0-9a-f]{32}/);
  traceUrl = page.url();
  await main(page).getByText("Waterfall").waitFor();
  await noErrorBox(page);
  // Open the deepest payments span: its panel shows attributes and the logs written meanwhile.
  await main(page).getByText(/payments/).last().click();
  await waitText(page, /span id/);
  await main(page).getByLabel("critical path only").check();
  await main(page).getByLabel("critical path only").uncheck();
  const logsLink = main(page).getByRole("link", { name: /logs around this time/ }).first();
  await logsLink.click();
  await page.waitForURL(/\/logs\?/);
  await settle(page);
  await noErrorBox(page);
  return traceUrl;
});

await step(page, "metrics", async () => {
  await go(page, "/metrics");
  await main(page).getByText("container.memory.usage", { exact: true }).click();
  await page.locator(".uplot").first().waitFor({ timeout: 15_000 });
  await main(page).locator("select").nth(1).selectOption({ index: 2 });
  await settle(page);
  const csv = await download(page, main(page).getByRole("link", { name: "⤓ CSV" }).first());
  expect(csv.body.includes(","), "metric csv");
  await noErrorBox(page);
});

await step(page, "infrastructure", async () => {
  await go(page, "/infra");
  await page.locator(".uplot").first().waitFor();
  await noErrorBox(page);
});

await step(page, "browser (RUM)", async () => {
  await go(page, "/browser");
  await main(page).getByText(/nex-rum\.js/).first().waitFor();
  await noErrorBox(page);
});

await step(page, "ask: AI disabled state", async () => {
  expect(!(await page.locator(".sidebar").getByRole("link", { name: "Ask" }).count()), "Ask shown in the sidebar");
  await go(page, "/ask");
  await main(page).getByText(/off|disabled/i).first().waitFor();
  expect(!(await page.getByPlaceholder(/why did payments fail/).count()), "question box shown while AI is off");
});

// ============================================================== incidents
await step(page, "incidents list", async () => {
  await go(page, "/incidents");
  await main(page).locator("table.data tbody tr a").first().waitFor({ timeout: 10_000 });
});

await step(page, "incident: acknowledge", async () => {
  await main(page).locator("table.data tbody tr a").first().click();
  await page.waitForURL(/\/incidents\/\d+/);
  await settle(page);
  if (await button(page, "Acknowledge").count()) {
    await button(page, "Acknowledge").click();
    await page.getByText(/Acknowledged by/).first().waitFor();
  } else if (await button(page, "Reopen").count()) {
    await button(page, "Reopen").click();
    await settle(page);
    await button(page, "Acknowledge").click();
    await page.getByText(/Acknowledged by/).first().waitFor();
  }
});

await step(page, "incident: assign", async () => {
  const sel = page.locator(".inc-assign select");
  await expectEnabled(sel);
  await sel.selectOption({ label: ADMIN });
  await settle(page);
  await page.waitForTimeout(500);
  expect((await sel.inputValue()) !== "0", "not assigned");
});

await step(page, "incident: note", async () => {
  await page.getByPlaceholder(/Add a note/).fill(`**ui** note ${RUN}`);
  await button(page, "Add note").click();
  await main(page).getByText(`note ${RUN}`).waitFor();
});

await step(page, "incident: postmortem link", async () => {
  await page.getByRole("button", { name: /postmortem/i }).click();
  await page.locator(".inc-pm input").fill("https://example.com/pm/1");
  await page.locator(".inc-pm").getByRole("button", { name: "Save" }).click();
  await page.getByRole("link", { name: /Postmortem/ }).waitFor();
});

await step(page, "incident: resolve", async () => {
  prompts = ["fixed by ui walkthrough"];
  await button(page, "Resolve").click();
  await button(page, "Reopen").waitFor();
});

await step(page, "incident: reopen", async () => {
  await button(page, "Reopen").click();
  await button(page, "Resolve").waitFor();
  await noErrorBox(page);
});

async function expectEnabled(loc) {
  for (let i = 0; i < 40 && (await loc.isDisabled()); i++) await page.waitForTimeout(250);
  expect(!(await loc.isDisabled()), "control stays disabled");
}

// ================================================================== alerts
await step(page, "alerts: create a webhook channel and test it", async () => {
  await go(page, "/alerts?tab=channels");
  await button(page, "Add channel").click();
  await page.getByLabel("Name", { exact: true }).fill(`ui-hook-${RUN}`);
  await page.getByLabel("Webhook URL").fill(HOOK);
  await button(page, "Save").click();
  await settle(page);
  const row = main(page).locator("tr", { hasText: `ui-hook-${RUN}` });
  await row.waitFor();
  await row.getByRole("button", { name: "Test" }).click();
  await row.getByText("sent ✓").waitFor({ timeout: 15_000 });
});

await step(page, "alerts: create a rule that fires", async () => {
  await go(page, "/alerts?tab=rules");
  await button(page, "New rule").click();
  await page.getByLabel("Name", { exact: true }).fill(`ui-rule-${RUN}`);
  await page.getByLabel("Service", { exact: true }).fill("gateway");
  await page.getByLabel("Signal").selectOption({ index: 0 });
  await page.getByLabel("Threshold").fill("0");
  await page.getByLabel("Condition").selectOption(">=");
  await page.getByLabel("For", { exact: true }).fill("0s");
  await page.locator("label.check", { hasText: `ui-hook-${RUN}` }).locator("input").check();
  await button(page, "Preview").click().catch(() => {});
  await page.waitForTimeout(1000);
  await button(page, "Save").click();
  await settle(page);
  await main(page).locator("tr", { hasText: `ui-rule-${RUN}` }).waitFor();
  await noErrorBox(page);
});

await step(page, "alerts: create a silence", async () => {
  await go(page, "/alerts?tab=silences");
  await button(page, "New silence").click();
  await page.getByLabel("Comment").fill(`ui silence ${RUN}`);
  await page.getByLabel("Rule or check name").fill("nothing-matches-this-*");
  await button(page, "Save").click();
  await settle(page);
  await main(page).getByText(`ui silence ${RUN}`).waitFor();
  await noErrorBox(page);
});

// =================================================================== uptime
await step(page, "uptime: create an HTTP check", async () => {
  await go(page, "/uptime");
  await button(page, "New check").click();
  await page.getByLabel("Name", { exact: true }).fill(`ui-http-${RUN}`);
  await page.getByLabel("URL").fill(SERVER.replace(/\/$/, "") + "/healthz");
  await page.getByLabel("Every").fill("30s");
  await page.getByLabel("Timeout").fill("5s");
  await button(page, "Save").click();
  await settle(page);
  await main(page).getByText(`ui-http-${RUN}`).first().waitFor();
  await noErrorBox(page);
});

await step(page, "uptime: create a TCP check", async () => {
  await button(page, "New check").click();
  await page.getByLabel("Name", { exact: true }).fill(`ui-tcp-${RUN}`);
  await page.getByLabel("Type").selectOption("tcp");
  await page.getByLabel("Host:port").fill(server.host);
  await page.getByLabel("Every").fill("30s");
  await page.getByLabel("Timeout").fill("5s");
  await button(page, "Save").click();
  await settle(page);
  await main(page).getByText(`ui-tcp-${RUN}`).first().waitFor();
  await noErrorBox(page);
});

// ===================================================================== SLOs
await step(page, "SLOs: create one and open it", async () => {
  await go(page, "/slos");
  await button(page, "+ New SLO").click();
  await page.getByLabel("Service", { exact: true }).selectOption("checkout");
  await page.getByLabel("Target %").fill("99");
  await page.getByLabel("Name (optional)").fill(`ui-slo-${RUN}`);
  await main(page).locator("form").getByRole("button", { name: /Create|Save/ }).click();
  await settle(page);
  await main(page).getByRole("link", { name: new RegExp(`ui-slo-${RUN}`) }).click();
  await page.waitForURL(/\/slos\/\d+/);
  await settle(page);
  await noErrorBox(page);
});

await step(page, "log-based metric: create", async () => {
  await go(page, "/log-metrics");
  await field(page, "Name (log.").fill(`ui_${RUN}`);
  await field(page, "Log search").fill("level:>=warn");
  await main(page).locator("form").getByRole("button", { name: /Create|Save|Add/ }).click();
  await settle(page);
  await main(page).getByText(`log.ui_${RUN}`).first().waitFor();
  await noErrorBox(page);
});

// =============================================================== dashboards
let dashUrl = "";
await step(page, "dashboards: create, add panels, save, reload", async () => {
  await go(page, "/dashboards");
  await page.getByPlaceholder("New dashboard name").fill(`ui dash ${RUN}`);
  await button(page, "Create").click();
  await page.waitForURL(/\/dashboards\/\d+/);
  dashUrl = page.url();
  await settle(page);
  if (!(await button(page, "+ Panel").count())) await button(page, "✎ Edit").click();
  // A service RED chart, then a stat tile.
  await button(page, "+ Panel").click();
  await field(page, "Type").selectOption("red");
  await field(page, "Service").selectOption("checkout").catch(async () => field(page, "Service").fill("checkout"));
  await main(page).locator("form").getByRole("button", { name: /Add|Save|OK/ }).first().click();
  await button(page, "+ Panel").click();
  await field(page, "Type").selectOption("logs");
  await field(page, "Log search").fill("level:>=warn");
  await main(page).locator("form").getByRole("button", { name: /Add|Save|OK/ }).first().click();
  await button(page, "Save").click();
  await settle(page);
  await page.reload();
  await page.locator(".uplot").nth(1).waitFor({ timeout: 30_000 });
  const n = await page.locator(".uplot").count();
  await noErrorBox(page);
  return `${n} panels`;
});

await step(page, "dashboards: export JSON", async () => {
  const d = await download(page, button(page, "⤓ Export").or(page.getByRole("link", { name: "⤓ Export" })));
  const j = JSON.parse(d.body);
  expect(JSON.stringify(j).includes(`ui dash ${RUN}`), "name missing in export");
});

// ==================================================================== admin
let viewerEmail = `viewer-${RUN}@example.com`;
let viewerPassword = "";
await step(page, "admin users: create a viewer (generated password)", async () => {
  await go(page, "/admin/users");
  await field(page, "Email").fill(viewerEmail);
  await button(page, "Create").click();
  await page.locator(".secret-reveal").waitFor();
  viewerPassword = await page.locator(".secret-value").innerText();
  expect(viewerPassword.length >= 12, "short password");
  await button(page, "Copy").click();
  await button(page, "✓ Copied").waitFor();
  expect((await page.evaluate(() => navigator.clipboard.readText())) === viewerPassword, "clipboard differs");
  await button(page, "Done").click();
  await main(page).locator("tr", { hasText: viewerEmail }).waitFor();
});

await step(page, "admin users: last-admin guard", async () => {
  const row = main(page).locator("tr", { hasText: ADMIN });
  await row.locator("select").selectOption("viewer");
  await page.locator("main .error-box").waitFor();
  const msg = await page.locator("main .error-box").innerText();
  expect(/last admin/i.test(msg), `message: ${msg}`);
  await page.reload();
  await settle(page);
  expect((await main(page).locator("tr", { hasText: ADMIN }).locator("select").inputValue()) === "admin", "role changed");
  return msg;
}, { allow: [/HTTP 409|HTTP 400|HTTP 403/] });

await step(page, "admin users: change role, reset password, revoke sessions", async () => {
  const row = () => main(page).locator("tr", { hasText: viewerEmail });
  await row().locator("select").selectOption("admin");
  await settle(page);
  await page.waitForTimeout(500);
  expect((await row().locator("select").inputValue()) === "admin", "role not saved");
  await row().locator("select").selectOption("viewer");
  await settle(page);
  await page.waitForTimeout(500);
  await row().getByRole("button", { name: "Reset password" }).click();
  await page.locator(".secret-reveal").waitFor();
  viewerPassword = await page.locator(".secret-value").innerText();
  await button(page, "Done").click();
  await noErrorBox(page);
});

const tokens = {};
for (const kind of ["ingest", "read", "browser", "backup"]) {
  await step(page, `admin tokens: create ${kind}`, async () => {
    await go(page, "/admin/tokens");
    await field(page, "Name").fill(`ui-${kind}-${RUN}`);
    await field(page, "Kind").selectOption(kind);
    if (kind === "ingest") await field(page, "Logs /s").fill("500");
    if (kind === "browser") await field(page, "Allowed page origins").fill(SHOP);
    await button(page, "Create token").click();
    await page.locator(".secret-reveal").waitFor();
    tokens[kind] = await page.locator(".secret-value").innerText();
    await button(page, "Copy").click();
    await button(page, "✓ Copied").waitFor();
    await button(page, "Done").click();
    await page.reload();
    await settle(page);
    expect(!(await page.getByText(tokens[kind]).count()), "secret shown again");
    await main(page).locator("tr", { hasText: `ui-${kind}-${RUN}` }).waitFor();
    return tokens[kind].slice(0, 6) + "…";
  });
}

await step(page, "browser token: nex-rum.js on a site sends page views and errors", async () => {
  const shop = await newPage();
  await shop.route(`${SHOP}/**`, (route) =>
    route.fulfill({
      contentType: "text/html",
      body: `<!doctype html><title>shop</title><h1>shop</h1><button id=b>buy</button>
        <script src="${BASE}/rum/nex-rum.js" data-key="${tokens.browser}"></script>`,
    }),
  );
  await shop.goto(`${SHOP}/products/42`);
  await shop.waitForFunction(() => window.nexRum);
  await shop.click("#b");
  await shop.evaluate(() => setTimeout(() => { throw new Error("ui walkthrough boom"); }));
  await shop.evaluate(() => history.pushState({}, "", "/cart"));
  await shop.waitForTimeout(1500);
  // Send now and wait for the answer (a beacon sent while closing can be cut off).
  const [res] = await Promise.all([
    shop.waitForResponse((r) => r.url().includes("/v1/rum")),
    shop.evaluate(() => window.nexRum.flush()),
  ]);
  expect(res.status() === 202, `beacon answered ${res.status()}`);
  await shop.context().close();
}, { allow: [/ui walkthrough boom/] });

await step(page, "admin tokens: edit ingest limits", async () => {
  const row = main(page).locator("tr", { hasText: `ui-ingest-${RUN}` });
  await row.getByRole("button", { name: "Edit limits" }).click();
  await row.locator("input").nth(1).fill("unlimited");
  await row.getByRole("button", { name: "Save" }).click();
  await settle(page);
  await page.waitForTimeout(500);
  const text = await main(page).locator("tr", { hasText: `ui-ingest-${RUN}` }).innerText();
  expect(/500/.test(text) && /unlimited/i.test(text), `limits: ${text}`);
});

await step(page, "admin tokens: bad limit rejected in the form", async () => {
  const row = main(page).locator("tr", { hasText: `ui-ingest-${RUN}` });
  await row.getByRole("button", { name: "Edit limits" }).click();
  await row.locator("input").first().fill("lots");
  await row.getByRole("button", { name: "Save" }).click();
  await page.locator("main .error-box").waitFor();
  await row.getByRole("button", { name: "Cancel" }).click();
});

await step(page, "admin tokens: revoke", async () => {
  const row = main(page).locator("tr", { hasText: `ui-read-${RUN}` });
  await row.getByRole("button", { name: "Revoke" }).click();
  await settle(page);
  await page.waitForTimeout(500);
  expect(!(await main(page).locator("tr", { hasText: `ui-read-${RUN}` }).count()), "still listed");
  await page.getByLabel(/revoked/).check();
  await main(page).locator("tr", { hasText: `ui-read-${RUN}` }).getByText("revoked").waitFor();
});

await step(page, "audit log: filters, CSV", async () => {
  await go(page, "/admin/audit");
  await main(page).locator("table.data tbody tr").first().waitFor();
  await page.locator("main select").first().selectOption("token");
  await page.waitForFunction(() => {
    const t = document.querySelector("main table.data")?.textContent ?? "";
    return t.includes("token.") && !t.includes("auth.login");
  });
  await page.locator("main select").nth(1).selectOption("failure");
  await page.locator("main select").first().selectOption("auth");
  await waitText(page, /auth\.login[\s\S]*failure/);
  await page.locator("main select").nth(1).selectOption("");
  await page.locator("main select").first().selectOption("");
  await page.getByPlaceholder(/actor/).fill(ADMIN);
  await settle(page);
  const csv = await download(page, page.getByRole("link", { name: "⤓ CSV" }));
  expect(csv.body.split("\n").length > 2, "csv empty");
  if (await button(page, "Load more").count()) await button(page, "Load more").click();
  return `${csv.body.split("\n").length - 1} csv lines`;
});

await step(page, "settings: secrets redacted", async () => {
  await go(page, "/admin/settings");
  const text = await main(page).innerText();
  expect(!text.includes(PASSWORD), "admin password shown");
  expect(/redacted|•|\*\*\*/i.test(text) || !/bootstrap_admin_password\s+\S/.test(text), "secret not redacted");
});

await step(page, "theme: light and back", async () => {
  await page.getByRole("button", { name: /Light theme/ }).click();
  expect((await page.evaluate(() => document.documentElement.dataset.theme)) === "light", "theme not light");
  await go(page, "/services");
  await page.waitForTimeout(500);
  await page.screenshot({ path: `${SHOTS}/light-services.png`, fullPage: true });
  await page.getByRole("button", { name: /Dark theme/ }).click();
});

// ================================================================== alerts fire
await step(page, "alerts: rule fires and the webhook is called", async () => {
  await go(page, "/alerts");
  for (let i = 0; i < 24; i++) {
    if (await main(page).getByText(`ui-rule-${RUN}`).count()) break;
    await page.waitForTimeout(5000);
    await page.reload();
    await settle(page);
  }
  await main(page).getByText(`ui-rule-${RUN}`).first().waitFor({ timeout: 1000 });
  await go(page, "/alerts?tab=log");
  for (let i = 0; i < 12; i++) {
    if (await main(page).getByText(`ui-hook-${RUN}`).count()) break;
    await page.waitForTimeout(5000);
    await page.reload();
    await settle(page);
  }
  await main(page).getByText(`ui-hook-${RUN}`).first().waitFor({ timeout: 1000 });
});

await step(page, "browser page shows the site's page views", async () => {
  await go(page, `/browser?service=ui-browser-${RUN}`);
  for (let i = 0; i < 12 && /No browser data yet/.test(await main(page).innerText()); i++) {
    await page.waitForTimeout(5000);
    await page.reload();
    await settle(page);
  }
  await waitText(page, /\/products\/:id|\/products\/42/);
  await waitText(page, /ui walkthrough boom/);
});

await step(page, "uptime: checks report up", async () => {
  await go(page, "/uptime");
  await main(page).locator("tr", { hasText: `ui-http-${RUN}` }).click();
  await settle(page);
  const text = await main(page).innerText();
  expect(/\bup\b|100(\.0)?%/i.test(text), "no up status");
});

// ================================================================== viewer
// The viewer signs in in a second browser while the admin stays signed in.
const viewer = await newPage();
await step(viewer, "viewer: sign in, admin section hidden", async () => {
  await viewer.goto(BASE + "/login");
  await signIn(viewer, viewerEmail, viewerPassword);
  await viewer.waitForURL(/\/services/);
  await settle(viewer);
  expect(!(await viewer.locator(".sidebar").getByText("Users").count()), "admin nav shown to a viewer");
}, { allow: [/401/] });

await step(viewer, "viewer: admin pages refused gracefully", async () => {
  for (const p of ["/admin/users", "/admin/tokens", "/admin/audit", "/admin/settings"]) {
    await go(viewer, p);
    await main(viewer).getByText("Only admins can open this page.").waitFor();
  }
});

await step(viewer, "viewer: admin-only controls hidden or refused", async () => {
  await go(viewer, "/alerts?tab=rules");
  await main(viewer).locator("table.data, .empty").first().waitFor();
  expect(!(await button(viewer, "New rule").count()), "New rule offered to a viewer");
  await go(viewer, "/uptime");
  expect(!(await button(viewer, "New check").count()), "New check offered to a viewer");
  await go(viewer, "/slos");
  expect(!(await button(viewer, "+ New SLO").count()), "New SLO offered to a viewer");
  await go(viewer, "/incidents");
  await main(viewer).locator("table.data tbody tr a").first().click();
  await settle(viewer);
  await viewer.getByPlaceholder(/Add a note/).waitFor();
  expect(!(await button(viewer, "Resolve").count()) && !(await button(viewer, "Reopen").count()), "resolve offered");
  // A direct API call is refused, and the page keeps working.
  const status = await viewer.evaluate(async () => (await fetch("/api/v1/admin/users")).status);
  expect(status === 403, `admin API status ${status}`);
}, { allow: [/403/] });

await step(viewer, "viewer: saved search and dashboard of their own", async () => {
  await go(viewer, "/logs?q=level:error");
  await button(viewer, "☆ Save").click();
  await viewer.locator(".popover input").first().fill(`viewer search ${RUN}`);
  await viewer.locator(".popover").getByRole("button", { name: "Save" }).click();
  await viewer.locator(".popover").waitFor({ state: "detached" });
  expect(viewer.url().includes("q=level"), `query lost after saving: ${viewer.url()}`);
  await button(viewer, "Saved ▾").click();
  await viewer.locator(".popover").getByText(`viewer search ${RUN}`).waitFor();
  await go(viewer, "/dashboards");
  await viewer.getByPlaceholder("New dashboard name").fill(`viewer dash ${RUN}`);
  await button(viewer, "Create").click();
  await viewer.waitForURL(/\/dashboards\/\d+/);
  await noErrorBox(viewer);
});

await step(page, "admin users: sign the viewer out everywhere", async () => {
  await go(page, "/admin/users");
  const row = main(page).locator("tr", { hasText: viewerEmail });
  await row.getByRole("button", { name: "Sign out everywhere" }).click();
  await settle(page);
  await expectText(row.locator("td.num").first(), "0");
  await go(viewer, "/services");
  await viewer.waitForURL(/\/login/);
}, { allow: [/401/] });

await step(page, "admin users: delete the viewer", async () => {
  const row = main(page).locator("tr", { hasText: viewerEmail });
  await row.getByRole("button", { name: "Delete" }).click();
  await row.waitFor({ state: "detached" });
  await signIn(viewer, viewerEmail, viewerPassword);
  await viewer.getByRole("alert").waitFor();
  expect(!(await button(page, "Delete").first().isEnabled()), "own account deletable");
}, { allow: [/401/] });

async function expectText(loc, want) {
  for (let i = 0; i < 40 && (await loc.innerText()).trim() !== want; i++) await page.waitForTimeout(250);
  expect((await loc.innerText()).trim() === want, `want ${want}, got ${await loc.innerText()}`);
}

// ================================================================ narrow
const phone = await newPage({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true });
await step(phone, "narrow viewport (390px): every page fits the screen", async () => {
  await phone.goto(BASE + "/login");
  await signIn(phone, ADMIN, PASSWORD);
  await phone.waitForURL(/\/services/);
  const overflow = [];
  for (const p of ["/services", "/services/checkout", "/map", "/logs", "/traces", "/incidents", "/alerts", "/uptime",
    "/metrics", "/infra", "/dashboards", "/slos", "/admin/users", "/admin/tokens", "/admin/audit", "/admin/settings"]) {
    await phone.goto(BASE + p);
    await settle(phone);
    await phone.screenshot({ path: `${SHOTS}/narrow${p.replace(/\//g, "-")}.png`, fullPage: false });
    // Neither the page nor its scrolling content area may be wider than the
    // screen (wide tables scroll inside their own panel instead).
    const w = await phone.evaluate(() =>
      Math.max(document.documentElement.scrollWidth, document.querySelector("main .content")?.scrollWidth ?? 0),
    );
    if (w > 392) overflow.push(`${p}: ${w}px`);
  }
  expect(!overflow.length, `page wider than the screen: ${overflow.join(", ")}`);
}, { allow: [/401/] });

await step(phone, "narrow viewport: navigate with the menu strip", async () => {
  await phone.locator(".sidebar").getByRole("link", { name: "Settings" }).click();
  await phone.waitForURL(/\/admin\/settings/);
});

// ================================================================== sign out
await step(page, "sign out", async () => {
  await button(page, "Sign out").click();
  await page.waitForURL(/\/login/);
  await go(page, "/services");
  await page.waitForURL(/\/login/);
}, { allow: [/401/] });

await browser.close();
const failed = results.filter((r) => !r.ok);
console.log(`\n${results.length - failed.length}/${results.length} steps passed`);
for (const f of failed) console.log(`  FAIL ${f.name}: ${f.note}`);
process.exit(failed.length ? 1 : 0);
