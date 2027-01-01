// Package tofutest finds the real OpenTofu for a test. Only test files import it.
package tofutest

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Find returns the OpenTofu that TOFU names, else the tofu-bin in TOFU_CLI_PATH,
// else the one on the PATH. Without one the test is skipped, or fails where
// OPENTOFU_RUNTIME_TOOLS is "required".
func Find(t *testing.T) string {
	t.Helper()
	tofu := os.Getenv("TOFU")
	if dir := os.Getenv("TOFU_CLI_PATH"); tofu == "" && dir != "" {
		tofu = filepath.Join(dir, "tofu-bin")
	}
	if tofu == "" {
		tofu, _ = exec.LookPath("tofu")
	}
	if tofu == "" {
		if os.Getenv("OPENTOFU_RUNTIME_TOOLS") == "required" {
			t.Fatal("OpenTofu is required and was not found")
		}
		t.Skip("needs OpenTofu (TOFU, TOFU_CLI_PATH or tofu on PATH)")
	}
	tofu, err := filepath.Abs(tofu)
	if err != nil {
		t.Fatal(err)
	}
	return tofu
}

// OnPath puts the program tofu in front of the PATH until t ends. before is a
// line of shell that runs ahead of each call.
func OnPath(t *testing.T, tofu, before string) {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\n" + before + "\nexec '" + tofu + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "tofu"), []byte(script), 0o700); err != nil { //nolint:gosec // a program of the test
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CATALYST_TF_PLUGIN_CACHE_DIR", t.TempDir())
}
