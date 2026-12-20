package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"go.yaml.in/yaml/v3"
)

// SearchPaths are tried in order when no config path is given.
// On Windows the system-wide file is %ProgramData%\nex\nex.yaml.
var SearchPaths = []string{"nex.yaml", platformDir("/etc/nex/nex.yaml", "nex.yaml")}

// Loaded is a resolved configuration and where it came from.
type Loaded struct {
	Config Config
	// Source is the file that was read, or "" when only defaults and env were used.
	Source string
}

// Load resolves the config: defaults, then the YAML file, then NEX_* env vars.
// path may be empty, in which case $NEX_CONFIG and then SearchPaths are tried;
// it is not an error for none of those to exist. An explicitly given path that
// does not exist is an error.
func Load(path string) (Loaded, error) {
	return load(path, os.LookupEnv, os.ReadFile)
}

func load(path string, lookup func(string) (string, bool), readFile func(string) ([]byte, error)) (Loaded, error) {
	cfg := Default()
	explicit := path != ""
	if !explicit {
		if p, ok := lookup("NEX_CONFIG"); ok && p != "" {
			path, explicit = p, true
		}
	}

	var source string
	candidates := SearchPaths
	if explicit {
		candidates = []string{path}
	}
	for _, p := range candidates {
		data, err := readFile(p)
		if errors.Is(err, fs.ErrNotExist) && !explicit {
			continue
		}
		if err != nil {
			return Loaded{}, fmt.Errorf("read config: %w", err)
		}
		if err := decodeYAML(data, &cfg); err != nil {
			return Loaded{}, fmt.Errorf("parse %s: %w", p, err)
		}
		source = p
		break
	}

	if err := applyEnv(&cfg, lookup); err != nil {
		return Loaded{}, err
	}
	// NEX_OIDC_CLIENT_SECRET is a short alias; the full variable name wins.
	if v, ok := lookup(OIDCSecretEnv); ok && v != "" {
		if _, full := lookup("NEX_SERVER_AUTH_OIDC_CLIENT_SECRET"); !full {
			cfg.Server.Auth.OIDC.ClientSecret = v
		}
	}
	return Loaded{Config: cfg, Source: source}, nil
}

// decodeYAML decodes strictly: unknown keys are errors so typos don't go unnoticed.
func decodeYAML(data []byte, cfg *Config) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}
