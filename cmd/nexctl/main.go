// Command nexctl manages a nex-server installation: API tokens and users,
// and reads the audit log.
// It works directly on the server's data directory, so run it where the
// data lives (except backup, which downloads from a running server), e.g.:
//
//	docker compose exec nex-server nexctl token create --kind ingest --name web-1
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/audit"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/store/sqlite"
	"github.com/xyz0kRATOS/nex/internal/version"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

const usage = `nexctl - manage a nex-server installation

Usage:
  nexctl [--config FILE] [--data-dir DIR] <command>

Commands:
  token create --kind ingest|read|backup --name NAME [--rate RATES]
                                                create a token (the secret is shown once);
                                                --rate applies to ingest tokens only; backup
                                                tokens can only download backups
  token create --kind browser --name NAME [--service SVC] [--origin URL]...
                                                create a browser monitoring (RUM) token: its data
                                                is recorded as SVC (default NAME), and only pages
                                                on the given origins may use it (default any)
  token update ID|PREFIX --rate RATES           change an ingest token's rate limits
  token list                                    list tokens
  token revoke ID|PREFIX                        revoke a token
  user create --email EMAIL [--role admin|viewer] [--password PW]
                                                create a user (password generated if omitted)
  user passwd --email EMAIL [--password PW]     set a password (generated if omitted)
  audit list [--actor TEXT] [--action ACTION] [--since 7d|TIME] [--limit N]
                                                show audit log entries, newest first
  backup --out FILE|- [--server URL] [--token TOKEN|--token-file F]
         [--meta-only] [--since T] [--until T]  download and verify a backup from a running
                                                server (POST /api/v1/admin/backup); see docs/backup.md
  version                                       print build info

RATES are per-second ingest limits for one token, e.g.
  --rate logs=2000,spans=5000,points=10000,bytes=5MiB
Each value is a number, "unlimited", or "default" (server.limits). Keys left
out are unchanged on update. Running servers apply changes within 30s.

Changes made with nexctl are recorded in the audit log with actor "nexctl".

The data directory defaults to server.data_dir from nex.yaml (or $NEX_SERVER_DATA_DIR).
`

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("nexctl", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	cfgPath := fs.String("config", "", "path to nex.yaml")
	dataDir := fs.String("data-dir", "", "server data directory (overrides config)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fs.Usage()
		return 2
	}
	if rest[0] == "version" {
		fmt.Fprintf(stdout, "nexctl %s\n", version.Get())
		return 0
	}
	if rest[0] == "backup" {
		return backupCmd(rest[1:], *cfgPath, stdout, stderr)
	}
	if len(rest) < 2 {
		fs.Usage()
		return 2
	}

	dir := *dataDir
	if dir == "" {
		l, err := config.Load(*cfgPath)
		if err != nil {
			fmt.Fprintf(stderr, "nexctl: %v\n", err)
			return 1
		}
		dir = l.Config.Server.DataDir
	}
	if _, err := os.Stat(dir); err != nil {
		fmt.Fprintf(stderr, "nexctl: data directory %s: %v\n", dir, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := sqlite.Open(ctx, dir)
	if err != nil {
		fmt.Fprintf(stderr, "nexctl: %v\n", err)
		return 1
	}
	defer st.Close()
	a := auth.New(st.Meta)

	sub := flag.NewFlagSet(rest[0]+" "+rest[1], flag.ContinueOnError)
	sub.SetOutput(stderr)
	kind := sub.String("kind", "", "token kind: ingest, read, browser or backup")
	service := sub.String("service", "", "browser token: service name for its data (default: the token name)")
	var origins originList
	sub.Var(&origins, "origin", "browser token: allowed page origin, e.g. https://shop.example.com (repeatable)")
	name := sub.String("name", "", "token name")
	email := sub.String("email", "", "user email")
	role := sub.String("role", auth.RoleViewer, "user role: admin or viewer")
	password := sub.String("password", "", "password (generated if empty)")
	rate := sub.String("rate", "", "ingest rate limits, e.g. logs=1000,bytes=5MiB")
	actor := sub.String("actor", "", "audit: entries whose actor contains this text")
	action := sub.String("action", "", "audit: action, or a prefix such as user or token")
	since := sub.String("since", "", "audit: entries newer than a duration ago (7d) or an RFC 3339 time")
	limit := sub.Int("limit", 50, "audit: maximum entries")
	// Flags may come before or after the positional argument.
	var pos []string
	for args := rest[2:]; ; {
		if err := sub.Parse(args); err != nil {
			return 2
		}
		if args = sub.Args(); len(args) == 0 {
			break
		}
		pos, args = append(pos, args[0]), args[1:]
	}

	fail := func(err error) int {
		fmt.Fprintf(stderr, "nexctl: %v\n", err)
		return 1
	}
	auditLog := audit.New(st.Meta)
	record := func(action, targetType, targetID string, details map[string]any) {
		e := audit.Entry{
			ActorKind: audit.ActorCLI, Actor: cliActor(), Action: action,
			TargetType: targetType, TargetID: targetID, Details: details,
		}
		if err := auditLog.Record(ctx, e); err != nil {
			fmt.Fprintf(stderr, "nexctl: warning: audit log: %v\n", err)
		}
	}
	switch rest[0] + " " + rest[1] {
	case "token create":
		isBrowser := *kind == auth.KindBrowser
		if !isBrowser && (*service != "" || len(origins) > 0) {
			return fail(errors.New("--service and --origin only apply to --kind browser"))
		}
		var rates auth.TokenRates
		if *rate != "" {
			if *kind != auth.KindIngest {
				return fail(errors.New("--rate applies to ingest tokens only (browser tokens are limited by server.rum)"))
			}
			if rates, err = parseRates(*rate, rates); err != nil {
				return fail(err)
			}
		}
		var secret string
		var t auth.Token
		if isBrowser {
			svc := *service
			if svc == "" {
				svc = *name
			}
			secret, t, err = a.CreateBrowserToken(ctx, *name, svc, origins)
		} else {
			secret, t, err = a.CreateToken(ctx, *name, *kind)
		}
		if err != nil {
			return fail(err)
		}
		if *rate != "" {
			if err := a.SetTokenRates(ctx, fmt.Sprint(t.ID), rates); err != nil {
				return fail(err)
			}
		}
		details := map[string]any{"name": t.Name, "kind": t.Kind, "prefix": t.Prefix}
		if *rate != "" {
			details["rates"] = rates
		}
		if isBrowser {
			details["service"], details["origins"] = t.Service, t.Origins
		}
		record(audit.ActionTokenCreate, "token", fmt.Sprint(t.ID), details)
		if t.Kind == auth.KindBrowser {
			fmt.Fprintf(stderr, "created browser token %q (id %d). It is public by design (it goes in your page source)\n"+
				"and can only send browser monitoring data. Add it to your site with:\n"+
				"  <script src=\"https://NEX_HOST/rum/nex-rum.js\" data-key=\"%s\" async></script>\n", t.Name, t.ID, secret)
		} else {
			fmt.Fprintf(stderr, "created %s token %q (id %d). Store the secret now; it is not shown again:\n", t.Kind, t.Name, t.ID)
		}
		fmt.Fprintln(stdout, secret)
	case "token update":
		if len(pos) != 1 || *rate == "" {
			return fail(errors.New("usage: nexctl token update ID|PREFIX --rate RATES"))
		}
		if *service != "" || len(origins) > 0 || *kind != "" {
			return fail(errors.New("token update only changes --rate; a browser token's service and origins are fixed (create a new token)"))
		}
		toks, err := a.ListTokens(ctx)
		if err != nil {
			return fail(err)
		}
		var cur *auth.Token
		for i := range toks {
			if fmt.Sprint(toks[i].ID) == pos[0] || toks[i].Prefix == pos[0] {
				cur = &toks[i]
				break
			}
		}
		if cur == nil || cur.Revoked {
			return fail(auth.ErrNotFound)
		}
		if cur.Kind != auth.KindIngest {
			return fail(errors.New("--rate applies to ingest tokens only (browser tokens are limited by server.rum)"))
		}
		rates, err := parseRates(*rate, cur.Rates)
		if err != nil {
			return fail(err)
		}
		if err := a.SetTokenRates(ctx, fmt.Sprint(cur.ID), rates); err != nil {
			return fail(err)
		}
		record(audit.ActionTokenRates, "token", fmt.Sprint(cur.ID), map[string]any{"name": cur.Name, "prefix": cur.Prefix, "from": cur.Rates, "to": rates})
		fmt.Fprintf(stdout, "token %d rates: %s (running servers apply this within 30s)\n", cur.ID, formatRates(rates))
	case "token list":
		toks, err := a.ListTokens(ctx)
		if err != nil {
			return fail(err)
		}
		tw := tabwriter.NewWriter(stdout, 2, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tNAME\tKIND\tPREFIX\tCREATED\tLAST USED\tSTATUS\tRATES\tBROWSER")
		for _, t := range toks {
			used, status := "never", "active"
			if !t.LastUsedAt.IsZero() {
				used = t.LastUsedAt.Format(time.DateTime)
			}
			if t.Revoked {
				status = "revoked"
			}
			rates, browser := "-", "-"
			switch t.Kind {
			case auth.KindIngest:
				rates = formatRates(t.Rates)
			case auth.KindBrowser:
				origins := "any"
				if len(t.Origins) > 0 {
					origins = strings.Join(t.Origins, ",")
				}
				browser = "service=" + t.Service + " origins=" + origins
			}
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s…\t%s\t%s\t%s\t%s\t%s\n", t.ID, t.Name, t.Kind, t.Prefix, t.CreatedAt.Format(time.DateTime), used, status, rates, browser)
		}
		_ = tw.Flush()
	case "token revoke":
		if len(pos) != 1 {
			return fail(errors.New("usage: nexctl token revoke ID|PREFIX"))
		}
		tok, _ := a.GetToken(ctx, pos[0])
		if err := a.RevokeToken(ctx, pos[0]); err != nil {
			return fail(err)
		}
		record(audit.ActionTokenRevoke, "token", pos[0], map[string]any{"name": tok.Name, "kind": tok.Kind, "prefix": tok.Prefix})
		fmt.Fprintln(stdout, "revoked (running servers stop accepting it within 30s)")
	case "user create", "user passwd":
		pw, generated := *password, false
		if pw == "" {
			if pw, err = auth.GeneratePassword(); err != nil {
				return fail(err)
			}
			generated = true
		}
		if rest[1] == "create" {
			u, err := a.CreateUser(ctx, *email, pw, *role)
			if err != nil {
				return fail(err)
			}
			record(audit.ActionUserCreate, "user", fmt.Sprint(u.ID), map[string]any{"email": u.Email, "role": u.Role, "generated": generated})
			fmt.Fprintf(stderr, "created %s user %s\n", *role, *email)
		} else if err := a.SetPassword(ctx, *email, pw); err != nil {
			return fail(err)
		} else {
			record(audit.ActionUserPasswordReset, "user", "", map[string]any{"email": strings.ToLower(strings.TrimSpace(*email)), "generated": generated})
			fmt.Fprintf(stderr, "password updated for %s\n", *email)
		}
		if generated {
			fmt.Fprintln(stdout, pw)
		}
	case "audit list":
		f := audit.Filter{Actor: *actor, Action: *action, Limit: *limit}
		if *since != "" {
			if d, err := config.ParseDuration(*since); err == nil {
				f.Since = time.Now().Add(-d.Std())
			} else if f.Since, err = time.Parse(time.RFC3339, *since); err != nil {
				return fail(fmt.Errorf("--since: want a duration (7d) or an RFC 3339 time, got %q", *since))
			}
		}
		page, err := auditLog.List(ctx, f)
		if err != nil {
			return fail(err)
		}
		tw := tabwriter.NewWriter(stdout, 2, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "TIME\tACTOR\tIP\tACTION\tTARGET\tOUTCOME\tDETAILS")
		for _, e := range page.Entries {
			who := e.Actor
			if who == "" {
				who = e.ActorKind
			}
			target := strings.Trim(e.TargetType+" "+e.TargetID, " ")
			details := ""
			if len(e.Details) > 0 {
				b, _ := json.Marshal(e.Details)
				details = string(b)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", e.TS.Local().Format(time.DateTime), who, dash(e.IP), e.Action, dash(target), e.Outcome, details)
		}
		_ = tw.Flush()
		if page.NextCursor != 0 {
			fmt.Fprintf(stderr, "(more entries: raise --limit or narrow with --since/--actor/--action)\n")
		}
	default:
		fs.Usage()
		return 2
	}
	return 0
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// cliActor names nexctl's operator in the audit log.
func cliActor() string {
	for _, k := range []string{"USER", "USERNAME"} {
		if u := os.Getenv(k); u != "" {
			return "nexctl (" + u + ")"
		}
	}
	return "nexctl"
}

// parseRates applies "logs=1000,spans=unlimited,bytes=5MiB" on top of cur.
// Values: a number (bytes accepts sizes), "unlimited" or "default".
func parseRates(spec string, cur auth.TokenRates) (auth.TokenRates, error) {
	for item := range strings.SplitSeq(spec, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		k, v, ok := strings.Cut(item, "=")
		if !ok {
			return cur, fmt.Errorf("--rate: want key=value, got %q", item)
		}
		var n int64
		switch v = strings.ToLower(strings.TrimSpace(v)); v {
		case "unlimited", "-1":
			n = -1
		case "default", "0":
			n = 0
		default:
			if k == "bytes" {
				b, err := config.ParseByteSize(v)
				if err != nil || b <= 0 {
					return cur, fmt.Errorf("--rate bytes: invalid size %q", v)
				}
				n = int64(b)
			} else {
				x, err := strconv.ParseInt(v, 10, 64)
				if err != nil || x <= 0 {
					return cur, fmt.Errorf("--rate %s: want a positive number, unlimited or default (got %q)", k, v)
				}
				n = x
			}
		}
		switch strings.TrimSpace(k) {
		case "logs":
			cur.Logs = n
		case "spans":
			cur.Spans = n
		case "points":
			cur.Points = n
		case "bytes":
			cur.Bytes = n
		default:
			return cur, fmt.Errorf("--rate: unknown key %q (want logs, spans, points or bytes)", k)
		}
	}
	return cur, nil
}

func formatRates(r auth.TokenRates) string {
	f := func(n int64, bytes bool) string {
		switch {
		case n < 0:
			return "unlimited"
		case n == 0:
			return "default"
		case bytes:
			return config.ByteSize(n).String() + "/s"
		default:
			return strconv.FormatInt(n, 10) + "/s"
		}
	}
	return fmt.Sprintf("logs=%s,spans=%s,points=%s,bytes=%s", f(r.Logs, false), f(r.Spans, false), f(r.Points, false), f(r.Bytes, true))
}

// originList collects repeated --origin flags (comma-separated values too).
type originList []string

func (o *originList) String() string { return strings.Join(*o, ",") }

func (o *originList) Set(v string) error {
	for p := range strings.SplitSeq(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			*o = append(*o, p)
		}
	}
	return nil
}
