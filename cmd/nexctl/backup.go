package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/xyz0kRATOS/nex/internal/cli"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/backup"
)

// backupCmd downloads a backup from a running server
// (POST /api/v1/admin/backup) and verifies it while writing.
func backupCmd(args []string, cfgPath string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("nexctl backup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	server := fs.String("server", os.Getenv("NEX_SERVER_URL"), "nex-server base URL (default $NEX_SERVER_URL, else from server.http.listen in nex.yaml)")
	token := fs.String("token", "", "backup token (default $NEX_BACKUP_TOKEN)")
	tokenFile := fs.String("token-file", "", "read the backup token from this file")
	out := fs.String("out", "", `output file, or "-" for stdout (required)`)
	metaOnly := fs.Bool("meta-only", false, "back up meta.db only (users, tokens, rules, dashboards, ...), no telemetry")
	since := fs.String("since", "", "only telemetry partitions overlapping this time or later (RFC 3339, YYYY-MM-DD or e.g. 7d ago)")
	until := fs.String("until", "", "only telemetry partitions before this time")
	if _, err := cli.ParseArgs(fs, args); err != nil {
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "nexctl backup: %v\n", err)
		return 1
	}
	if *out == "" {
		return fail(errors.New("--out is required (a file path, or - for stdout)"))
	}
	tok := *token
	if tok == "" && *tokenFile != "" {
		b, err := os.ReadFile(*tokenFile)
		if err != nil {
			return fail(err)
		}
		tok = strings.TrimSpace(string(b))
	}
	if tok == "" {
		tok = os.Getenv("NEX_BACKUP_TOKEN")
	}
	if tok == "" {
		return fail(errors.New("a backup token is required (--token, --token-file or $NEX_BACKUP_TOKEN); create one with: nexctl token create --kind backup --name NAME"))
	}
	base := *server
	if base == "" {
		l, err := config.Load(cfgPath)
		if err != nil {
			return fail(err)
		}
		h := l.Config.Server.HTTP
		base = cli.LocalURL(h.Listen, h.TLS.Enabled(), "")
	}
	body, _ := json.Marshal(map[string]any{"meta_only": *metaOnly, "since": *since, "until": *until})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/api/v1/admin/backup", bytes.NewReader(body)) //nolint:gosec // the operator chooses the server
	if err != nil {
		return fail(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	start := time.Now()
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // the operator chooses the server
	if err != nil {
		return fail(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		if json.Unmarshal(b, &e) != nil || e.Error == "" {
			e.Error = strings.TrimSpace(string(b))
		}
		return fail(fmt.Errorf("server returned %s: %s", resp.Status, e.Error))
	}

	dst := stdout
	var f *os.File
	tmp := *out + ".tmp"
	if *out != "-" {
		if f, err = os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600); err != nil { //nolint:gosec // operator-chosen output path
			return fail(err)
		}
		dst = f
	}
	m, n, err := copyVerified(ctx, dst, resp.Body)
	if f != nil {
		if err == nil {
			err = f.Sync()
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Rename(tmp, *out)
		}
		if err != nil {
			_ = os.Remove(tmp)
		}
	}
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(stderr, "backup verified and written to %s: %d files, %s of data, %s compressed, in %s\n",
		*out, len(m.Files), config.ByteSize(m.Bytes()), config.ByteSize(n), time.Since(start).Round(time.Millisecond))
	return 0
}

// errVerifyStopped ends a download whose verification already failed.
var errVerifyStopped = errors.New("verification stopped")

// copyVerified copies an archive from r to w while checking every file's
// checksum against the manifest.
func copyVerified(ctx context.Context, w io.Writer, r io.Reader) (*backup.Manifest, int64, error) {
	pr, pw := io.Pipe()
	type result struct {
		m   *backup.Manifest
		err error
	}
	done := make(chan result, 1)
	go func() {
		m, err := backup.Verify(ctx, pr)
		if err != nil {
			pr.CloseWithError(errVerifyStopped)
		} else {
			_, _ = io.Copy(io.Discard, pr) // let the copy finish
		}
		done <- result{m, err}
	}()
	n, cerr := io.Copy(io.MultiWriter(w, pw), r)
	_ = pw.CloseWithError(cerr) // nil: EOF for the verifier
	res := <-done
	switch {
	case cerr != nil && !errors.Is(cerr, errVerifyStopped):
		return nil, n, fmt.Errorf("download interrupted after %s: %w", config.ByteSize(n), cerr)
	case res.err != nil:
		return nil, n, fmt.Errorf("downloaded archive failed verification: %w", res.err)
	}
	return res.m, n, nil
}
