package logging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRotatingFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "logs", "agent.log")
	r, err := NewRotatingFile(p, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"0123456789\n", "abcdefghij\n", "KLMNOPQRST\n"} {
		if _, err := r.Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	_ = r.Close()
	cur, _ := os.ReadFile(p)
	prev, _ := os.ReadFile(p + ".1")
	if string(cur) != "KLMNOPQRST\n" || !strings.HasPrefix(string(prev), "abcdefghij") {
		t.Fatalf("cur=%q prev=%q", cur, prev)
	}
}
