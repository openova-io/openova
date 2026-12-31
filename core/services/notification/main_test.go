package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The ledger reads the Valkey password from the file the chart mounts; no file
// named is a Valkey without a password, and a named file that cannot be read
// stops the connect instead of connecting without the password.
func TestValkeyPassword(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "password")
	if err := os.WriteFile(file, []byte("made-up-for-the-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got, err := valkeyPassword(file); err != nil || got != "made-up-for-the-test" {
		t.Fatalf("mounted file: got %q, %v; want the password without its line end", got, err)
	}
	if got, err := valkeyPassword(""); err != nil || got != "" {
		t.Fatalf("no file named: got %q, %v; want no password", got, err)
	}
	if got, err := valkeyPassword(filepath.Join(dir, "missing")); err == nil {
		t.Fatalf("missing file: got %q without an error", got)
	}
}
