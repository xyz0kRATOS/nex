package integrations

import (
	"slices"
	"testing"

	"github.com/xyz0kRATOS/nex/internal/config"
)

func TestPresetsMatchConfigTypes(t *testing.T) {
	var types []string
	for _, p := range Presets {
		types = append(types, p.Type)
		if !slices.Contains(config.LogFormats, p.LogFormat) {
			t.Errorf("%s: log format %q not accepted by config", p.Type, p.LogFormat)
		}
		if len(p.Logs) == 0 || len(p.WinLogs) == 0 || len(p.Images) == 0 {
			t.Errorf("%s: incomplete preset", p.Type)
		}
		if p.Metrics == "" && p.Exporter == "" {
			t.Errorf("%s: no metrics source documented", p.Type)
		}
	}
	slices.Sort(types)
	if !slices.Equal(types, config.IntegrationTypes) {
		t.Fatalf("presets %v != config.IntegrationTypes %v", types, config.IntegrationTypes)
	}
}

func TestExpand(t *testing.T) {
	files, targets := Expand([]config.Integration{
		{Type: "nginx", Metrics: "http://127.0.0.1:8080/nginx_status"},
		{Type: "caddy"},
		{Type: "postgres", Service: "orders-db", Metrics: "http://localhost:9187/metrics"},
		{Type: "redis", Logs: []string{}},                  // explicit: no logs
		{Type: "mysql", Logs: []string{"/data/mysql.err"}}, // override
		{Type: "nginx", Logs: []string{}, Metrics: "http://localhost:9113/metrics"},
		{Type: "caddy", Logs: []string{}, Metrics: "none"},
		{Type: "unknown"},
	}, "linux")

	if len(files) != 4 {
		t.Fatalf("files = %+v", files)
	}
	if f := files[0]; f.Format != "nginx" || f.Service != "nginx" || f.Include[0] != "/var/log/nginx/access.log" {
		t.Errorf("nginx files = %+v", f)
	}
	if f := files[2]; f.Service != "orders-db" || f.Format != "postgres" {
		t.Errorf("postgres files = %+v", f)
	}
	if f := files[3]; f.Include[0] != "/data/mysql.err" || f.Format != "mysql" {
		t.Errorf("mysql override = %+v", f)
	}

	if len(targets) != 4 {
		t.Fatalf("targets = %+v", targets)
	}
	want := []struct{ url, format, service string }{
		{"http://127.0.0.1:8080/nginx_status", "nginx_stub_status", "nginx"},
		{"http://localhost:2019/metrics", "", "caddy"},
		{"http://localhost:9187/metrics", "", "orders-db"},
		{"http://localhost:9113/metrics", "", "nginx"}, // exporter: prometheus format
	}
	for i, w := range want {
		g := targets[i]
		if g.URL != w.url || g.Format != w.format || g.Service != w.service || g.Labels["nex.integration"] == "" {
			t.Errorf("target %d = %+v, want %+v", i, g, w)
		}
	}

	win, _ := Expand([]config.Integration{{Type: "nginx"}}, "windows")
	if win[0].Include[0] != `C:\nginx\logs\access.log` {
		t.Errorf("windows paths = %v", win[0].Include)
	}
}

func TestImageFormat(t *testing.T) {
	for img, want := range map[string]string{
		"nginx":                                 "nginx",
		"nginx:1.27-alpine":                     "nginx",
		"docker.io/library/postgres:16":         "postgres",
		"bitnami/postgresql@sha256:abcdef":      "postgres",
		"registry.local:5000/team/redis:7":      "redis",
		"mariadb:11":                            "mysql",
		"caddy:2":                               "caddy",
		"ghcr.io/acme/api:1.0":                  "",
		"nginxinc/nginx-unprivileged:stable":    "nginx",
		"timescale/timescaledb-ha:pg16-latest":  "postgres",
		"valkey/valkey:8":                       "redis",
		"localhost:5000/my-postgres-backup:1.0": "",
	} {
		if got := ImageFormat(img); got != want {
			t.Errorf("ImageFormat(%q) = %q, want %q", img, got, want)
		}
	}
}
