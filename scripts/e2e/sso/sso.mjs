// Browser half of sso.sh: headless Chromium signs in to nex through
// Keycloak. Run inside the Playwright image on the sso.sh Docker network.
//
//   node sso.mjs SCENARIO
//
// Prints PASS/FAIL lines and exits 1 if anything failed. Each scenario
// starts from fresh browser contexts (no cookies), except where noted.
import { chromium } from "playwright";

const NEX = process.env.NEX_URL; // e.g. http://nex.nexsso.test:8080
const ISSUER = process.env.ISSUER; // e.g. https://kc.nexsso.test:8443/realms/nexsso
const scenario = process.argv[2];
let fails = 0;
const pass = (m) => console.log(`PASS ${m}`);
const fail = (m) => {
  console.log(`FAIL ${m}`);
  fails++;
};
const check = (name, ok, detail = "") => (ok ? pass(name) : fail(`${name}${detail ? ": " + detail : ""}`));

const browser = await chromium.launch();
// Keycloak's certificate comes from the script's private CA. The image runs
// with LANG=C.UTF-8, which Chromium turns into navigator.language "C": uPlot
// then throws from new Intl.NumberFormat("C") and the dashboard stays blank,
// so set a real locale like any desktop browser has.
const newContext = () => browser.newContext({ ignoreHTTPSErrors: true, locale: "en-US" });

async function me(page) {
  return page.evaluate(async () => {
    const r = await fetch("/api/v1/auth/me");
    return r.ok ? r.json() : { status: r.status };
  });
}

// keycloakLogin fills Keycloak's login form, if it is shown (an existing
// Keycloak session skips it).
async function keycloakLogin(page, user, password) {
  await page.waitForURL((u) => u.href.startsWith(NEX) || u.href.startsWith(ISSUER), { timeout: 20000 });
  if (!page.url().startsWith(ISSUER)) return false;
  await page.fill("#username", user);
  await page.fill("#password", password);
  await Promise.all([page.waitForURL((u) => !u.href.startsWith(ISSUER), { timeout: 20000 }), page.click("#kc-login")]);
  return true;
}

// ssoSignIn opens path in nex, which sends an anonymous browser to the
// login page, clicks the SSO button and signs in at Keycloak.
async function ssoSignIn(page, path, user, password) {
  await page.goto(NEX + path);
  await page.waitForURL(/\/login/, { timeout: 20000 });
  const button = page.getByRole("link", { name: "Sign in with Keycloak" });
  await button.waitFor({ timeout: 10000 });
  const href = await button.getAttribute("href");
  let authURL = "";
  page.on("request", (r) => {
    if (r.url().startsWith(ISSUER + "/protocol/openid-connect/auth")) authURL = r.url();
  });
  await button.click();
  await keycloakLogin(page, user, password);
  await page.waitForLoadState("networkidle");
  return { href, authURL };
}

const scenarios = {
  // Password sign-in on, alice in nex-admins: the full flow.
  async main() {
    const ctx = await newContext();
    const page = await ctx.newPage();
    await page.goto(NEX + "/login");
    const button = page.getByRole("link", { name: "Sign in with Keycloak" });
    await button.waitFor({ timeout: 15000 });
    pass("login page shows 'Sign in with Keycloak'");
    check("password form shown next to it", await page.locator("#password").isVisible());

    const deep = "/logs?q=service%3Acheckout%20level%3Aerror";
    const { href, authURL } = await ssoSignIn(page, deep, "alice", "alice-password");
    check("button carries next=", href?.includes("next=%2Flogs%3Fq%3D"), href);
    const q = new URL(authURL).searchParams;
    check("authorization request uses PKCE S256", q.get("code_challenge_method") === "S256" && !!q.get("code_challenge"), authURL);
    check("authorization request has state and nonce", !!q.get("state") && !!q.get("nonce"));
    check("redirect_uri is the public callback", q.get("redirect_uri") === NEX + "/api/v1/auth/oidc/callback", q.get("redirect_uri"));
    const landed = new URL(page.url());
    check(
      "deep link preserved after sign-in",
      landed.pathname === "/logs" && landed.searchParams.get("q") === "service:checkout level:error",
      page.url(),
    );
    const m = await me(page);
    check("JIT account for alice@example.com", m.email === "alice@example.com", JSON.stringify(m));
    check("nex-admins member is admin", m.role === "admin", m.role);
    const cookies = await ctx.cookies();
    check("flow cookie cleared after the callback", !cookies.some((c) => c.name === "nex_oidc"));
    const session = cookies.find((c) => c.name === "nex_session");
    check("session cookie is HttpOnly, SameSite=Lax", session?.httpOnly && session?.sameSite === "Lax", JSON.stringify(session));

    // Open redirects: the Keycloak session signs alice in again without a
    // form. Values are as they appear in the query string (%09 is a tab).
    // nex allows 10 callbacks a minute per client: this scenario uses 9.
    const evils = [
      "%2F%2Fevil.example%2Fx",
      "%2F%5Cevil.example",
      "https%3A%2F%2Fevil.example%2F",
      "%2F%09%2Fevil.example",
      "%2Flogin%3Fredirect%3D%2F%2Fevil.example",
      "%2Fapi%2Fv1%2Fauth%2Fme",
      "javascript:alert(1)",
    ];
    for (const evil of evils) {
      await page.goto(`${NEX}/api/v1/auth/oidc/login?next=${evil}`);
      await keycloakLogin(page, "alice", "alice-password");
      await page.waitForLoadState("networkidle");
      const u = new URL(page.url());
      check(`next=${evil} refused`, u.origin === NEX && u.pathname === "/services", page.url());
    }
    // The login page sanitizes ?redirect= before building the button link.
    await page.evaluate(() => fetch("/api/v1/auth/logout", { method: "POST", headers: { "Content-Type": "application/json" } }));
    await page.goto(NEX + "/login?redirect=" + encodeURIComponent("//evil.example"));
    const href2 = await page.getByRole("link", { name: "Sign in with Keycloak" }).getAttribute("href");
    check("login page sanitizes ?redirect=", href2 === "/api/v1/auth/oidc/login?next=%2Fservices", href2);

    // Sign out from the dashboard.
    const ctx2 = await newContext();
    const p2 = await ctx2.newPage();
    await ssoSignIn(p2, "/services", "alice", "alice-password");
    await p2.getByRole("button", { name: "Sign out" }).click();
    await p2.waitForURL(/\/login/, { timeout: 10000 });
    const after = await me(p2);
    check("sign out ends the nex session", after.status === 401, JSON.stringify(after));
    await ctx2.close();
    await ctx.close();
  },

  // bob: verified, example.com, not in nex-admins.
  async viewer() {
    const ctx = await newContext();
    const page = await ctx.newPage();
    await ssoSignIn(page, "/services", "bob", "bob-password");
    const m = await me(page);
    check("bob signs in as viewer", m.email === "bob@example.com" && m.role === "viewer", JSON.stringify(m));
    const r = await page.evaluate(async () => (await fetch("/api/v1/admin/users")).status);
    check("viewer gets 403 on the admin API", r === 403, String(r));
    await ctx.close();
  },

  // Identities the policy refuses: generic error, no session.
  async refused() {
    for (const [user, why] of [
      ["carol", "unverified email"],
      ["dave", "email domain not allowed"],
    ]) {
      const ctx = await newContext();
      const page = await ctx.newPage();
      await ssoSignIn(page, "/services", user, `${user}-password`);
      const u = new URL(page.url());
      check(`${why} (${user}) lands on /login?error=sso`, u.pathname === "/login" && u.searchParams.get("error") === "sso", page.url());
      const alert = await page.getByRole("alert").textContent({ timeout: 5000 }).catch(() => "");
      check(`${why}: generic message only`, alert.startsWith("Single sign-on failed.") && !/verif|domain/i.test(alert), alert);
      const m = await me(page);
      check(`${why}: no session`, m.status === 401, JSON.stringify(m));
      await ctx.close();
    }
    // A callback without the flow cookie (a crafted link) is refused.
    const ctx = await newContext();
    const page = await ctx.newPage();
    await page.goto(NEX + "/api/v1/auth/oidc/callback?state=forged&code=forged");
    check("callback without flow cookie refused", page.url().includes("/login?error=sso"), page.url());
    await ctx.close();
  },

  // alice signs in again after leaving nex-admins at Keycloak.
  async demoted() {
    const ctx = await newContext();
    const page = await ctx.newPage();
    await ssoSignIn(page, "/services", "alice", "alice-password");
    const m = await me(page);
    check("alice demoted to viewer at next sign-in", m.email === "alice@example.com" && m.role === "viewer", JSON.stringify(m));
    await ctx.close();
  },

  // Entra-style settings (docs/sso.md): email_claim: preferred_username,
  // require_email_verified: false. erin's username is erin@example.com, her
  // (verified) email is another address.
  async entra() {
    const ctx = await newContext();
    const page = await ctx.newPage();
    await ssoSignIn(page, "/services", "erin@example.com", "erin-password");
    const m = await me(page);
    check("preferred_username as the email", m.email === "erin@example.com", JSON.stringify(m));
    await ctx.close();
  },

  // Same claim with require_email_verified: true: email_verified is about
  // the email claim, not preferred_username, so erin is refused.
  async entraStrict() {
    const ctx = await newContext();
    const page = await ctx.newPage();
    await ssoSignIn(page, "/services", "erin@example.com", "erin-password");
    check("verified email does not vouch for preferred_username", page.url().includes("/login?error=sso"), page.url());
    await ctx.close();
  },

  // The dashboard's Test buttons on Alerts, Channels (admin password
  // sign-in; ADMIN_PASSWORD is passed by sso.sh).
  async testButtons() {
    const ctx = await newContext();
    const page = await ctx.newPage();
    await page.goto(NEX + "/login");
    await page.fill("#email", "admin@localhost");
    await page.fill("#password", process.env.ADMIN_PASSWORD);
    await Promise.all([page.waitForURL(/\/services/), page.getByRole("button", { name: "Sign in" }).click()]);
    await page.goto(NEX + "/alerts?tab=channels");
    for (const [name, want] of [
      ["hook", "sent ✓"],
      ["bad", "failed: endpoint returned HTTP 400"],
    ]) {
      const row = page.locator("tr", { has: page.locator("td.mono", { hasText: new RegExp(`^${name}\\b`) }) });
      await row.getByRole("button", { name: "Test" }).click();
      const shown = await row
        .locator("span.ok, span.err")
        .textContent({ timeout: 15000 })
        .catch(() => "");
      check(`Test button on ${name} shows "${want}"`, shown.trim() === want, shown);
    }
    await ctx.close();
  },

  // password_login: false.
  async nopassword() {
    const ctx = await newContext();
    const page = await ctx.newPage();
    await page.goto(NEX + "/login");
    const button = page.getByRole("link", { name: "Sign in with Keycloak" });
    await button.waitFor({ timeout: 15000 });
    check("password form hidden", (await page.locator("#password").count()) === 0);
    check("SSO button is the primary action", ((await button.getAttribute("class")) ?? "").includes("primary"));
    await ssoSignIn(page, "/services", "bob", "bob-password");
    const m = await me(page);
    check("SSO still works without password sign-in", m.email === "bob@example.com", JSON.stringify(m));
    await ctx.close();
  },
};

try {
  if (!scenarios[scenario]) throw new Error(`unknown scenario ${scenario}`);
  await scenarios[scenario]();
} catch (e) {
  fail(`${scenario}: ${e.stack ?? e}`);
} finally {
  await browser.close();
}
process.exit(fails ? 1 : 0);
