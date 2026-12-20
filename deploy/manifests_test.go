package deploy

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"text/template"

	"go.yaml.in/yaml/v3"

	"github.com/xyz0kRATOS/nex/internal/config"
)

// These tests validate deploy/kubernetes and the Helm chart without a
// cluster or the helm binary: the chart is rendered with text/template and
// the subset of Helm's functions it uses, every document is parsed, and
// structural and security properties are checked.

type doc = map[string]any

func decodeDocs(t *testing.T, name string, data []byte) []doc {
	t.Helper()
	var out []doc
	dec := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var d doc
		err := dec.Decode(&d)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("%s: invalid YAML: %v", name, err)
		}
		if d != nil {
			out = append(out, d)
		}
	}
}

func plainManifests(t *testing.T) []doc {
	t.Helper()
	var k struct {
		Resources []string `yaml:"resources"`
	}
	b, err := os.ReadFile("kubernetes/kustomization.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(b, &k); err != nil {
		t.Fatal(err)
	}
	var docs []doc
	for _, r := range append(k.Resources, "ingress.yaml") {
		b, err := os.ReadFile(filepath.Join("kubernetes", r))
		if err != nil {
			t.Fatalf("kustomization resource %s: %v", r, err)
		}
		for _, d := range decodeDocs(t, r, b) {
			// kustomize sets the namespace on namespaced objects.
			if m := get(d, "metadata").(doc); m["namespace"] == nil && d["kind"] != "Namespace" && !clusterScoped(d) {
				m["namespace"] = "nex"
			}
			docs = append(docs, d)
		}
	}
	return docs
}

func clusterScoped(d doc) bool {
	switch d["kind"] {
	case "Namespace", "ClusterRole", "ClusterRoleBinding":
		return true
	}
	return false
}

// renderChart renders deploy/helm/nex with the given value overrides.
func renderChart(t *testing.T, overrides map[string]any) []doc {
	t.Helper()
	var values, chart map[string]any
	for f, v := range map[string]*map[string]any{"helm/nex/values.yaml": &values, "helm/nex/Chart.yaml": &chart} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := yaml.Unmarshal(b, v); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	merge(values, overrides)
	data := map[string]any{
		"Values":  values,
		"Release": map[string]any{"Name": "obs", "Namespace": "monitoring", "Service": "Helm"},
		"Chart":   map[string]any{"Name": chart["name"], "Version": chart["version"], "AppVersion": chart["appVersion"]},
	}

	var root *template.Template
	funcs := template.FuncMap{
		"include": func(name string, data any) (string, error) {
			var b bytes.Buffer
			err := root.ExecuteTemplate(&b, name, data)
			return b.String(), err
		},
		"toYaml": func(v any) string {
			b, err := yaml.Marshal(v)
			if err != nil {
				return ""
			}
			return strings.TrimSuffix(string(b), "\n")
		},
		"nindent": func(n int, s string) string {
			pad := strings.Repeat(" ", n)
			return "\n" + pad + strings.ReplaceAll(s, "\n", "\n"+pad)
		},
		"quote": func(v any) string { return fmt.Sprintf("%q", fmt.Sprint(v)) },
		"default": func(def, v any) any {
			if v == nil || reflect.ValueOf(v).IsZero() {
				return def
			}
			return v
		},
		"trunc": func(n int, s string) string {
			if len(s) > n {
				return s[:n]
			}
			return s
		},
		"trimSuffix": func(suf, s string) string { return strings.TrimSuffix(s, suf) },
		"b64enc":     func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) },
		"join": func(sep string, v any) string {
			var parts []string
			if l, ok := v.([]any); ok {
				for _, x := range l {
					parts = append(parts, fmt.Sprint(x))
				}
			}
			return strings.Join(parts, sep)
		},
	}
	root = template.New("chart").Funcs(funcs).Option("missingkey=error")
	files, _ := filepath.Glob("helm/nex/templates/*")
	sort.Strings(files)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := root.New(filepath.Base(f)).Parse(string(b)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	var docs []doc
	for _, f := range files {
		name := filepath.Base(f)
		if strings.HasPrefix(name, "_") {
			continue
		}
		var b bytes.Buffer
		if err := root.ExecuteTemplate(&b, name, data); err != nil {
			t.Fatalf("render %s: %v", name, err)
		}
		if name == "NOTES.txt" {
			if !strings.Contains(b.String(), "port-forward") {
				t.Errorf("NOTES.txt rendered oddly:\n%s", b.String())
			}
			continue
		}
		for _, d := range decodeDocs(t, name, b.Bytes()) {
			if m := get(d, "metadata").(doc); m["namespace"] == nil && !clusterScoped(d) {
				m["namespace"] = "monitoring"
			}
			docs = append(docs, d)
		}
	}
	return docs
}

func merge(dst, src map[string]any) {
	for k, v := range src {
		if sm, ok := v.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				merge(dm, sm)
				continue
			}
		}
		dst[k] = v
	}
}

// get walks a path of map keys; missing keys yield nil.
func get(v any, path ...string) any {
	for _, p := range path {
		m, ok := v.(doc)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

func str(v any, path ...string) string { s, _ := get(v, path...).(string); return s }

func list(v any, path ...string) []any { l, _ := get(v, path...).([]any); return l }

func byKind(docs []doc, kind string) []doc {
	var out []doc
	for _, d := range docs {
		if d["kind"] == kind {
			out = append(out, d)
		}
	}
	return out
}

func TestPlainManifests(t *testing.T) { checkManifests(t, "deploy/kubernetes", plainManifests(t)) }

func TestHelmChartDefaults(t *testing.T) {
	docs := renderChart(t, nil)
	checkManifests(t, "helm (defaults)", docs)
	if len(byKind(docs, "Secret")) != 0 || len(byKind(docs, "Ingress")) != 0 {
		t.Error("no Secret or Ingress expected with default values")
	}
}

func TestHelmChartAllOptions(t *testing.T) {
	docs := renderChart(t, map[string]any{
		"server": map[string]any{
			"adminPassword": "s3cret", "aiApiKey": "sk-ant-x",
			"env":     map[string]any{"NEX_SERVER_RETENTION_LOGS": "14d"},
			"ingress": map[string]any{"enabled": true, "className": "nginx", "tls": []any{map[string]any{"secretName": "t", "hosts": []any{"nex.example.com"}}}},
		},
		"agent": map[string]any{
			"token": "nexi_abc", "hostRootfs": true, "mountDockerContainers": true,
			"kubernetes": map[string]any{"excludeNamespaces": []any{"kube-system", "nex"}},
		},
	})
	checkManifests(t, "helm (all options)", docs)
	if n := len(byKind(docs, "Secret")); n != 2 {
		t.Errorf("want 2 Secrets (server, agent token), got %d", n)
	}
	if len(byKind(docs, "Ingress")) != 1 {
		t.Error("ingress not rendered")
	}
	ds := byKind(docs, "DaemonSet")[0]
	env := envOf(ds)
	if env["NEX_AGENT_COLLECTORS_KUBERNETES_EXCLUDE_NAMESPACES"] != "kube-system,nex" {
		t.Errorf("exclude namespaces env: %q", env["NEX_AGENT_COLLECTORS_KUBERNETES_EXCLUDE_NAMESPACES"])
	}
	if !strings.Contains(fmt.Sprint(get(ds, "spec", "template", "spec", "volumes")), "/var/lib/docker/containers") {
		t.Error("docker containers volume missing")
	}
}

func envOf(workload doc) map[string]string {
	out := map[string]string{}
	for _, c := range list(workload, "spec", "template", "spec", "containers") {
		for _, e := range list(c, "env") {
			if v, ok := get(e, "value").(string); ok {
				out[str(e, "name")] = v
			} else {
				out[str(e, "name")] = "<from>"
			}
		}
	}
	return out
}

// checkManifests applies the structural and security checks shared by the
// plain manifests and the chart.
func checkManifests(t *testing.T, src string, docs []doc) {
	t.Helper()
	kinds := map[string]int{}
	for _, d := range docs {
		kind := str(d, "kind")
		kinds[kind]++
		if str(d, "apiVersion") == "" || kind == "" || str(d, "metadata", "name") == "" {
			t.Errorf("%s: document without apiVersion/kind/metadata.name: %v", src, d)
		}
	}
	for _, k := range []string{"Service", "StatefulSet", "DaemonSet", "ServiceAccount", "ClusterRole", "ClusterRoleBinding", "Role", "RoleBinding"} {
		if kinds[k] == 0 {
			t.Errorf("%s: no %s", src, k)
		}
	}

	// RBAC: cluster-wide access is read-only; writes only on leases.
	for _, cr := range byKind(docs, "ClusterRole") {
		for _, r := range list(cr, "rules") {
			for _, v := range list(r, "verbs") {
				if !slices.Contains([]string{"get", "list", "watch"}, v.(string)) {
					t.Errorf("%s: ClusterRole grants %q on %v", src, v, get(r, "resources"))
				}
			}
		}
	}
	var leaseNames []string
	for _, role := range byKind(docs, "Role") {
		for _, r := range list(role, "rules") {
			if fmt.Sprint(get(r, "resources")) != "[leases]" {
				t.Errorf("%s: Role grants access to %v", src, get(r, "resources"))
			}
			for _, n := range list(r, "resourceNames") {
				leaseNames = append(leaseNames, n.(string))
			}
		}
	}
	saNames := map[string]bool{}
	for _, sa := range byKind(docs, "ServiceAccount") {
		saNames[str(sa, "metadata", "name")] = true
	}
	for _, kind := range []string{"ClusterRoleBinding", "RoleBinding"} {
		for _, b := range byKind(docs, kind) {
			for _, s := range list(b, "subjects") {
				if !saNames[str(s, "name")] || str(s, "namespace") == "" {
					t.Errorf("%s: %s subject %v does not match a ServiceAccount", src, kind, s)
				}
			}
		}
	}

	var podLabels []map[string]any
	for _, kind := range []string{"StatefulSet", "DaemonSet"} {
		for _, w := range byKind(docs, kind) {
			name := kind + "/" + str(w, "metadata", "name")
			sel, _ := get(w, "spec", "selector", "matchLabels").(doc)
			labels, _ := get(w, "spec", "template", "metadata", "labels").(doc)
			if len(sel) == 0 {
				t.Errorf("%s: %s has no selector", src, name)
			}
			for k, v := range sel {
				if labels[k] != v {
					t.Errorf("%s: %s selector %s=%v not in pod labels", src, name, k, v)
				}
			}
			podLabels = append(podLabels, labels)
			spec := get(w, "spec", "template", "spec")
			mounts := map[string]bool{}
			for _, c := range list(spec, "containers") {
				if str(c, "image") == "" {
					t.Errorf("%s: %s container without image", src, name)
				}
				if get(c, "securityContext", "allowPrivilegeEscalation") != false ||
					get(c, "securityContext", "readOnlyRootFilesystem") != true ||
					fmt.Sprint(get(c, "securityContext", "capabilities", "drop")) != "[ALL]" {
					t.Errorf("%s: %s container securityContext not locked down: %v", src, name, get(c, "securityContext"))
				}
				if get(c, "securityContext", "privileged") == true {
					t.Errorf("%s: %s runs privileged", src, name)
				}
				if get(c, "resources", "limits", "memory") == nil {
					t.Errorf("%s: %s has no memory limit", src, name)
				}
				for _, m := range list(c, "volumeMounts") {
					mounts[str(m, "name")] = get(m, "readOnly") == true
				}
			}
			for _, v := range list(spec, "volumes") {
				vn := str(v, "name")
				if get(v, "hostPath") != nil && vn != "state" && !mounts[vn] {
					t.Errorf("%s: %s mounts host path volume %q read-write", src, name, vn)
				}
			}
			if kind == "StatefulSet" {
				if get(spec, "securityContext", "runAsNonRoot") != true {
					t.Errorf("%s: server must run as non-root", src)
				}
				if get(w, "spec", "replicas") != 1 {
					t.Errorf("%s: server must have exactly 1 replica", src)
				}
			}
			checkEnv(t, src+" "+name, w)
			if kind == "DaemonSet" {
				env := envOf(w)
				for _, want := range []string{"NODE_NAME", "NODE_IP", "POD_NAME", "POD_NAMESPACE", "NEX_AGENT_SERVER_TOKEN"} {
					if env[want] != "<from>" {
						t.Errorf("%s: agent env %s should come from the downward API/Secret", src, want)
					}
				}
				if ln := env["NEX_AGENT_COLLECTORS_KUBERNETES_LEASE_NAME"]; !slices.Contains(leaseNames, ln) {
					t.Errorf("%s: agent lease %q not covered by the Role's resourceNames %v", src, ln, leaseNames)
				}
				if str(spec, "serviceAccountName") == "" || !saNames[str(spec, "serviceAccountName")] {
					t.Errorf("%s: agent service account missing", src)
				}
			}
		}
	}
	for _, svc := range byKind(docs, "Service") {
		sel, _ := get(svc, "spec", "selector").(doc)
		matched := false
		for _, labels := range podLabels {
			ok := len(sel) > 0
			for k, v := range sel {
				if labels[k] != v {
					ok = false
				}
			}
			matched = matched || ok
		}
		if !matched {
			t.Errorf("%s: Service %s selects no workload", src, str(svc, "metadata", "name"))
		}
	}
}

// checkEnv makes sure every NEX_* variable names a real config field and
// that the literal values load and validate.
func checkEnv(t *testing.T, src string, w doc) {
	t.Helper()
	valid := envNames()
	env := envOf(w)
	for name, v := range env {
		if !strings.HasPrefix(name, "NEX_") || name == "NEX_HOSTNAME" {
			continue
		}
		if !valid[name] {
			t.Errorf("%s: %s is not a nex config setting", src, name)
			continue
		}
		if v == "<from>" {
			v = "nexi_placeholder"
		}
		t.Setenv(name, v)
	}
	cfgFile := filepath.Join(t.TempDir(), "nex.yaml")
	if err := os.WriteFile(cfgFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := config.Load(cfgFile)
	if err != nil {
		t.Fatalf("%s: env does not load: %v", src, err)
	}
	if strings.Contains(src, "DaemonSet") {
		err = l.Config.ValidateAgent()
	} else {
		l.Config.Server.AI.APIKey = "" // placeholder from a secretKeyRef
		l.Config.Server.AI.Enabled = false
		err = l.Config.ValidateServer()
	}
	if err != nil {
		t.Errorf("%s: config invalid: %v", src, err)
	}
	for name := range env {
		if strings.HasPrefix(name, "NEX_") {
			_ = os.Unsetenv(name)
		}
	}
}

// envNames lists the NEX_* variables config accepts (as internal/config's
// env walker derives them from yaml tags).
func envNames() map[string]bool {
	out := map[string]bool{}
	var walk func(t reflect.Type, prefix string)
	walk = func(t reflect.Type, prefix string) {
		for i := range t.NumField() {
			f := t.Field(i)
			tag := strings.Split(f.Tag.Get("yaml"), ",")[0]
			if tag == "" || tag == "-" {
				continue
			}
			name := prefix + "_" + strings.ToUpper(tag)
			if f.Type.Kind() == reflect.Struct && f.Type.Name() != "Duration" && f.Type.Name() != "ByteSize" {
				walk(f.Type, name)
				continue
			}
			out[name] = true
		}
	}
	walk(reflect.TypeFor[config.Config](), "NEX")
	return out
}
