package release

import (
	"os"
	"path/filepath"
	"testing"
)

// TestTheConsoleAPITokenIsTheOneTheChartNames: the file the Job names wins, a
// Job of an older chart goes on with the ordinary token, and a file that cannot
// be used never falls back to it.
func TestTheConsoleAPITokenIsTheOneTheChartNames(t *testing.T) {
	dir := t.TempDir()
	made, empty := filepath.Join(dir, "token"), filepath.Join(dir, "empty")
	if err := os.WriteFile(made, []byte("made-for-the-route\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		path, want string
		fails      bool
	}{
		"no file named":  {"", "ordinary", false},
		"the named file": {made, "made-for-the-route", false},
		"an empty file":  {empty, "", true},
		"a missing file": {filepath.Join(dir, "none"), "", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(apiTokenFileEnv, c.path)
			got, err := apiToken("ordinary")
			if got != c.want || (err != nil) != c.fails {
				t.Fatalf("apiToken = %q, %v", got, err)
			}
		})
	}
}
