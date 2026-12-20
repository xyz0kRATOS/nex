package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
)

// OIDCCallbackPath is where the identity provider sends the browser back to.
const OIDCCallbackPath = "/api/v1/auth/oidc/callback"

// OIDCSecretEnv is a short alias for NEX_SERVER_AUTH_OIDC_CLIENT_SECRET.
const OIDCSecretEnv = "NEX_OIDC_CLIENT_SECRET" //nolint:gosec // an environment variable name, not a credential

// OIDCConfig enables dashboard sign-in through an OpenID Connect identity
// provider (Google, Microsoft Entra ID, Okta, Keycloak, Authentik...). See
// docs/sso.md.
type OIDCConfig struct {
	Enabled bool `yaml:"enabled"`
	// Issuer is the provider's issuer URL; its discovery document is read
	// from <issuer>/.well-known/openid-configuration.
	Issuer string `yaml:"issuer"`
	// ClientID and ClientSecret identify nex to the provider. The secret is
	// best set with NEX_OIDC_CLIENT_SECRET; it is never logged or returned
	// by the API.
	ClientID     string `yaml:"client_id"`
	ClientSecret string `yaml:"client_secret" secret:"true"`
	// RedirectURL is the callback registered with the provider. Empty:
	// server.http.public_url + /api/v1/auth/oidc/callback.
	RedirectURL string `yaml:"redirect_url"`
	// Scopes requested; must include openid.
	Scopes []string `yaml:"scopes"`
	// DisplayName labels the login button ("Sign in with <display_name>").
	DisplayName string `yaml:"display_name"`
	// AllowedEmailDomains, when not empty, only admits users whose email is
	// in one of these domains.
	AllowedEmailDomains []string `yaml:"allowed_email_domains"`
	// RequireEmailVerified refuses identities whose email_verified claim is
	// not true.
	RequireEmailVerified bool `yaml:"require_email_verified"`
	// EmailClaim names the ID token claim holding the user's email.
	EmailClaim string `yaml:"email_claim"`
	// GroupsClaim names the ID token claim listing the user's groups.
	GroupsClaim string `yaml:"groups_claim"`
	// AdminGroups: members of any of these groups are admins, everyone else
	// gets DefaultRole. When set, roles are re-synced on every SSO login.
	AdminGroups []string `yaml:"admin_groups"`
	// DefaultRole for SSO users not in an admin group: admin or viewer.
	DefaultRole string `yaml:"default_role"`
	// AutoCreate creates an account on first SSO login (JIT provisioning).
	// Off: only users already linked to this provider can sign in.
	AutoCreate bool `yaml:"auto_create"`
	// LinkByEmail lets an SSO identity take over an existing local account
	// with the same (verified) email. Off by default: see docs/sso.md.
	LinkByEmail bool `yaml:"link_by_email"`
	// PasswordLogin false refuses email/password sign-in while OIDC is
	// enabled. Recovery: docs/sso.md ("Break glass").
	PasswordLogin bool `yaml:"password_login"`
}

func defaultOIDC() OIDCConfig {
	return OIDCConfig{
		Scopes:               []string{"openid", "email", "profile"},
		DisplayName:          "SSO",
		RequireEmailVerified: true,
		EmailClaim:           "email",
		GroupsClaim:          "groups",
		DefaultRole:          "viewer",
		AutoCreate:           true,
		PasswordLogin:        true,
	}
}

// OIDCRedirectURL is the callback URL: redirect_url, or one derived from
// public_url. Empty when neither is set.
func (s ServerConfig) OIDCRedirectURL() string {
	if s.Auth.OIDC.RedirectURL != "" {
		return s.Auth.OIDC.RedirectURL
	}
	if s.HTTP.PublicURL == "" {
		return ""
	}
	return strings.TrimRight(s.HTTP.PublicURL, "/") + OIDCCallbackPath
}

// PasswordLoginAllowed reports whether email/password sign-in is accepted.
// It can only be turned off while OIDC is enabled, so a misconfiguration
// can't lock everyone out.
func (a AuthConfig) PasswordLoginAllowed() bool {
	return !a.OIDC.Enabled || a.OIDC.PasswordLogin
}

func (s ServerConfig) validateOIDC() error {
	o := s.Auth.OIDC
	if !o.Enabled {
		return nil
	}
	const p = "server.auth.oidc."
	var errs []error
	if o.Issuer == "" {
		errs = append(errs, errors.New(p+"issuer: required when oidc is enabled"))
	} else if err := checkSecureURL(o.Issuer); err != nil {
		errs = append(errs, fmt.Errorf(p+"issuer: %w", err))
	}
	if strings.TrimSpace(o.ClientID) == "" {
		errs = append(errs, errors.New(p+"client_id: required when oidc is enabled"))
	}
	if r := s.OIDCRedirectURL(); r == "" {
		errs = append(errs, errors.New(p+"redirect_url: set it or server.http.public_url"))
	} else if err := checkHTTPURL(r); err != nil {
		errs = append(errs, fmt.Errorf(p+"redirect_url: %w", err))
	}
	if !slices.Contains(o.Scopes, "openid") {
		errs = append(errs, errors.New(p+`scopes: must include "openid"`))
	}
	if n := len(o.DisplayName); n == 0 || n > 64 {
		errs = append(errs, errors.New(p+"display_name: required, at most 64 characters"))
	}
	for _, d := range o.AllowedEmailDomains {
		if d == "" || strings.ContainsAny(d, "@ /") || d != strings.ToLower(d) {
			errs = append(errs, fmt.Errorf(p+"allowed_email_domains: %q must be a lower-case domain like example.com", d))
		}
	}
	if strings.TrimSpace(o.EmailClaim) == "" {
		errs = append(errs, errors.New(p+"email_claim: required"))
	}
	if len(o.AdminGroups) > 0 && strings.TrimSpace(o.GroupsClaim) == "" {
		errs = append(errs, errors.New(p+"groups_claim: required when admin_groups is set"))
	}
	if o.DefaultRole != "admin" && o.DefaultRole != "viewer" {
		errs = append(errs, fmt.Errorf(p+"default_role: must be admin or viewer (got %q)", o.DefaultRole))
	}
	return errors.Join(errs...)
}

// checkSecureURL requires https, except for loopback hosts (local testing):
// the client secret and authorization codes travel to this address.
func checkSecureURL(raw string) error {
	if err := checkHTTPURL(raw); err != nil {
		return err
	}
	u, _ := url.Parse(raw)
	if u.Scheme == "https" {
		return nil
	}
	h := u.Hostname()
	if ip := net.ParseIP(h); h == "localhost" || (ip != nil && ip.IsLoopback()) {
		return nil
	}
	return errors.New("must use https (plain http is only accepted for localhost)")
}
