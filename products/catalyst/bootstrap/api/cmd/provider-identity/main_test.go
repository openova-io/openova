package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound/outboundtest"
)

// The secrets of the tests: inSecret is the secret of the input,
// outSecret the secret of a key the fake adapter makes. Each holds the
// characters an error text escapes.
const (
	inSecret  = `in-secret "quoted" \ value/with?query&chars`
	outSecret = `out-secret "minted" \ key/with?query&chars`
)

// bare is a pack with no identity capability at all.
type bare struct{ name string }

func (b bare) Name() string { return b.name }
func (bare) Normalize(*providers.ProvisionSpec, *cloudprofile.Profile) error {
	return providers.ErrNotSupported
}
func (bare) TfVars(providers.ProvisionSpec, *cloudprofile.Profile) (map[string]any, error) {
	return nil, providers.ErrNotSupported
}
func (bare) Wipe(context.Context, providers.WipeSpec, func(string)) (*providers.WipeResult, error) {
	return nil, providers.ErrNotSupported
}
func (bare) ListServers(context.Context, string, string, providers.ProviderCreds) ([]providers.ServerInfo, error) {
	return nil, providers.ErrNotSupported
}
func (bare) ValidateCreds(context.Context, providers.ProviderCreds) error { return nil }

// The outcomes a fake adapter plays.
const (
	done         = "done"
	cloudRefused = "the cloud refused"
	noAnswer     = "the cloud did not answer"
	notSupported = "the adapter answers not supported"
	panics       = "the adapter panics"
	incomplete   = "the adapter answers no key"
)

// prober is a pack that probes only. Every failure it plays quotes the
// secret of its input, as a careless adapter could.
type prober struct {
	bare
	outcome string
}

func (p prober) fail(creds providers.ProviderCreds) error {
	s := creds.Get("secret_key")
	switch p.outcome {
	case cloudRefused:
		return fmt.Errorf("the cloud refused the key %q (%s), %s", s, url.QueryEscape(s), strconv.Quote(s))
	case noAnswer:
		return fmt.Errorf("Get https://cloud.test/?k=%s: context deadline exceeded", url.QueryEscape(s))
	case notSupported:
		return fmt.Errorf("adapter: %w", providers.ErrNotSupported)
	case panics:
		panic("the adapter broke on " + s)
	}
	return nil
}

func (p prober) ProbeKey(_ context.Context, creds providers.ProviderCreds) (bool, error) {
	switch p.outcome {
	case done:
		return true, nil
	case cloudRefused:
		return false, nil
	}
	return false, p.fail(creds)
}

// manager is a pack that mints. A failure of mint and rotate also returns
// a half-made key, which must never be printed.
type manager struct{ prober }

func (m manager) key(in providers.IdentityInput) (providers.IdentityOutput, error) {
	out := providers.IdentityOutput{Identity: "identity-1", KeyID: "key-2", Creds: providers.ProviderCreds{Raw: map[string]string{"access_key": "key-2", "secret_key": outSecret}}}
	switch m.outcome {
	case done:
		return out, nil
	case incomplete:
		return providers.IdentityOutput{Identity: "identity-1"}, nil
	}
	err := m.fail(in.Creds)
	return out, fmt.Errorf("%w; the half-made key %s", err, outSecret)
}

func (m manager) MintIdentity(_ context.Context, in providers.IdentityInput) (providers.IdentityOutput, error) {
	return m.key(in)
}

func (m manager) RotateKey(_ context.Context, in providers.IdentityInput) (providers.IdentityOutput, error) {
	return m.key(in)
}

func (m manager) RevokeKey(_ context.Context, in providers.IdentityInput) error {
	if m.outcome == done {
		return nil
	}
	return m.fail(in.Creds)
}

// The parent's access of the fake pack "mints": one rule is open.
func (m manager) CloseParentAccess(_ context.Context, in providers.ParentAccessInput) error {
	if m.outcome == done && len(in.Sources) == 1 && in.Regions[0].CloudRegion == "region-1" {
		return nil
	}
	return m.fail(in.Creds)
}

func (m manager) OpenParentAccess(_ context.Context, in providers.ParentAccessInput) ([]string, error) {
	if m.outcome == done {
		return []string{in.Sources[0] + " of " + in.DeploymentID}, nil
	}
	return nil, m.fail(in.Creds)
}

// packs resolves the fake packs: "mints" plays outcome with every verb,
// "probes" probes only, "bare" has neither.
func packs(outcome string) func(string) (providers.CloudProvider, error) {
	return func(name string) (providers.CloudProvider, error) {
		switch name {
		case "mints":
			return manager{prober{bare{name}, outcome}}, nil
		case "probes":
			return prober{bare{name}, outcome}, nil
		case "bare":
			return bare{name}, nil
		}
		return nil, errors.New("unknown provider " + name)
	}
}

// inputs are valid inputs of each verb.
var inputs = map[string]string{
	"mint":   `{"credentials":{"access_key":"key-1","secret_key":` + jsonString(inSecret) + `},"deploymentId":"0123456789abcdef","sovereignFqdn":"t1.omani.works","requestId":"req-1"}`,
	"rotate": `{"credentials":{"access_key":"key-1","secret_key":` + jsonString(inSecret) + `},"deploymentId":"0123456789abcdef","sovereignFqdn":"t1.omani.works","requestId":"req-2"}`,
	"revoke": `{"credentials":{"access_key":"key-1","secret_key":` + jsonString(inSecret) + `},"keyId":"key-1"}`,
	"probe":  `{"credentials":{"access_key":"key-1","secret_key":` + jsonString(inSecret) + `}}`,
}

// refusedInputs are inputs of each verb that must be refused: the second
// holds the secret, misplaced.
var refusedInputs = map[string]string{
	"mint":   `{"credentials":{"secret_key":` + jsonString(inSecret) + `},"deploymentId":"0123456789abcdef","sovereignFqdn":"t1.omani.works"}`,
	"rotate": `{"credentials":{"secret_key":` + jsonString(inSecret) + `},"deploymentId":"0123456789abcdef","sovereignFqdn":"t1.omani.works","requestId":"req-2","keyId":"key-1"}`,
	"revoke": `{"credentials":{"secret_key":` + jsonString(inSecret) + `},"keyId":` + jsonString(inSecret) + `}`,
	"probe":  `{"credentials":{"secret_key":` + jsonString(inSecret) + `},"requestId":"req-1"}`,
}

func jsonString(s string) string { b, _ := json.Marshal(s); return string(b) }

type result struct {
	code           int
	stdout, stderr string
}

func runWith(get func(string) (providers.CloudProvider, error), stdin string, args ...string) result {
	var out, errb bytes.Buffer
	code := run(context.Background(), args, strings.NewReader(stdin), &out, &errb, get)
	return result{code, out.String(), errb.String()}
}

// noSecretIn fails t when s holds a secret in any form an error text may
// quote it in.
func noSecretIn(t *testing.T, s string) {
	t.Helper()
	for _, v := range []string{inSecret, outSecret} {
		q := strconv.Quote(v)
		for _, f := range []string{v, q[1 : len(q)-1], jsonString(v)[1 : len(jsonString(v))-1], url.QueryEscape(v), url.PathEscape(v), "in-secret", "out-secret"} {
			if strings.Contains(s, f) {
				t.Fatalf("a secret (%q) is in %q", f, s)
			}
		}
	}
}

// TestExitCodes: every verb against every outcome, its exit code and what
// standard output holds. On every failure standard output is empty and
// standard error holds one line.
func TestExitCodes(t *testing.T) {
	type want struct {
		code   int
		stdout string // "" = empty; "key" = the key of the fake adapter
	}
	cases := []struct {
		outcome, pack string
		refused       bool // the input is refused
		want          map[string]want
	}{
		{outcome: done, pack: "mints", want: map[string]want{
			"mint": {0, "key"}, "rotate": {0, "key"}, "revoke": {0, "{}\n"}, "probe": {0, `{"accepted":true}` + "\n"}}},
		{outcome: done, pack: "mints", refused: true, want: map[string]want{
			"mint": {1, ""}, "rotate": {1, ""}, "revoke": {1, ""}, "probe": {1, ""}}},
		{outcome: cloudRefused, pack: "mints", want: map[string]want{
			"mint": {1, ""}, "rotate": {1, ""}, "revoke": {1, ""}, "probe": {3, `{"accepted":false}` + "\n"}}},
		{outcome: noAnswer, pack: "mints", want: map[string]want{
			"mint": {1, ""}, "rotate": {1, ""}, "revoke": {1, ""}, "probe": {1, ""}}},
		{outcome: notSupported, pack: "mints", want: map[string]want{
			"mint": {4, ""}, "rotate": {4, ""}, "revoke": {4, ""}, "probe": {4, ""}}},
		{outcome: done, pack: "probes", want: map[string]want{
			"mint": {4, ""}, "rotate": {4, ""}, "revoke": {4, ""}, "probe": {0, `{"accepted":true}` + "\n"}}},
		{outcome: cloudRefused, pack: "probes", want: map[string]want{
			"mint": {4, ""}, "rotate": {4, ""}, "revoke": {4, ""}, "probe": {3, `{"accepted":false}` + "\n"}}},
		{outcome: noAnswer, pack: "probes", want: map[string]want{
			"mint": {4, ""}, "rotate": {4, ""}, "revoke": {4, ""}, "probe": {1, ""}}},
		{outcome: done, pack: "bare", want: map[string]want{
			"mint": {4, ""}, "rotate": {4, ""}, "revoke": {4, ""}, "probe": {4, ""}}},
		{outcome: panics, pack: "mints", want: map[string]want{
			"mint": {1, ""}, "rotate": {1, ""}, "revoke": {1, ""}, "probe": {1, ""}}},
		{outcome: incomplete, pack: "mints", want: map[string]want{
			"mint": {1, ""}, "rotate": {1, ""}}},
	}
	for _, c := range cases {
		for _, verb := range []string{"mint", "rotate", "revoke", "probe"} {
			w, ok := c.want[verb]
			if !ok {
				continue
			}
			name := fmt.Sprintf("%s/%s/%s", c.pack, c.outcome, verb)
			if c.refused {
				name = fmt.Sprintf("%s/refused input/%s", c.pack, verb)
			}
			t.Run(name, func(t *testing.T) {
				in := inputs[verb]
				if c.refused {
					in = refusedInputs[verb]
				}
				r := runWith(packs(c.outcome), in, verb, "--provider", c.pack)
				if r.code != w.code {
					t.Fatalf("exit %d, want %d; stderr %q", r.code, w.code, r.stderr)
				}
				switch {
				case w.stdout == "key":
					var got struct {
						Identity, KeyID string
						Credentials     map[string]string
					}
					if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || got.Identity != "identity-1" || got.KeyID != "key-2" ||
						got.Credentials["secret_key"] != outSecret || strings.Count(r.stdout, "\n") != 1 {
						t.Fatalf("stdout %q", r.stdout)
					}
				case r.stdout != w.stdout:
					t.Fatalf("stdout %q, want %q", r.stdout, w.stdout)
				}
				if w.code == 0 || w.code == 3 {
					if r.stderr != "" {
						t.Fatalf("stderr %q on exit %d", r.stderr, w.code)
					}
					return
				}
				if strings.Count(r.stderr, "\n") != 1 || !strings.HasPrefix(r.stderr, "provider-identity: "+verb+": ") {
					t.Fatalf("stderr is not one line of the verb: %q", r.stderr)
				}
				noSecretIn(t, r.stderr)
			})
		}
	}
}

// TestSecretNeverOnStandardError: every verb, every failure in which the
// adapter quotes a secret, and a refused input that holds one in the wrong
// key: standard error holds no secret, and the cut is visible.
func TestSecretNeverOnStandardError(t *testing.T) {
	for _, verb := range []string{"mint", "rotate", "revoke", "probe"} {
		for _, outcome := range []string{cloudRefused, noAnswer, panics} {
			if verb == "probe" && outcome == cloudRefused {
				continue // a rejected key is an answer, exit 3, nothing on standard error
			}
			t.Run(verb+"/"+outcome, func(t *testing.T) {
				r := runWith(packs(outcome), inputs[verb], verb, "--provider", "mints")
				if r.code != 1 || r.stdout != "" {
					t.Fatalf("exit %d, stdout %q", r.code, r.stdout)
				}
				noSecretIn(t, r.stderr)
				if !strings.Contains(r.stderr, redacted) {
					t.Fatalf("the adapter's error quoted the secret and stderr shows no cut: %q", r.stderr)
				}
			})
		}
	}
	r := runWith(packs(done), refusedInputs["revoke"], "revoke", "--provider", "mints")
	if r.code != 1 || r.stdout != "" {
		t.Fatalf("revoke with the secret as key id: exit %d, stdout %q", r.code, r.stdout)
	}
	noSecretIn(t, r.stderr)
}

// TestInputRefused: each input rule, on every verb it applies to, refused
// with exit 1, empty standard output and a line that names no value.
func TestInputRefused(t *testing.T) {
	sec := jsonString(inSecret)
	cases := map[string]struct{ verb, stdin string }{
		"not JSON":                         {"probe", `{"credentials":{"secret_key":` + sec + `}` + "x"},
		"not an object":                    {"probe", `[` + sec + `]`},
		"two values":                       {"probe", `{"credentials":{}} {"credentials":{}}`},
		"empty":                            {"probe", ``},
		"no credentials":                   {"probe", `{}`},
		"credentials null":                 {"probe", `{"credentials":null}`},
		"credentials of the wrong type":    {"probe", `{"credentials":[` + sec + `]}`},
		"a credential of the wrong type":   {"probe", `{"credentials":{"secret_key":7}}`},
		"an unknown key":                   {"probe", `{"credentials":{},"token":` + sec + `}`},
		"a key of another verb":            {"revoke", `{"credentials":{},"keyId":"k","requestId":"r"}`},
		"mint without a deployment":        {"mint", `{"credentials":{},"sovereignFqdn":"t1.omani.works","requestId":"r"}`},
		"mint without a request id":        {"mint", `{"credentials":{},"deploymentId":"d1","sovereignFqdn":"t1.omani.works"}`},
		"rotate without a name":            {"rotate", `{"credentials":{},"deploymentId":"d1","requestId":"r"}`},
		"revoke without a key id":          {"revoke", `{"credentials":{}}`},
		"a deployment id that is not one":  {"mint", `{"credentials":{},"deploymentId":"../x","sovereignFqdn":"t1.omani.works","requestId":"r"}`},
		"a name that is not a domain name": {"mint", `{"credentials":{},"deploymentId":"d1","sovereignFqdn":"T1 x","requestId":"r"}`},
		"a request id that is not one":     {"rotate", `{"credentials":{},"deploymentId":"d1","sovereignFqdn":"t1.omani.works","requestId":"a b"}`},
		"a credential key that is no name": {"probe", `{"credentials":{"a b":"x"}}`},
		"too long":                         {"probe", `{"credentials":{"a":"` + strings.Repeat("x", maxInput) + `"}}`},
	}
	// What the line of a missing key says: absent is not an empty value.
	required := map[string]string{
		"mint without a deployment": "the key deploymentId is required",
		"mint without a request id": "the key requestId is required",
		"rotate without a name":     "the key sovereignFqdn is required",
		"revoke without a key id":   "the key keyId is required",
		"no credentials":            "the key credentials (an object) is required",
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := runWith(packs(done), c.stdin, c.verb, "--provider", "mints")
			if r.code != 1 || r.stdout != "" || strings.Count(r.stderr, "\n") != 1 || !strings.Contains(r.stderr, "standard input") || !strings.Contains(r.stderr, required[name]) {
				t.Fatalf("exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
			}
			noSecretIn(t, r.stderr)
		})
	}
}

// accessInput is a valid input of the parent-access verbs with the given
// regions and sources.
func accessInput(regions, sources string) string {
	return `{"credentials":{"secret_key":` + jsonString(inSecret) + `},"deploymentId":"dep-1","sovereignFqdn":"t1.omani.works","regions":` + regions + `,"sources":` + sources + `}`
}

// TestParentAccess: the two verbs answer what the pack answers, a failure is
// never an empty list, and no line holds the secret.
func TestParentAccess(t *testing.T) {
	const regions, sources = `[{"code":"r1","cloudRegion":"region-1"}]`, `["192.0.2.10/32"]`
	valid := accessInput(regions, sources)
	for _, c := range []struct {
		pack, outcome, verb string
		code                int
		stdout              string
	}{
		{"mints", done, verbAccessClose, 0, "{}\n"},
		{"mints", done, verbAccessRead, 0, `{"open":["192.0.2.10/32 of dep-1"]}` + "\n"},
		{"local", done, verbAccessRead, 0, `{"open":[]}` + "\n"},
		{"mints", cloudRefused, verbAccessClose, 1, ""},
		{"mints", noAnswer, verbAccessRead, 1, ""},
		{"mints", panics, verbAccessRead, 1, ""},
		{"mints", notSupported, verbAccessRead, 4, ""},
		{"mints", notSupported, verbAccessClose, 4, ""},
		{"probes", done, verbAccessClose, 4, ""},
		{"bare", done, verbAccessRead, 4, ""},
	} {
		t.Run(c.pack+" "+c.verb+" "+c.outcome, func(t *testing.T) {
			get := packs(c.outcome)
			if c.pack == "local" {
				get = providers.Get
			}
			r := runWith(get, valid, c.verb, "--provider", c.pack)
			if r.code != c.code || r.stdout != c.stdout || (r.stderr == "") != (c.code == 0) {
				t.Fatalf("exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
			}
			noSecretIn(t, r.stderr)
		})
	}
	for name, stdin := range map[string]string{
		"no regions":               accessInput(`[]`, sources),
		"a region without a code":  accessInput(`[{"cloudRegion":"region-1"}]`, sources),
		"a region that is no name": accessInput(`[{"code":"r1","cloudRegion":"../x"}]`, sources),
		"no sources":               accessInput(regions, `[]`),
		"the whole internet":       accessInput(regions, `["0.0.0.0/0"]`),
		"a host in a range":        accessInput(regions, `["192.0.2.10/24"]`),
		"an IPv6 range":            accessInput(regions, `["2001:db8::/32"]`),
		"no source at all":         inputs["probe"],
	} {
		for _, verb := range []string{verbAccessClose, verbAccessRead} {
			r := runWith(packs(done), stdin, verb, "--provider", "mints")
			if r.code != 1 || r.stdout != "" || !strings.Contains(r.stderr, "standard input") {
				t.Errorf("%s, %s: exit %d, stdout %q, stderr %q", verb, name, r.code, r.stdout, r.stderr)
			}
			noSecretIn(t, r.stderr)
		}
	}
}

// TestUsage: the arguments are the verb and the pack, nothing else; a
// credential is never taken from an argument.
func TestUsage(t *testing.T) {
	for name, args := range map[string][]string{
		"no argument":         nil,
		"an unknown verb":     {"delete", "--provider", "mints"},
		"no provider":         {"probe"},
		"an empty provider":   {"probe", "--provider", " "},
		"an extra argument":   {"probe", "--provider", "mints", inSecret},
		"an unknown flag":     {"probe", "--provider", "mints", "--secret", inSecret},
		"an unknown provider": {"probe", "--provider", "nowhere"},
	} {
		t.Run(name, func(t *testing.T) {
			r := runWith(packs(done), inputs["probe"], args...)
			if r.code != 1 || r.stdout != "" || strings.Count(r.stderr, "\n") != 1 {
				t.Fatalf("exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
			}
			noSecretIn(t, r.stderr)
		})
	}
}

// keyDriver is the part of the machine driver of the local pack that its
// identity uses: the ping and volumes with labels.
type keyDriver struct {
	mu      sync.Mutex
	volumes map[string]map[string]string
}

func (d *keyDriver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	name := strings.TrimPrefix(r.URL.Path, "/volumes/")
	switch {
	case r.URL.Path == "/_ping":
		_, _ = w.Write([]byte("OK"))
	case r.Method == http.MethodPost && r.URL.Path == "/volumes/create":
		var in struct {
			Name   string
			Labels map[string]string
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if _, ok := d.volumes[in.Name]; !ok {
			d.volumes[in.Name] = in.Labels
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"Name": in.Name, "Labels": d.volumes[in.Name]})
	case r.Method == http.MethodGet && r.URL.Path == "/volumes":
		var f map[string][]string
		_ = json.Unmarshal([]byte(r.URL.Query().Get("filters")), &f)
		k, v, _ := strings.Cut(f["label"][0], "=")
		out := []map[string]any{}
		for n, l := range d.volumes {
			if l[k] == v {
				out = append(out, map[string]any{"Name": n, "Labels": l})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": out})
	case r.Method == http.MethodGet && d.volumes[name] != nil:
		_ = json.NewEncoder(w).Encode(map[string]any{"Name": name, "Labels": d.volumes[name]})
	case r.Method == http.MethodDelete && d.volumes[name] != nil:
		delete(d.volumes, name)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "no such object", http.StatusNotFound)
	}
}

// TestLocalPackThroughTheCommand runs the sequence of gate check CLD-G17
// with the registered adapters: the local pack's adapter against a stand-in
// of its machine driver, and the two packs that cannot mint.
func TestLocalPackThroughTheCommand(t *testing.T) {
	d := &keyDriver{volumes: map[string]map[string]string{}}
	srv := httptest.NewServer(d)
	defer srv.Close()
	socket := "tcp://" + strings.TrimPrefix(srv.URL, "http://")
	outboundtest.StandIns(t)
	cmd := func(stdin string, args ...string) result { return runWith(providers.Get, stdin, args...) }
	type key struct {
		Identity    string            `json:"identity"`
		KeyID       string            `json:"keyId"`
		Credentials map[string]string `json:"credentials"`
	}
	decode := func(r result) key {
		t.Helper()
		var k key
		if r.code != 0 || json.Unmarshal([]byte(r.stdout), &k) != nil || k.KeyID == "" || k.Credentials["secret_key"] == "" {
			t.Fatalf("exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
		}
		return k
	}
	signed := func(k key, extra string) string {
		c, _ := json.Marshal(k.Credentials)
		return `{"credentials":` + string(c) + extra + `}`
	}
	op := `{"credentials":{"runner_socket":"` + socket + `"}`
	where := `,"deploymentId":"0123456789abcdef","sovereignFqdn":"t1.omani.works"`

	k1 := decode(cmd(op+where+`,"requestId":"mint-1"}`, "mint", "--provider", "local"))
	if k1.Identity != "catalyst-t1-omani-works-01234567" || k1.Credentials["access_key"] != k1.KeyID || k1.Credentials["runner_socket"] != socket {
		t.Fatalf("mint answered %+v", k1)
	}
	if r := cmd(signed(k1, ""), "probe", "--provider", "local"); r.code != 0 || r.stdout != `{"accepted":true}`+"\n" {
		t.Fatalf("probe of the minted key: %+v", r)
	}
	k2 := decode(cmd(signed(k1, where+`,"requestId":"rotate-1"`), "rotate", "--provider", "local"))
	if k2.Identity != k1.Identity || k2.KeyID == k1.KeyID {
		t.Fatalf("rotate answered %+v after %+v", k2, k1)
	}
	if r := cmd(signed(k2, ""), "probe", "--provider", "local"); r.code != 0 {
		t.Fatalf("probe of the new key: %+v", r)
	}
	if r := cmd(signed(k2, `,"keyId":"`+k1.KeyID+`"`), "revoke", "--provider", "local"); r.code != 0 || r.stdout != "{}\n" {
		t.Fatalf("revoke of the old key: %+v", r)
	}
	if r := cmd(signed(k1, ""), "probe", "--provider", "local"); r.code != 3 || r.stdout != `{"accepted":false}`+"\n" || r.stderr != "" {
		t.Fatalf("probe of the revoked key: %+v", r)
	}
	if r := cmd(op+where+`,"requestId":"mint-2"}`, "mint", "--provider", "local"); r.code != 1 || r.stdout != "" {
		t.Fatalf("a second mint of the identity: %+v", r)
	}
	if r := cmd(signed(k2, `,"keyId":"`+k2.KeyID+`"`), "revoke", "--provider", "local"); r.code != 0 || len(d.volumes) != 0 {
		t.Fatalf("revoke of the last key: %+v, volumes left %v", r, d.volumes)
	}
	for _, pack := range []string{"huawei", "hetzner", "given-server"} {
		for verb, in := range map[string]string{"mint": op + where + `,"requestId":"m"}`, "rotate": op + where + `,"requestId":"r"}`, "revoke": op + `,"keyId":"k"}`} {
			if r := cmd(in, verb, "--provider", pack); r.code != 4 || r.stdout != "" {
				t.Fatalf("%s on %s: %+v", verb, pack, r)
			}
		}
		if r := cmd(`{"credentials":{}}`, "probe", "--provider", pack); r.code != 1 || r.stdout != "" {
			t.Fatalf("probe on %s without credentials: %+v", pack, r)
		}
	}
}
