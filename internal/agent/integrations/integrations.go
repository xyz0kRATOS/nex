// Package integrations holds declarative presets for well-known software
// (nginx, Caddy, PostgreSQL, MySQL, Redis): where their logs live, which log
// parser understands them, which metrics endpoint they expose, and which
// Docker images run them. agent.integrations entries expand into file-tail
// and scrape configuration; Docker containers are matched by image name so
// their logs get the right parser with no configuration at all.
package integrations

import (
	"net/url"
	"strings"

	"github.com/xyz0kRATOS/nex/internal/agent/logparse"
	"github.com/xyz0kRATOS/nex/internal/config"
)

// Preset describes one piece of software.
type Preset struct {
	Type      string
	LogFormat string   // logparse format for its logs
	Logs      []string // default log globs on Linux
	WinLogs   []string // default log globs on Windows
	// Metrics is the default scrape URL ("" = the software exposes no
	// Prometheus endpoint by itself; see Exporter).
	Metrics       string
	MetricsFormat string // scrape format for Metrics ("" = prometheus)
	// Exporter documents the standard Prometheus exporter, for software
	// without native metrics.
	Exporter string
	// Images are Docker image names (the last path segment, without tag)
	// that run this software.
	Images []string
}

// Presets is the integration table. Keep it in sync with docs/integrations.md.
var Presets = []Preset{
	{
		Type:          "nginx",
		LogFormat:     logparse.FormatNginx,
		Logs:          []string{"/var/log/nginx/access.log", "/var/log/nginx/error.log"},
		WinLogs:       []string{`C:\nginx\logs\access.log`, `C:\nginx\logs\error.log`},
		MetricsFormat: "nginx_stub_status",
		Exporter:      "nginx/nginx-prometheus-exporter (:9113/metrics), or point metrics: at a stub_status location",
		Images:        []string{"nginx", "nginx-unprivileged", "openresty"},
	},
	{
		Type:      "caddy",
		LogFormat: logparse.FormatCaddy,
		Logs:      []string{"/var/log/caddy/*.log"},
		WinLogs:   []string{`C:\caddy\logs\*.log`},
		Metrics:   "http://localhost:2019/metrics",
		Images:    []string{"caddy"},
	},
	{
		Type:      "postgres",
		LogFormat: logparse.FormatPostgres,
		Logs:      []string{"/var/log/postgresql/*.log"},
		WinLogs:   []string{`C:\Program Files\PostgreSQL\*\data\log\*.log`},
		Exporter:  "prometheuscommunity/postgres-exporter (:9187/metrics)",
		Images:    []string{"postgres", "postgresql", "postgis", "timescaledb", "timescaledb-ha"},
	},
	{
		Type:      "mysql",
		LogFormat: logparse.FormatMySQL,
		Logs:      []string{"/var/log/mysql/error.log", "/var/log/mysqld.log", "/var/log/mariadb/mariadb.log"},
		WinLogs:   []string{`C:\ProgramData\MySQL\MySQL Server *\Data\*.err`},
		Exporter:  "prom/mysqld-exporter (:9104/metrics)",
		Images:    []string{"mysql", "mariadb", "percona-server", "mysql-server"},
	},
	{
		Type:      "redis",
		LogFormat: logparse.FormatRedis,
		Logs:      []string{"/var/log/redis/*.log"},
		WinLogs:   []string{`C:\Program Files\Redis\*.log`},
		Exporter:  "oliver006/redis_exporter (:9121/metrics)",
		Images:    []string{"redis", "valkey", "redis-stack-server", "keydb"},
	},
}

// Lookup returns the preset for type t.
func Lookup(t string) (Preset, bool) {
	for _, p := range Presets {
		if p.Type == t {
			return p, true
		}
	}
	return Preset{}, false
}

// Expand turns agent.integrations entries into file collectors and scrape
// targets. goos selects the default log paths. Unknown types are skipped
// (config validation rejects them).
func Expand(ins []config.Integration, goos string) ([]config.FileCollector, []config.ScrapeTarget) {
	var files []config.FileCollector
	var targets []config.ScrapeTarget
	for _, in := range ins {
		p, ok := Lookup(in.Type)
		if !ok {
			continue
		}
		service := in.Service
		if service == "" {
			service = p.Type
		}
		logs := in.Logs
		if logs == nil {
			logs = p.Logs
			if goos == "windows" {
				logs = p.WinLogs
			}
		}
		if len(logs) > 0 {
			files = append(files, config.FileCollector{
				Include: append([]string(nil), logs...),
				Exclude: []string{"*.gz", "*.zip", "*.[0-9]"},
				Service: service,
				Format:  p.LogFormat,
			})
		}
		u := in.Metrics
		if u == "" {
			u = p.Metrics
		}
		if u != "" && u != "none" {
			targets = append(targets, config.ScrapeTarget{
				URL:     u,
				Service: service,
				Format:  metricsFormat(p, u),
				Labels:  map[string]string{"nex.integration": p.Type},
			})
		}
	}
	return files, targets
}

// metricsFormat: a URL ending in /metrics is a Prometheus endpoint (an
// exporter); anything else uses the preset's native format.
func metricsFormat(p Preset, raw string) string {
	if p.MetricsFormat == "" {
		return ""
	}
	if u, err := url.Parse(raw); err == nil && strings.HasSuffix(u.Path, "/metrics") {
		return ""
	}
	return p.MetricsFormat
}

// ImageFormat returns the log format for a Docker image reference such as
// "docker.io/library/nginx:1.27-alpine" or "bitnami/postgresql@sha256:...",
// or "" when the image is not a known integration.
func ImageFormat(image string) string {
	name := image
	if i := strings.IndexByte(name, '@'); i >= 0 {
		name = name[:i]
	}
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	if i := strings.IndexByte(name, ':'); i >= 0 {
		name = name[:i]
	}
	name = strings.ToLower(name)
	for _, p := range Presets {
		for _, img := range p.Images {
			if img == name {
				return p.LogFormat
			}
		}
	}
	return ""
}
