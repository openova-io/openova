package closure

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// loginFile is a Docker configuration with login for host.
func loginFile(t *testing.T, host, login string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	s := fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, host, base64.StdEncoding.EncodeToString([]byte(login)))
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// Two registries have one name, and each its own login: the release goes from
// the one the name leads to, to the one at --to-dial.
func TestTheSameNameAtAnotherAddress(t *testing.T) {
	for _, bearer := range []bool{false, true} {
		t.Run(fmt.Sprintf("bearer %v", bearer), func(t *testing.T) {
			x := newFixture(t)
			t.Setenv("RELEASE_PUBLIC_KEY_B64", x.keyB64)
			x.origin.login = base64.StdEncoding.EncodeToString([]byte("reader:one"))
			x.dest.login = base64.StdEncoding.EncodeToString([]byte("writer:two"))
			x.origin.bearer, x.dest.bearer = bearer, bearer
			ca := x.origin.ca
			name := x.origin.host()
			to := []string{"--to", name, "--to-ca", ca, "--release-path", relPath, "--to-dial", x.dest.host(),
				"--to-auth-file", loginFile(t, name, "writer:two")}
			read := slices.Concat([]string{"--verify-only", "--version", version}, to)
			ctx := context.Background()
			if _, err := ReadRelease(ctx, read, io.Discard); !errors.Is(err, ErrNoRelease) {
				t.Fatalf("the registry at --to-dial before the copy: %v", err)
			}
			before := x.origin.state()
			args := slices.Concat([]string{"--version", version, "--from", name, "--from-ca", ca, "--auth-file", loginFile(t, name, "reader:one")}, to)
			if _, err := Main(ctx, args, io.Discard); err != nil {
				t.Fatal(err)
			}
			if got := x.dest.state(); !reflect.DeepEqual(got, x.want) {
				t.Fatalf("the registry at --to-dial holds %q", got)
			}
			if got := x.origin.state(); !reflect.DeepEqual(got, before) {
				t.Fatalf("the registry of the name was written: %q", got)
			}
			if rel, err := ReadRelease(ctx, read, io.Discard); err != nil || rel.Version != version {
				t.Fatalf("after the copy: %v", err)
			}
			// Without the address the name leads back to the first registry.
			if _, err := ReadRelease(ctx, slices.Concat([]string{"--verify-only", "--version", version, "--to", name, "--to-ca", ca,
				"--release-path", relPath, "--to-auth-file", loginFile(t, name, "writer:two")}), io.Discard); err == nil {
				t.Fatal("the login of one registry was taken by the other")
			}
		})
	}
}

// Only the registry's own host is dialled at --to-dial: a token service or the
// target of a redirect keeps the address it is named with.
func TestAnotherHostIsDialledAtItsOwnAddress(t *testing.T) {
	listen := func() string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		return l.Addr().String()
	}
	own, other := listen(), listen()
	r, err := newRegistry("registry.example", "https", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.reachedAt(own); err != nil {
		t.Fatal(err)
	}
	for asked, want := range map[string]string{"registry.example:443": own, other: other} {
		c, err := r.dials.connect(context.Background(), "tcp", asked)
		if err != nil {
			t.Fatalf("%s: %v", asked, err)
		}
		if got := c.RemoteAddr().String(); got != want {
			t.Errorf("%s was dialled at %s, want %s", asked, got, want)
		}
		_ = c.Close()
	}
}

func TestTheAddressAndLoginOfTheTargetAreChecked(t *testing.T) {
	x := newFixture(t)
	t.Setenv("RELEASE_PUBLIC_KEY_B64", x.keyB64)
	base := []string{"--verify-only", "--version", version, "--to", x.origin.host(), "--to-ca", x.origin.ca, "--release-path", relPath}
	for name, tc := range map[string]struct {
		more []string
		want string
	}{
		"no port":     {[]string{"--to-dial", "203.0.113.7"}, "is not <host>:<port>"},
		"no host":     {[]string{"--to-dial", ":443"}, "is not <host>:<port>"},
		"other login": {[]string{"--to-auth-file", loginFile(t, "other.example", "a:b")}, "holds no login of"},
		"two logins":  {[]string{"--to-auth-file", "x", "--to-login-dir", "y"}, "usage"},
	} {
		if _, err := ReadRelease(context.Background(), slices.Concat(base, tc.more), io.Discard); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
