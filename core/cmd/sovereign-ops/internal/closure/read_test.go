package closure

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestReadRelease: ReadRelease reads the bill at the channel tag on --from,
// verified with the release key, and writes nothing on either registry; a
// flag that writes, a missing tag, another key and the empty registry of
// --verify-only are refused.
func TestReadRelease(t *testing.T) {
	x := newFixture(t)
	ca := filepath.Join(t.TempDir(), "both.pem")
	a, _ := os.ReadFile(x.origin.ca)
	b, _ := os.ReadFile(x.dest.ca)
	if err := os.WriteFile(ca, append(a, b...), 0o600); err != nil {
		t.Fatal(err)
	}
	args := func(more ...string) []string {
		return append([]string{"--to", x.dest.host(), "--release-path", relPath, "--from-ca", ca, "--to-ca", ca}, more...)
	}
	t.Setenv("RELEASE_PUBLIC_KEY_B64", x.keyB64)
	rel, err := ReadRelease(context.Background(), args("--channel", "stable", "--from", x.origin.host()), io.Discard)
	if err != nil || rel == nil || rel.Version != version || rel.Channel != "stable" || rel.Kit.Digest != x.kit {
		t.Fatalf("%+v, %v", rel, err)
	}
	if _, w := x.origin.log(); len(w) != 0 {
		t.Fatalf("the read wrote on the origin: %q", w)
	}
	if n := x.dest.tries(""); n != 0 || len(x.dest.state()) != 0 {
		t.Fatalf("the read reached the Sovereign's registry: %d requests, %q", n, x.dest.state())
	}

	_, other := newKey(t)
	for _, c := range []struct {
		name, key, want string
		args            []string
	}{
		{"--set-channel", x.keyB64, "neither --set-channel", args("--channel", "stable", "--from", x.origin.host(), "--set-channel", "stable")},
		{"--list-charts", x.keyB64, "neither --set-channel", args("--channel", "stable", "--from", x.origin.host(), "--list-charts", filepath.Join(t.TempDir(), "c"))},
		{"--pack-repo", x.keyB64, "neither --set-channel", args("--channel", "stable", "--from", x.origin.host(), "--pack-repo", "https://git.example/release-pack.git", "--git-credentials", t.TempDir())},
		{"no flags", x.keyB64, "usage: closure-copy", nil},
		{"no key", "", "RELEASE_PUBLIC_KEY_B64 is empty", args("--channel", "stable", "--from", x.origin.host())},
		{"another key", other, "signature", args("--channel", "stable", "--from", x.origin.host())},
		{"a version not published", x.keyB64, "does not exist", args("--version", "9.9.9", "--from", x.origin.host())},
		{"the channel names another release", x.keyB64, "holds a release of the channel stable", args("--channel", "edge", "--from", x.origin.host())},
		{"verify-only reads --to", x.keyB64, x.dest.host() + "/" + bomRepo + ":stable does not exist", args("--channel", "stable", "--verify-only")},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.name == "the channel names another release" {
				x.origin.locked(func() { x.origin.tags[bomRepo]["edge"] = x.bomD })
				defer x.origin.locked(func() { delete(x.origin.tags[bomRepo], "edge") })
			}
			t.Setenv("RELEASE_PUBLIC_KEY_B64", c.key)
			rel, err := ReadRelease(context.Background(), c.args, io.Discard)
			if err == nil || rel != nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%+v, %v, want an error naming %q", rel, err, c.want)
			}
			if absent := strings.Contains(c.want, "does not exist"); errors.Is(err, ErrNoRelease) != absent {
				t.Fatalf("%v: marked as no release %v, want %v", err, !absent, absent)
			}
		})
	}
	if _, w := x.origin.log(); len(w) != 0 {
		t.Fatalf("a refused read wrote on the origin: %q", w)
	}
}
