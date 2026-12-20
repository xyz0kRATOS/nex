package main

import (
	"strings"
	"testing"

	"github.com/xyz0kRATOS/nex/internal/server/auth"
)

func TestTokenRates(t *testing.T) {
	dir := t.TempDir()
	code, secret, errs := ctl(t, "--data-dir", dir, "token", "create", "--kind", "ingest", "--name", "edge", "--rate", "logs=1000,bytes=5MiB")
	if code != 0 || !strings.HasPrefix(secret, "nexi_") {
		t.Fatalf("create with rate: %d %q", code, errs)
	}
	_, list, _ := ctl(t, "--data-dir", dir, "token", "list")
	if !strings.Contains(list, "logs=1000/s,spans=default,points=default,bytes=5MiB/s") {
		t.Fatalf("list:\n%s", list)
	}
	// Flags after the positional argument; keys left out are unchanged.
	code, out, errs := ctl(t, "--data-dir", dir, "token", "update", secret[:9], "--rate", "spans=unlimited,logs=default")
	if code != 0 || !strings.Contains(out, "logs=default,spans=unlimited,points=default,bytes=5MiB/s") {
		t.Fatalf("update: %d %q %q", code, out, errs)
	}
	if code, _, _ := ctl(t, "--data-dir", dir, "token", "update", "--rate", "points=10", "1"); code != 0 {
		t.Fatal("update by id with the flag first")
	}
	for _, bad := range [][]string{
		{"token", "update", "999", "--rate", "logs=1"},                           // unknown token
		{"token", "update", "1"},                                                 // no --rate
		{"token", "update", "1", "--rate", "cpu=1"},                              // unknown key
		{"token", "update", "1", "--rate", "logs=lots"},                          // bad number
		{"token", "update", "1", "--rate", "bytes=-5"},                           // bad size
		{"token", "update", "1", "--rate", "logs"},                               // no value
		{"token", "create", "--kind", "read", "--name", "r", "--rate", "logs=1"}, // read token
	} {
		if code, _, _ := ctl(t, append([]string{"--data-dir", dir}, bad...)...); code == 0 {
			t.Errorf("%v accepted", bad)
		}
	}
	_, _, _ = ctl(t, "--data-dir", dir, "token", "create", "--kind", "read", "--name", "reader")
	if code, _, _ := ctl(t, "--data-dir", dir, "token", "update", "2", "--rate", "logs=5"); code == 0 {
		t.Error("rates on a read token accepted")
	}
}

func TestParseRates(t *testing.T) {
	r, err := parseRates(" logs=5 , points=-1,bytes=1KB,", auth.TokenRates{Spans: 7})
	if err != nil || r != (auth.TokenRates{Logs: 5, Spans: 7, Points: -1, Bytes: 1000}) {
		t.Fatalf("%+v %v", r, err)
	}
	if formatRates(auth.TokenRates{Bytes: 1500}) != "logs=default,spans=default,points=default,bytes=1500B/s" {
		t.Error(formatRates(auth.TokenRates{Bytes: 1500}))
	}
}
