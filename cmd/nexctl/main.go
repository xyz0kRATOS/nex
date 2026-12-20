// Command nexctl manages a nex-server installation: API tokens and users.
// It works directly on the server's data directory, so run it where the
// data lives, e.g.:
//
//	docker compose exec nex-server nexctl token create --kind ingest --name web-1
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/xyz0kRATOS/nex/internal/config"
	"github.com/xyz0kRATOS/nex/internal/server/auth"
	"github.com/xyz0kRATOS/nex/internal/server/store"
	"github.com/xyz0kRATOS/nex/internal/version"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

const usage = `nexctl - manage a nex-server installation

Usage:
  nexctl [--config FILE] [--data-dir DIR] <command>

Commands:
  token create --kind ingest|read --name NAME   create a token (the secret is shown once)
  token create --kind browser --name NAME [--service SVC] [--origin URL]...
                                                create a browser monitoring (RUM) token: its data
                                                is recorded as SVC (default NAME), and only pages
                                                on the given origins may use it (default any)
  token list                                    list tokens
  token revoke ID|PREFIX                        revoke a token
  user create --email EMAIL [--role admin|viewer] [--password PW]
                                                create a user (password generated if omitted)
  user passwd --email EMAIL [--password PW]     set a password (generated if omitted)
  version                                       print build info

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
	st, err := store.Open(ctx, dir)
	if err != nil {
		fmt.Fprintf(stderr, "nexctl: %v\n", err)
		return 1
	}
	defer st.Close()
	a := auth.New(st.Meta)

	sub := flag.NewFlagSet(rest[0]+" "+rest[1], flag.ContinueOnError)
	sub.SetOutput(stderr)
	kind := sub.String("kind", "", "token kind: ingest, read or browser")
	service := sub.String("service", "", "browser token: service name for its data (default: the token name)")
	var origins originList
	sub.Var(&origins, "origin", "browser token: allowed page origin, e.g. https://shop.example.com (repeatable)")
	name := sub.String("name", "", "token name")
	email := sub.String("email", "", "user email")
	role := sub.String("role", auth.RoleViewer, "user role: admin or viewer")
	password := sub.String("password", "", "password (generated if empty)")
	if err := sub.Parse(rest[2:]); err != nil {
		return 2
	}

	fail := func(err error) int {
		fmt.Fprintf(stderr, "nexctl: %v\n", err)
		return 1
	}
	switch rest[0] + " " + rest[1] {
	case "token create":
		var secret string
		var t auth.Token
		if *kind == auth.KindBrowser {
			svc := *service
			if svc == "" {
				svc = *name
			}
			secret, t, err = a.CreateBrowserToken(ctx, *name, svc, origins)
		} else {
			if *service != "" || len(origins) > 0 {
				return fail(errors.New("--service and --origin only apply to --kind browser"))
			}
			secret, t, err = a.CreateToken(ctx, *name, *kind)
		}
		if err != nil {
			return fail(err)
		}
		if t.Kind == auth.KindBrowser {
			fmt.Fprintf(stderr, "created browser token %q (id %d). It is public by design (it goes in your page source)\n"+
				"and can only send browser monitoring data. Add it to your site with:\n"+
				"  <script src=\"https://NEX_HOST/rum/nex-rum.js\" data-key=\"%s\" async></script>\n", t.Name, t.ID, secret)
		} else {
			fmt.Fprintf(stderr, "created %s token %q (id %d). Store the secret now; it is not shown again:\n", t.Kind, t.Name, t.ID)
		}
		fmt.Fprintln(stdout, secret)
	case "token list":
		toks, err := a.ListTokens(ctx)
		if err != nil {
			return fail(err)
		}
		tw := tabwriter.NewWriter(stdout, 2, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tNAME\tKIND\tPREFIX\tCREATED\tLAST USED\tSTATUS")
		for _, t := range toks {
			used, status := "never", "active"
			if !t.LastUsedAt.IsZero() {
				used = t.LastUsedAt.Format(time.DateTime)
			}
			if t.Revoked {
				status = "revoked"
			}
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s…\t%s\t%s\t%s\n", t.ID, t.Name, t.Kind, t.Prefix, t.CreatedAt.Format(time.DateTime), used, status)
		}
		_ = tw.Flush()
	case "token revoke":
		if sub.NArg() != 1 {
			return fail(errors.New("usage: nexctl token revoke ID|PREFIX"))
		}
		if err := a.RevokeToken(ctx, sub.Arg(0)); err != nil {
			return fail(err)
		}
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
			if _, err := a.CreateUser(ctx, *email, pw, *role); err != nil {
				return fail(err)
			}
			fmt.Fprintf(stderr, "created %s user %s\n", *role, *email)
		} else if err := a.SetPassword(ctx, *email, pw); err != nil {
			return fail(err)
		} else {
			fmt.Fprintf(stderr, "password updated for %s\n", *email)
		}
		if generated {
			fmt.Fprintln(stdout, pw)
		}
	default:
		fs.Usage()
		return 2
	}
	return 0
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
