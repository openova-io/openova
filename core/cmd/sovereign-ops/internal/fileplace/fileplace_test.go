package fileplace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// source writes content to a file in a new directory and returns its path
// and SHA-256.
func source(t *testing.T, content string) (string, string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "plugin.wasm")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	s := sha256.Sum256([]byte(content))
	return p, hex.EncodeToString(s[:])
}

// names lists the entries of dir.
func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var n []string
	for _, e := range entries {
		n = append(n, e.Name())
	}
	return n
}

// TestParse: the flags that file-place refuses, each with the usage line.
func TestParse(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	for _, args := range [][]string{
		nil,
		{"--to", "/x"},
		{"--from", "/a", "--to", "/x"},
		{"--from", "/a", "--sha256", "abc", "--to", "/x"},
		{"--from", "/a", "--sha256", "abcd", "--to", "/x"},
		{"--from", "/a", "--sha256", strings.Repeat("zz", 32), "--to", "/x"},
		{"--from", "/a", "--sha256", sum},
		{"--from", "/a", "--self", "--to", "/x"},
		{"--self", "--sha256", sum, "--to", "/x"},
		{"--from", "/a", "--sha256", sum, "--to", "/x", "--every", "-1s"},
		{"--from", "/a", "--sha256", sum, "--to", "/x", "extra"},
		{"--no-such", "--to", "/x"},
	} {
		if _, err := Main(context.Background(), args, io.Discard); err == nil || err.Error() != usage {
			t.Errorf("%q: error %v; want the usage line", args, err)
		}
	}
	c, err := parse([]string{"--from", "/a", "--sha256", strings.ToUpper(sum), "--to", "/x"}, io.Discard)
	if err != nil || c.sum != sum {
		t.Fatalf("an upper-case --sha256: %+v, %v; want it read as %s", c, err, sum)
	}
}

// TestPlace: the file is placed read-only with the pinned SHA-256, a second
// pass leaves it as it is, and a placed file of another mode is placed again.
func TestPlace(t *testing.T) {
	from, sum := source(t, "filter bytes")
	to := filepath.Join(t.TempDir(), "filter.wasm")
	ev, err := Place(from, to, sum, ModeData)
	if err != nil || len(ev) != 1 || ev[0] != "placed "+to+" sha256:"+sum+" 12 bytes" {
		t.Fatalf("first pass: %q, %v", ev, err)
	}
	got, err := os.ReadFile(filepath.Clean(to))
	if err != nil || string(got) != "filter bytes" {
		t.Fatalf("placed file: %q, %v", got, err)
	}
	fi, err := os.Stat(to)
	if err != nil || fi.Mode().Perm() != 0o444 {
		t.Fatalf("placed file mode: %v, %v; want 0444", fi, err)
	}
	if n := names(t, filepath.Dir(to)); len(n) != 1 {
		t.Fatalf("directory after the pass: %q; want the placed file alone", n)
	}
	ev, err = Place(from, to, sum, ModeData)
	if err != nil || len(ev) != 1 || ev[0] != "unchanged "+to+" sha256:"+sum {
		t.Fatalf("second pass: %q, %v", ev, err)
	}
	fi2, err := os.Stat(to)
	if err != nil || !os.SameFile(fi, fi2) {
		t.Fatalf("second pass rewrote the file: %v", err)
	}
	if err := os.Chmod(to, 0o600); err != nil {
		t.Fatal(err)
	}
	if ev, err = Place(from, to, sum, ModeData); err != nil || !strings.HasPrefix(ev[0], "placed ") {
		t.Fatalf("a placed file of mode 0600: %q, %v; want it placed again", ev, err)
	}
	if fi, err = os.Stat(to); err != nil || fi.Mode().Perm() != 0o444 {
		t.Fatalf("mode after placing again: %v, %v; want 0444", fi, err)
	}
}

// TestPlaceRefusesAnotherSum: a source of another SHA-256 writes nothing:
// no destination appears, and a destination that is there keeps its bytes.
func TestPlaceRefusesAnotherSum(t *testing.T) {
	from, tampered := source(t, "tampered bytes")
	_, pinned := source(t, "filter bytes")
	dir := t.TempDir()
	to := filepath.Join(dir, "filter.wasm")
	ev, err := Place(from, to, pinned, ModeData)
	// The source is refused before anything is copied, naming its own sum.
	if err == nil || ev != nil || !strings.Contains(err.Error(), from+" has sha256:"+tampered+", not the pinned sha256:"+pinned) {
		t.Fatalf("a source of another sha256: %q, %v; want refused", ev, err)
	}
	if n := names(t, dir); len(n) != 0 {
		t.Fatalf("directory after a refused pass: %q; want empty", n)
	}
	if err := os.WriteFile(to, []byte("old bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Place(from, to, pinned, ModeData); err == nil {
		t.Fatal("a source of another sha256 over an old file: no error")
	}
	if got, err := os.ReadFile(filepath.Clean(to)); err != nil || string(got) != "old bytes" {
		t.Fatalf("old file after a refused pass: %q, %v; want it kept", got, err)
	}
	if n := names(t, dir); len(n) != 1 {
		t.Fatalf("directory after a refused pass: %q; want the old file alone", n)
	}
}

// TestPlaceRemovesLeftovers: a hidden file of a pass cut short goes; other
// files of the directory stay.
func TestPlaceRemovesLeftovers(t *testing.T) {
	from, sum := source(t, "filter bytes")
	dir := t.TempDir()
	for _, n := range []string{".filter.wasm.123", "other.wasm"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Place(from, filepath.Join(dir, "filter.wasm"), sum, ModeData); err != nil {
		t.Fatal(err)
	}
	if n := names(t, dir); strings.Join(n, " ") != "filter.wasm other.wasm" {
		t.Fatalf("directory: %q; want filter.wasm other.wasm", n)
	}
}

// TestMainSelf: --self places the running program, executable.
func TestMainSelf(t *testing.T) {
	to := filepath.Join(t.TempDir(), "sovereign-ops")
	ev, err := Main(context.Background(), []string{"--self", "--to", to}, io.Discard)
	if err != nil || len(ev) != 1 || !strings.HasPrefix(ev[0], "placed "+to+" sha256:") {
		t.Fatalf("--self: %q, %v", ev, err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want, _, err := Sum(exe)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := Sum(to)
	if err != nil || got != want {
		t.Fatalf("placed program sha256:%s, %v; want sha256:%s", got, err, want)
	}
	if fi, err := os.Stat(to); err != nil || fi.Mode().Perm() != 0o555 {
		t.Fatalf("placed program mode: %v, %v; want 0555", fi, err)
	}
}

// TestMainEvery: --every puts back a file removed on the node and ends
// without an error when stopped; a pass that fails ends the run at once.
func TestMainEvery(t *testing.T) {
	from, sum := source(t, "filter bytes")
	to := filepath.Join(t.TempDir(), "filter.wasm")
	ctx, cancel := context.WithCancel(context.Background())
	var log bytes.Buffer
	done := make(chan error, 1)
	go func() {
		_, err := Main(ctx, []string{"--from", from, "--sha256", sum, "--to", to, "--every", "5ms"}, &log)
		done <- err
	}()
	wait := func(what string) {
		t.Helper()
		for i := 0; i < 400; i++ {
			if _, err := os.Stat(to); err == nil {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("%s: no file at %s", what, to)
	}
	wait("first pass")
	if err := os.Remove(to); err != nil {
		t.Fatal(err)
	}
	wait("after removal")
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("stopped run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the run did not end when stopped")
	}
	_, other := source(t, "other bytes")
	if _, err := Main(context.Background(), []string{"--from", from, "--sha256", other, "--to", to, "--every", "1h"}, io.Discard); err == nil {
		t.Fatal("--every with a source of another sha256: no error")
	}
}
