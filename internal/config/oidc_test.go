package config

import (
	"strings"
	"testing"
)

func validOIDC() Config {
	c := Default()
	c.Server.HTTP.PublicURL = "https://nex.example.com/"
	c.Server.Auth.OIDC.Enabled = true
	c.Server.Auth.OIDC.Issuer = "https://idp.example.com"
	c.Server.Auth.OIDC.ClientID = "nex"
	return c
}

func TestOIDCValidation(t *testing.T) {
	c := validOIDC()
	if err := c.ValidateServer(); err != nil {
		t.Fatalf("valid oidc config rejected: %v", err)
	}
	if got := c.Server.OIDCRedirectURL(); got != "https://nex.example.com/api/v1/auth/oidc/callback" {
		t.Fatalf("redirect = %q", got)
	}
	cases := map[string]func(*Config){
		"issuer: required":         func(c *Config) { c.Server.Auth.OIDC.Issuer = "" },
		"must use https":           func(c *Config) { c.Server.Auth.OIDC.Issuer = "http://idp.example.com" },
		"client_id: required":      func(c *Config) { c.Server.Auth.OIDC.ClientID = "" },
		"redirect_url: set it":     func(c *Config) { c.Server.HTTP.PublicURL = "" },
		`must include "openid"`:    func(c *Config) { c.Server.Auth.OIDC.Scopes = []string{"email"} },
		"display_name":             func(c *Config) { c.Server.Auth.OIDC.DisplayName = "" },
		"lower-case domain":        func(c *Config) { c.Server.Auth.OIDC.AllowedEmailDomains = []string{"@Example.com"} },
		"default_role":             func(c *Config) { c.Server.Auth.OIDC.DefaultRole = "owner" },
		"groups_claim: required":   func(c *Config) { c.Server.Auth.OIDC.AdminGroups = []string{"ops"}; c.Server.Auth.OIDC.GroupsClaim = "" },
		"redirect_url: must be an": func(c *Config) { c.Server.Auth.OIDC.RedirectURL = "/relative" },
	}
	for want, mut := range cases {
		c := validOIDC()
		mut(&c)
		err := c.ValidateServer()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v", want, err)
		}
	}
	// Loopback issuers may use plain http (local testing).
	c = validOIDC()
	c.Server.Auth.OIDC.Issuer = "http://127.0.0.1:5556/dex"
	if err := c.ValidateServer(); err != nil {
		t.Errorf("loopback http issuer rejected: %v", err)
	}
	// Disabled: nothing is checked.
	c = Default()
	c.Server.Auth.OIDC.Issuer = "nonsense"
	if err := c.ValidateServer(); err != nil {
		t.Errorf("disabled oidc validated: %v", err)
	}
}

func TestPasswordLoginCannotBeDisabledWithoutOIDC(t *testing.T) {
	c := Default()
	c.Server.Auth.OIDC.PasswordLogin = false
	if !c.Server.Auth.PasswordLoginAllowed() {
		t.Fatal("password login refused while OIDC is off: lockout")
	}
	c.Server.Auth.OIDC.Enabled = true
	if c.Server.Auth.PasswordLoginAllowed() {
		t.Fatal("password_login false ignored with OIDC on")
	}
}

func TestOIDCSecretEnvAndRedaction(t *testing.T) {
	l, err := load("", env(map[string]string{OIDCSecretEnv: "short-alias-secret"}), files(nil))
	if err != nil {
		t.Fatal(err)
	}
	if l.Config.Server.Auth.OIDC.ClientSecret != "short-alias-secret" {
		t.Fatalf("alias not applied: %q", l.Config.Server.Auth.OIDC.ClientSecret)
	}
	l, err = load("", env(map[string]string{OIDCSecretEnv: "short", "NEX_SERVER_AUTH_OIDC_CLIENT_SECRET": "full"}), files(nil))
	if err != nil {
		t.Fatal(err)
	}
	if l.Config.Server.Auth.OIDC.ClientSecret != "full" {
		t.Fatalf("full env name should win: %q", l.Config.Server.Auth.OIDC.ClientSecret)
	}
	out, err := l.Config.YAML()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "client_secret: "+redactedValue) {
		t.Fatalf("client secret not redacted:\n%s", out)
	}
}
