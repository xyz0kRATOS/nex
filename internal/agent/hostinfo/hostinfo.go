// Package hostinfo detects the identity of the host the agent runs on, also
// when the agent itself runs inside a container with the host filesystem
// mounted at a root path.
package hostinfo

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/shirou/gopsutil/v4/common"
	"github.com/shirou/gopsutil/v4/host"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"

	"github.com/xyz0kRATOS/nex/internal/otlpx"
)

// Context returns ctx configured so gopsutil reads the host's /proc, /sys and
// /etc under rootPath (empty means the agent's own view).
func Context(ctx context.Context, rootPath string) context.Context {
	if rootPath == "" {
		return ctx
	}
	return context.WithValue(ctx, common.EnvKey, common.EnvMap{
		common.HostProcEnvKey: filepath.Join(rootPath, "proc"),
		common.HostSysEnvKey:  filepath.Join(rootPath, "sys"),
		common.HostEtcEnvKey:  filepath.Join(rootPath, "etc"),
		common.HostVarEnvKey:  filepath.Join(rootPath, "var"),
		common.HostRunEnvKey:  filepath.Join(rootPath, "run"),
		common.HostDevEnvKey:  filepath.Join(rootPath, "dev"),
		common.HostRootEnvKey: rootPath,
	})
}

// Info is the detected host identity.
type Info struct {
	Name string
	ID   string
	OS   string
	Arch string
}

// Detect reads the host identity. $NEX_HOSTNAME overrides the name. With
// rootPath set (agent in a container), the hostname and machine id come from
// the mounted host /etc rather than the container's own.
func Detect(ctx context.Context, rootPath string) Info {
	info := Info{OS: runtime.GOOS, Arch: runtime.GOARCH, Name: os.Getenv("NEX_HOSTNAME")}
	if rootPath != "" {
		if info.Name == "" {
			info.Name = readTrim(filepath.Join(rootPath, "etc", "hostname"))
		}
		info.ID = readTrim(filepath.Join(rootPath, "etc", "machine-id"))
	}
	if info.Name == "" {
		if h, err := os.Hostname(); err == nil {
			info.Name = h
		}
	}
	if info.ID == "" {
		if hi, err := host.InfoWithContext(Context(ctx, rootPath)); err == nil {
			info.ID = hi.HostID
		}
	}
	return info
}

// Attributes renders the identity as OTel resource attributes.
func (i Info) Attributes() []*commonpb.KeyValue {
	attrs := []*commonpb.KeyValue{otlpx.Str("host.name", i.Name), otlpx.Str("os.type", i.OS), otlpx.Str("host.arch", i.Arch)}
	if i.ID != "" {
		attrs = append(attrs, otlpx.Str("host.id", i.ID))
	}
	return attrs
}

func readTrim(p string) string {
	b, err := os.ReadFile(p) //nolint:gosec // fixed paths under the configured host root
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
