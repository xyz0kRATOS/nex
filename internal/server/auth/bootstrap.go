package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/xyz0kRATOS/nex/internal/config"
)

// BundledAgentTokenName names the token provisioned for a co-located agent.
const BundledAgentTokenName = "bundled-agent"

// Bootstrap prepares a fresh install: it creates the first admin when there
// are no users, and provisions the co-located agent's ingest token file.
func (a *Auth) Bootstrap(ctx context.Context, cfg config.AuthConfig, log *slog.Logger) error {
	n, err := a.UserCount(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		pw, generated := cfg.BootstrapAdminPassword, false
		if pw == "" {
			if pw, err = GeneratePassword(); err != nil {
				return err
			}
			generated = true
		}
		if _, err := a.CreateUser(ctx, cfg.BootstrapAdminEmail, pw, RoleAdmin); err != nil {
			return fmt.Errorf("create admin: %w", err)
		}
		if generated {
			// Printed once, on first start only, so the operator can log in.
			log.Warn("created the first admin user; change this password after logging in",
				"email", cfg.BootstrapAdminEmail, "password", pw)
		} else {
			log.Info("created the first admin user", "email", cfg.BootstrapAdminEmail)
		}
	}
	if cfg.AgentTokenFile != "" {
		return a.ensureAgentToken(ctx, cfg.AgentTokenFile, log)
	}
	return nil
}

// ensureAgentToken keeps a valid ingest token in path, creating one if the
// file is missing or holds a revoked/unknown token.
func (a *Auth) ensureAgentToken(ctx context.Context, path string, log *slog.Logger) error {
	if b, err := os.ReadFile(path); err == nil { //nolint:gosec // operator-configured path
		if _, _, verr := a.VerifyToken(ctx, strings.TrimSpace(string(b)), KindIngest); verr == nil {
			return nil
		}
		log.Warn("agent token file holds an invalid token; issuing a new one", "path", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read agent token file: %w", err)
	}
	secret, _, err := a.CreateToken(ctx, BundledAgentTokenName, KindIngest)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(secret+"\n"), 0o640); err != nil { //nolint:gosec // readable by the agent's group
		return fmt.Errorf("write agent token file: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	log.Info("provisioned ingest token for the bundled agent", "path", path)
	return nil
}
