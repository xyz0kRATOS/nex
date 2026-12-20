import { useState, type FormEvent } from "react";
import { useNavigate, useSearch } from "@tanstack/react-router";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api, ApiError } from "../api/client";
import type { AuthProviders, User } from "../api/types";
import { safeRedirect, ssoLoginHref } from "../lib/redirect";

/** Shown after a failed single sign-on; the server log says which check failed. */
const SSO_ERROR = "Single sign-on failed. Try again, or ask an administrator to check the server log.";

export function LoginPage() {
  const navigate = useNavigate();
  const qc = useQueryClient();
  const search = useSearch({ strict: false }) as { redirect?: string; error?: string };
  const [email, setEmail] = useState("admin@localhost");
  const [password, setPassword] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const providers = useQuery({
    queryKey: ["auth-providers"],
    queryFn: () => api.get<AuthProviders>("/auth/providers"),
    staleTime: 5 * 60_000,
  });
  // Until the providers are known (or if the request fails), offer the
  // password form: it is the default and the server enforces the policy.
  const passwordOn = providers.data?.password ?? true;
  const oidc = providers.data?.oidc;

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError("");
    try {
      const user = await api.post<User>("/auth/login", { email, password });
      qc.setQueryData(["me"], user);
      // Only follow same-app relative redirects.
      void navigate({ href: safeRedirect(search.redirect) });
    } catch (err) {
      setError(err instanceof ApiError ? err.message : "Sign-in failed");
    } finally {
      setBusy(false);
    }
  };

  const shownError = error || (search.error === "sso" ? SSO_ERROR : "");

  return (
    <div className="login-wrap">
      <form className="panel login-card" onSubmit={(e) => void submit(e)}>
        <div className="brand" style={{ padding: 0 }}>
          <span className="brand-mark">n</span> nex
        </div>
        <h1>Sign in</h1>
        {oidc && (
          <a
            className={passwordOn ? "btn" : "btn primary"}
            href={ssoLoginHref(oidc.login_url, search.redirect)}
          >
            Sign in with {oidc.name}
          </a>
        )}
        {oidc && passwordOn && <div className="login-or">or</div>}
        {passwordOn && (
          <>
            <div className="field">
              <label htmlFor="email">Email</label>
              <input
                id="email"
                className="input"
                type="email"
                autoComplete="username"
                value={email}
                onChange={(e) => setEmail(e.target.value)}
                required
              />
            </div>
            <div className="field">
              <label htmlFor="password">Password</label>
              <input
                id="password"
                className="input"
                type="password"
                autoComplete="current-password"
                value={password}
                onChange={(e) => setPassword(e.target.value)}
                required
                autoFocus
              />
            </div>
          </>
        )}
        {shownError && (
          <div className="err" role="alert">
            {shownError}
          </div>
        )}
        {passwordOn && (
          <button className="btn primary" type="submit" disabled={busy}>
            {busy ? "Signing in…" : "Sign in"}
          </button>
        )}
        {passwordOn && !oidc && (
          <div className="help">
            First start? The admin password is printed once in the server log:{" "}
            <code>docker compose logs nex-server | grep "first admin"</code>
          </div>
        )}
      </form>
    </div>
  );
}
