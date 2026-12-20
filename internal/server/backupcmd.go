package server

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/xyz0kRATOS/nex/internal/cli"
	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/backup"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
)

// commands are nex-server's extra subcommands (docs/backup.md).
var commands = map[string]cli.Command{
	"backup": {
		Summary: "write a backup of the data directory (works while the server runs)",
		Usage:   "backup --out FILE|- [--meta-only] [--since T] [--until T]",
		Run:     backupCommand,
	},
	"restore": {
		Summary: "restore a backup into the data directory (server stopped)",
		Usage:   "restore --from FILE|- [--force]",
		Run:     restoreCommand,
	},
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func backupCommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("nex-server backup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nex.yaml")
	out := fs.String("out", "", `output file, or "-" for stdout (required)`)
	metaOnly := fs.Bool("meta-only", false, "back up meta.db only (users, tokens, rules, dashboards, ...), no telemetry")
	since := fs.String("since", "", "only telemetry partitions overlapping this time or later (RFC 3339, YYYY-MM-DD or e.g. 7d ago)")
	until := fs.String("until", "", "only telemetry partitions before this time")
	if _, err := cli.ParseArgs(fs, args); err != nil {
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "nex-server backup: %v\n", err)
		return 1
	}
	if *out == "" {
		return fail(errors.New("--out is required (a file path, or - for stdout)"))
	}
	l, err := cli.LoadConfig(*cfgPath, (*config.Config).ValidateServer)
	if err != nil {
		return fail(err)
	}
	now := time.Now()
	opt := backup.Options{MetaOnly: *metaOnly}
	if opt.Since, err = backup.ParseTime(*since, now); err != nil {
		return fail(fmt.Errorf("--since: %w", err))
	}
	if opt.Until, err = backup.ParseTime(*until, now); err != nil {
		return fail(fmt.Errorf("--until: %w", err))
	}
	dir := l.Config.Server.DataDir
	if _, err := os.Stat(filepath.Join(dir, "meta.db")); err != nil {
		return fail(fmt.Errorf("no nex data in %s: %w", dir, err))
	}
	ctx, stop := signalContext()
	defer stop()
	// Opening the store alongside a running server is safe (SQLite WAL);
	// each file is copied as one consistent snapshot.
	st, err := sqlite.Open(ctx, dir)
	if err != nil {
		return fail(err)
	}
	defer st.Close()

	start := time.Now()
	var m *backup.Manifest
	var size int64
	if *out == "-" {
		cw := &countWriter{w: stdout}
		m, err = backup.Write(ctx, st, cw, opt)
		size = cw.n
	} else {
		m, size, err = backup.WriteFile(ctx, st, *out, opt)
	}
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(stderr, "backup written to %s: %d files, %s of data, %s compressed, in %s\n",
		*out, len(m.Files), config.ByteSize(m.Bytes()), config.ByteSize(size), time.Since(start).Round(time.Millisecond))
	return 0
}

func restoreCommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("nex-server restore", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nex.yaml")
	from := fs.String("from", "", `backup archive, or "-" for stdin (required)`)
	force := fs.Bool("force", false, "restore into a data directory that holds data, moving it aside into pre-restore-<time>/")
	if _, err := cli.ParseArgs(fs, args); err != nil {
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "nex-server restore: %v\n", err)
		return 1
	}
	if *from == "" {
		return fail(errors.New("--from is required (a backup archive, or - for stdin)"))
	}
	l, err := cli.LoadConfig(*cfgPath, (*config.Config).ValidateServer)
	if err != nil {
		return fail(err)
	}
	cfg := l.Config.Server
	dir := cfg.DataDir
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fail(err)
	}
	lock, err := sqlite.LockDir(dir)
	if err != nil {
		return fail(fmt.Errorf("refusing to restore: %w; stop it first", err))
	}
	defer func() { _ = lock.Unlock() }()

	var ignore []string
	// Entries that live in the data directory but aren't data: the
	// scheduled backup directory and the archive being restored.
	for _, p := range []string{cfg.BackupDir(), *from} {
		if abs, err := filepath.Abs(p); err == nil {
			if d, _ := filepath.Abs(dir); filepath.Dir(abs) == d {
				ignore = append(ignore, filepath.Base(abs))
			}
		}
	}
	var r io.Reader = os.Stdin
	if *from != "-" {
		f, err := os.Open(*from)
		if err != nil {
			return fail(err)
		}
		defer f.Close()
		r = f
	}
	ctx, stop := signalContext()
	defer stop()
	start := time.Now()
	res, err := backup.Restore(ctx, r, dir, backup.RestoreOptions{
		SchemaVersions: sqlite.SchemaVersions(), Force: *force, Ignore: ignore,
	})
	if err != nil {
		return fail(err)
	}
	m := res.Manifest
	fmt.Fprintf(stdout, "restored %d files (%s) from a backup made %s by nex %s into %s in %s\n",
		len(m.Files), config.ByteSize(m.Bytes()), m.CreatedAt.Format(time.RFC3339), m.NexVersion, dir,
		time.Since(start).Round(time.Millisecond))
	if res.MovedAside != "" {
		fmt.Fprintf(stdout, "previous data moved to %s (delete it once the restored server looks right)\n", res.MovedAside)
	}
	fmt.Fprintln(stdout, "start nex-server to use it; files from an older version are migrated at startup")
	return 0
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
