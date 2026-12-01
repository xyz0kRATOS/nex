package spool

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPutOldestRemoveFIFO(t *testing.T) {
	s, err := Open(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range []string{"one", "two", "three"} {
		if err := s.Put(uint8(i+1), i+10, []byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range []string{"one", "two", "three"} {
		e, payload, err := s.Oldest()
		if err != nil {
			t.Fatal(err)
		}
		if string(payload) != want || e.Kind != uint8(i+1) || e.Items != i+10 {
			t.Fatalf("got %+v %q, want %q", e, payload, want)
		}
		s.Remove(e.Seq)
	}
	if _, _, err := s.Oldest(); !errors.Is(err, ErrEmpty) {
		t.Fatalf("want ErrEmpty, got %v", err)
	}
}

func TestSurvivesReopen(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir, 1<<20)
	_ = s.Put(1, 5, []byte("persisted"))
	_ = s.Put(2, 6, []byte("second"))
	// Simulate a crash mid-write.
	_ = os.WriteFile(filepath.Join(dir, "00000000000000000099-1-1.spl.tmp"), []byte("junk"), 0o600)

	s2, err := Open(dir, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if s2.Len() != 2 {
		t.Fatalf("len after reopen = %d", s2.Len())
	}
	_, p, _ := s2.Oldest()
	if string(p) != "persisted" {
		t.Fatalf("oldest = %q", p)
	}
	if err := s2.Put(1, 1, []byte("third")); err != nil {
		t.Fatal(err)
	}
	if st := s2.Stats(); st.Batches != 3 {
		t.Fatalf("stats = %+v", st)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatal("temp file not cleaned up")
		}
	}
}

func TestCapDropsOldest(t *testing.T) {
	s, _ := Open(t.TempDir(), 1<<20) // 1 MiB cap
	// Incompressible-ish payloads of ~300 KiB each.
	payload := func(seed byte) []byte {
		b := make([]byte, 300<<10)
		x := uint32(seed) + 1
		for i := range b {
			x ^= x << 13
			x ^= x >> 17
			x ^= x << 5
			b[i] = byte(x)
		}
		return b
	}
	for i := range 6 {
		if err := s.Put(1, 100, payload(byte(i))); err != nil {
			t.Fatal(err)
		}
	}
	st := s.Stats()
	if st.Bytes > 1<<20 {
		t.Fatalf("over cap: %+v", st)
	}
	if st.DroppedBatches == 0 || st.DroppedItems != st.DroppedBatches*100 {
		t.Fatalf("drops not counted: %+v", st)
	}
	// The newest batch must survive.
	var last []byte
	for {
		e, p, err := s.Oldest()
		if err != nil {
			break
		}
		last = p
		s.Remove(e.Seq)
	}
	if !bytes.Equal(last, payload(5)) {
		t.Fatal("newest batch was dropped")
	}
}

func TestCorruptBatchSkipped(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir, 1<<20)
	_ = s.Put(1, 3, []byte("bad"))
	_ = s.Put(1, 4, []byte("good"))
	// Corrupt the first file.
	des, _ := os.ReadDir(dir)
	_ = os.WriteFile(filepath.Join(dir, des[0].Name()), []byte("not zstd"), 0o600)

	_, p, err := s.Oldest()
	if err != nil || string(p) != "good" {
		t.Fatalf("got %q, %v", p, err)
	}
	if st := s.Stats(); st.DroppedItems != 3 {
		t.Fatalf("corrupt batch not counted: %+v", st)
	}
}
