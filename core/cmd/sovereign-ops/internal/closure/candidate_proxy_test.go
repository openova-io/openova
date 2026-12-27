package closure

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// proxyPath is where a parent's registry keeps its proxy of the origin.
const proxyPath = "proxy-origin/"

// parentOf stages the release v as a candidate where a Sovereign finds it whose
// parent hands on the kit through a proxy of its own registry: the origin has
// neither the promoted three nor anything staged, the parent's registry has the
// staged three below its proxy path and nothing else. It returns the parent's
// registry and the kit's address on it, over scheme.
func (x *fixture) parentOf(t *testing.T, scheme, v string) (*fake, string) {
	t.Helper()
	x.stage(t, v, x.key)
	x.dropReleased()
	p := newFake(t)
	x.origin.locked(func() {
		for _, r := range []string{"/catalyst-bom", "/catalyst-kit", "/provider-packs/local"} {
			r = candPath + r
			p.manifests[proxyPath+r], p.tags[proxyPath+r], p.blobs[proxyPath+r] = x.origin.manifests[r], x.origin.tags[r], x.origin.blobs[r]
			delete(x.origin.manifests, r)
			delete(x.origin.tags, r)
			delete(x.origin.blobs, r)
		}
	})
	base := p.srv.URL
	if scheme == "http" {
		plain := httptest.NewServer(http.HandlerFunc(p.serve))
		t.Cleanup(plain.Close)
		base = plain.URL
	}
	return p, base + "/" + proxyPath + candPath + "/catalyst-kit"
}

// proxyArgs are candidateArgs that trust the parent's certificate through --from-ca too.
func (x *fixture) proxyArgs(t *testing.T, p *fake, kit string) []string {
	t.Helper()
	args := x.candidateArgs(t, version, candID, kit)
	b, err := os.ReadFile(p.ca)
	if err != nil {
		t.Fatal(err)
	}
	all, err := os.ReadFile(args[11])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(args[11], append(all, b...), 0o600); err != nil {
		t.Fatal(err)
	}
	return args
}

// The kit's address is on the parent's registry, another host than the origin,
// over https and over http: the staged three are read there and all the rest on
// the origin, and the Sovereign's registry ends as after any other copy.
func TestCopiesACandidateThroughTheParentsProxy(t *testing.T) {
	for _, scheme := range []string{"https", "http"} {
		t.Run(scheme, func(t *testing.T) {
			x := newFixture(t)
			p, kit := x.parentOf(t, scheme, version)
			originBefore, parentBefore := x.origin.state(), p.state()
			args := x.proxyArgs(t, p, kit)

			if rel, err := ReadRelease(context.Background(), args, io.Discard); err != nil || rel.Version != version {
				t.Fatalf("the read of the release: %v, %v", rel, err)
			}
			if got := x.dest.state(); len(got) != 0 {
				t.Fatalf("the read wrote %q", got)
			}
			ev, err := Main(context.Background(), args, io.Discard)
			if err != nil {
				t.Fatalf("%q, %v", ev, err)
			}
			host := strings.Split(kit, "/")[2]
			for i, want := range []string{host + "/" + proxyPath + candPath + "/catalyst-bom@", "from " + x.origin.host() + " (catalyst-bom, catalyst-kit and the provider packs from " + host + "/"} {
				if !strings.Contains(ev[i], want) {
					t.Errorf("evidence %q does not name %q", ev[i], want)
				}
			}
			got := x.dest.state()
			for _, s := range got {
				if strings.Contains(s, candPath) || strings.Contains(s, candID) || strings.Contains(s, proxyPath) {
					t.Errorf("the Sovereign's registry holds a name of the candidate or the proxy: %s", s)
				}
			}
			for _, s := range []string{"tag " + bomRepo + ":" + version + " ", "tag " + kitRepo + ":" + version + " " + x.kit,
				"tag " + packRep + ":" + version + " " + x.pack, "tag " + chartRep + ":1.4.2 " + x.chart, "tag " + imgRepo + ":1.16.0 " + x.img} {
				if !has(got, s) {
					t.Errorf("the Sovereign's registry does not hold %q", s)
				}
			}
			reads, _ := p.log()
			for _, r := range reads {
				if !strings.HasPrefix(r, "GET "+proxyPath+candPath+"/") {
					t.Errorf("read on the parent's registry: %s", r)
				}
			}
			if o, q := x.origin.state(), p.state(); !reflect.DeepEqual(o, originBefore) || !reflect.DeepEqual(q, parentBefore) {
				t.Error("the copy changed the origin or the parent's registry")
			}
			verify := []string{"--version", version, "--verify-only", "--to", x.dest.host(), "--release-path", relPath, "--to-ca", args[11]}
			if ev, err := Main(context.Background(), verify, io.Discard); err != nil {
				t.Fatalf("the copied release does not verify on the Sovereign's registry: %q, %v", ev, err)
			}
		})
	}
}

// What the parent's registry answers is judged as what the origin answers is:
// another key, another version and other bytes are refused, over both schemes,
// and the bill of materials, which says a release is whole, is not written.
func TestRefusesACandidateOfTheParentsProxy(t *testing.T) {
	other, _ := newKey(t)
	bom, kitAt := proxyPath+candPath+"/catalyst-bom", proxyPath+candPath+"/catalyst-kit"
	for name, c := range map[string]struct {
		staged  string
		mutate  func(x *fixture, p *fake)
		want    string
		partial bool // refused at the artifact, after others were copied
	}{
		"nothing staged": {staged: version, mutate: func(_ *fixture, p *fake) { p.locked(func() { delete(p.tags, bom) }) }, want: bom + ":" + candID + " does not exist"},
		"a bill of another key": {staged: version, mutate: func(_ *fixture, p *fake) {
			d := p.tags[bom][candID]
			p.sign(bom, d, d, other)
		}, want: "no signature at sha256-"},
		"a kit of another key": {staged: version, mutate: func(x *fixture, p *fake) { p.sign(kitAt, x.kit, x.kit, other) }, want: "no signature at sha256-"},
		"another version":      {staged: "1.2.4", mutate: func(*fixture, *fake) {}, want: "holds the release 1.2.4, not " + version},
		"a pack of other bytes": {staged: version, mutate: func(x *fixture, p *fake) {
			p.locked(func() {
				for d := range p.blobs[proxyPath+candPath+"/provider-packs/local"] {
					p.tamper[d] = []byte("other bytes")
				}
			})
		}, want: packRep + "@", partial: true},
	} {
		for _, scheme := range []string{"https", "http"} {
			t.Run(name+" over "+scheme, func(t *testing.T) {
				x := newFixture(t)
				p, kit := x.parentOf(t, scheme, c.staged)
				c.mutate(x, p)
				ev, err := Main(context.Background(), x.proxyArgs(t, p, kit), io.Discard)
				if err == nil || !strings.Contains(err.Error(), c.want) || errors.Is(err, ops.ErrTransient) {
					t.Fatalf("evidence %q, error %v; want %q", ev, err, c.want)
				}
				got := x.dest.state()
				if !c.partial && len(got) != 0 {
					t.Fatalf("a refused copy wrote %q", got)
				}
				if has(got, "tag "+bomRepo+":"+version+" ") {
					t.Fatal("a refused copy wrote the bill of materials")
				}
			})
		}
	}
}

// The login of --from goes to --from only. The kit's registry gets the login
// held for its own host, and none over http.
func TestTheParentsRegistryGetsItsOwnLogin(t *testing.T) {
	const originLogin, parentLogin = "origin:secret", "parent:secret"
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	c := config{version: version, from: "registry.example.org", fromScheme: "https", candidate: candID}
	logins := map[string]string{"registry.example.org": b64(originLogin), "parent.example.org": b64(parentLogin)}
	from, err := newRegistry(c.from, c.fromScheme, "", logins[c.from])
	if err != nil {
		t.Fatal(err)
	}
	for kit, want := range map[string]string{
		"https://registry.example.org":   b64(originLogin),
		"https://parent.example.org":     b64(parentLogin),
		"https://parent.example.org:444": "",
		"https://third.example.org":      "",
		"http://parent.example.org":      "",
		"http://registry.example.org":    "",
	} {
		c.candidateKit = kit + "/" + proxyPath + candPath + "/catalyst-kit"
		cand, err := c.staged(from, logins, io.Discard)
		if err != nil {
			t.Fatalf("%s: %v", kit, err)
		}
		if got := cand.reg.scheme + "://" + cand.reg.host; got != kit || cand.reg.login != want {
			t.Errorf("%s is read at %s with the right login: %t", kit, got, cand.reg.login == want)
		}
		if (cand.reg == from) != (kit == "https://registry.example.org") {
			t.Errorf("%s: reuse of the registry of --from: %t", kit, cand.reg == from)
		}
	}
}

// A copy with a login for the origin and one for the parent's registry, each of
// which refuses every other login.
func TestCopiesACandidateWithTwoLogins(t *testing.T) {
	x := newFixture(t)
	p, kit := x.parentOf(t, "https", version)
	x.origin.login = base64.StdEncoding.EncodeToString([]byte("origin:one"))
	p.login = base64.StdEncoding.EncodeToString([]byte("parent:two"))
	auths := map[string]map[string]string{}
	for host, login := range map[string]string{x.origin.host(): x.origin.login, p.host(): p.login} {
		auths[host] = map[string]string{"auth": login}
	}
	b, err := json.Marshal(map[string]any{"auths": auths})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if ev, err := Main(context.Background(), append(x.proxyArgs(t, p, kit), "--auth-file", file), io.Discard); err != nil {
		t.Fatalf("%q, %v", ev, err)
	}
}
