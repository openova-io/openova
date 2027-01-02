package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/openova-io/openova/core/services/auth/internal/secretfile"
	"github.com/openova-io/openova/core/services/shared/boot/boottest"
)

// The service comes up before its stores, and waits for them not Ready.
func TestMainWaitsForItsStores(t *testing.T) {
	const at = "AUTH_TEST_SECRETS"
	dir := os.Getenv(at)
	if dir == "" {
		dir = t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, refreshSigningFile), []byte("a refresh secret of a test, not a real one"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	boottest.MainWaits(t, func() { secretfile.Dir = dir; main() },
		at+"="+dir,
		"DATABASE_URL=postgres://u:p@"+boottest.Away+"/auth?sslmode=disable",
		"VALKEY_ADDR="+boottest.Away)
}
