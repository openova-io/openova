package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

// sourceArgs are the flags of the command name against the simulated vCenter,
// with extra after them.
func (v *vcenter) sourceArgs(name, res string, extra ...string) []string {
	args := []string{name, "--provider-url", v.url, "--thumbprint", v.thumb,
		"--username-file", v.user, "--password-file", v.cred, "--result-file", res}
	return append(args, extra...)
}

// about is what the simulated vCenter says it is, read from its model.
func (v *vcenter) about() types.AboutInfo {
	si, ok := v.m.Map().Get(vim25.ServiceInstance).(*simulator.ServiceInstance)
	if !ok {
		v.t.Fatal("the simulator has no service instance")
	}
	return si.ServiceContent().About
}

// refuseReadsOf makes the simulator refuse every property read of an object of
// the kind for want of permission.
func (v *vcenter) refuseReadsOf(kind string) {
	v.failReadsOf(kind, &types.NoPermission{})
}

// failReadsOf makes the simulator answer every property read of an object of the
// kind with the fault f.
func (v *vcenter) failReadsOf(kind string, f types.BaseMethodFault) {
	v.m.Map().Handler = func(_ *simulator.Context, m *simulator.Method) (mo.Reference, types.BaseMethodFault) {
		var specs []types.PropertyFilterSpec
		switch req := m.Body.(type) {
		case *types.RetrieveProperties:
			specs = req.SpecSet
		case *types.RetrievePropertiesEx:
			specs = req.SpecSet
		}
		for _, s := range specs {
			for _, o := range s.ObjectSet {
				if o.Obj.Type == kind {
					return nil, f
				}
			}
		}
		return nil, nil
	}
	v.t.Cleanup(func() { v.m.Map().Handler = nil })
}

func decodeStrict(t *testing.T, raw json.RawMessage, into any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		t.Fatalf("decode the data %s: %v", raw, err)
	}
}

func TestPingReportsTheSource(t *testing.T) {
	v := newVCenter(t)
	about := v.about()
	if about.FullName == "" || about.InstanceUuid == "" {
		t.Fatalf("the simulator reports %+v, want a product and an identifier to compare with", about)
	}
	res := filepath.Join(t.TempDir(), "result")
	code, stdout, stderr := vmcopy(t, newApp(), v.sourceArgs("ping", res)...)
	if code != exitOK || stdout != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q; want 0 and nothing on stdout", code, stdout, stderr)
	}
	r := readResult(t, res)
	if !r.OK || r.Error != nil || r.Command != "ping" {
		t.Fatalf("result %+v, want an ok ping", r)
	}
	var d pingData
	decodeStrict(t, r.Data, &d)
	if d.Product != about.FullName || d.InstanceUUID != about.InstanceUuid {
		t.Fatalf("data %+v, want product %q and instance %q", d, about.FullName, about.InstanceUuid)
	}
}

// closedAddress is an address on this host where nothing listens.
func closedAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("close the listener: %v", err)
	}
	return addr
}

// errorPage is an HTTPS server that answers every request with 503, and the
// SHA-1 thumbprint of its certificate.
func errorPage(t *testing.T) (string, string) {
	t.Helper()
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(s.Close)
	return s.URL + "/sdk", soap.ThumbprintSHA1(s.Certificate())
}

func TestPingFailures(t *testing.T) {
	v := newVCenter(t)
	wrong := strings.Repeat("00:", 19) + "00"
	page, pageThumb := errorPage(t)
	cases := []struct {
		name   string
		extra  []string
		reason result.Reason
		parts  []string
	}{
		{"thumbprint", []string{"--thumbprint", wrong}, result.ThumbprintMismatch, []string{"thumbprint"}},
		{"no user file", []string{"--username-file", filepath.Join(t.TempDir(), "none")}, result.LoginFailed, []string{"none"}},
		{"no CA bundle", []string{"--ca-bundle-file", filepath.Join(t.TempDir(), "ca.pem")}, result.LoginFailed, []string{"CA bundle"}},
		{"no answer", []string{"--provider-url", "https://" + closedAddress(t) + "/sdk"}, result.ReadFailed, []string{"connect to"}},
		{"error page", []string{"--provider-url", page, "--thumbprint", pageThumb}, result.ReadFailed, []string{"503"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res := filepath.Join(t.TempDir(), "result")
			code, _, stderr := vmcopy(t, newApp(), v.sourceArgs("ping", res, c.extra...)...)
			if code != exitFail {
				t.Fatalf("exit %d, want %d; stderr %q", code, exitFail, stderr)
			}
			r := readResult(t, res)
			wantError(t, r, c.reason, c.parts...)
			if r.Data != nil {
				t.Fatalf("data %s, want none", r.Data)
			}
		})
	}
}

func TestPingLoginRefused(t *testing.T) {
	v := newVCenter(t)
	v.m.Map().Handler = func(_ *simulator.Context, m *simulator.Method) (mo.Reference, types.BaseMethodFault) {
		if m.Name == "Login" {
			return nil, &types.InvalidLogin{}
		}
		return nil, nil
	}
	t.Cleanup(func() { v.m.Map().Handler = nil })
	res := filepath.Join(t.TempDir(), "result")
	if code, _, stderr := vmcopy(t, newApp(), v.sourceArgs("ping", res)...); code != exitFail {
		t.Fatalf("exit %d, want %d; stderr %q", code, exitFail, stderr)
	}
	r := readResult(t, res)
	wantError(t, r, result.LoginFailed, "sign in as administrator@vsphere.local")
	if r.Data != nil {
		t.Fatalf("data %s, want none", r.Data)
	}
}

// TestPingCannotReadTheSession signs in and then fails to read the session: an
// account without the permission stays failed, a source that fails the read for
// any other cause is tried again.
func TestPingCannotReadTheSession(t *testing.T) {
	cases := []struct {
		name   string
		fault  types.BaseMethodFault
		reason result.Reason
	}{
		{"no permission", &types.NoPermission{}, result.LoginFailed},
		{"source error", &types.SystemError{Reason: "the service is restarting"}, result.ReadFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := newVCenter(t)
			v.failReadsOf("SessionManager", c.fault)
			res := filepath.Join(t.TempDir(), "result")
			if code, _, stderr := vmcopy(t, newApp(), v.sourceArgs("ping", res)...); code != exitFail {
				t.Fatalf("exit %d, want %d; stderr %q", code, exitFail, stderr)
			}
			r := readResult(t, res)
			wantError(t, r, c.reason, "read session")
			if r.Data != nil {
				t.Fatalf("data %s, want none", r.Data)
			}
		})
	}
}

func TestPingStopped(t *testing.T) {
	v := newVCenter(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := filepath.Join(t.TempDir(), "result")
	if code, _, stderr := vmcopyCtx(ctx, t, newApp(), v.sourceArgs("ping", res)...); code != exitFail {
		t.Fatalf("exit %d, want %d; stderr %q", code, exitFail, stderr)
	}
	wantError(t, readResult(t, res), result.Timeout)
}

func TestHelpListsTheSourceCommands(t *testing.T) {
	code, stdout, _ := vmcopy(t, newApp(), "--help")
	if code != exitOK {
		t.Fatalf("exit %d, want 0", code)
	}
	got := regexp.MustCompile(`(?m)^  (ping|describe-refs) +\S`).FindAllStringSubmatch(stdout, -1)
	if len(got) != 2 || got[0][1] != "ping" || got[1][1] != "describe-refs" {
		t.Fatalf("command lines %q in\n%s", got, stdout)
	}
}

func TestTheHelpOfTheSourceCommands(t *testing.T) {
	common := []string{"-provider-url", "-thumbprint", "-ca-bundle-file",
		`(default "/var/run/secrets/openova/username")`, `(default "/var/run/secrets/openova/password")`}
	for name, own := range map[string][]string{"ping": nil, "describe-refs": {"-network", "-datastore"}} {
		res := filepath.Join(t.TempDir(), "result")
		code, _, stderr := vmcopy(t, newApp(), name, "-h", "--result-file", res)
		if code != exitOK {
			t.Fatalf("%s: exit %d, want 0", name, code)
		}
		for _, flag := range append(common, own...) {
			if !strings.Contains(stderr, flag) {
				t.Fatalf("%s: the help lacks %s:\n%s", name, flag, stderr)
			}
		}
		if name == "ping" && strings.Contains(stderr, "-network") {
			t.Fatalf("ping lists --network:\n%s", stderr)
		}
		noFile(t, res)
	}
}

func TestSourceCommandUsageErrors(t *testing.T) {
	thumb := strings.Repeat("AB:", 19) + "AB"
	url := []string{"--provider-url", "https://vc.lab.example/sdk"}
	full := append(append([]string{}, url...), "--thumbprint", thumb)
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"no provider", []string{"--thumbprint", thumb}, "--provider-url is required"},
		{"no thumbprint", url, "--thumbprint is required"},
		{"thumbprint not in the accepted form", append(append([]string{}, url...), "--thumbprint", "AB:CD"), "--thumbprint: "},
		{"empty user file", append(append([]string{}, full...), "--username-file", ""), "--username-file and --password-file cannot be empty"},
		{"empty secret file", append(append([]string{}, full...), "--password-file", ""), "--username-file and --password-file cannot be empty"},
		{"an argument", append(append([]string{}, full...), "extra"), `unexpected argument "extra"`},
	}
	for _, name := range []string{"ping", "describe-refs"} {
		for _, c := range cases {
			t.Run(name+" "+c.name, func(t *testing.T) {
				res := filepath.Join(t.TempDir(), "result")
				args := append(append([]string{name}, c.args...), "--result-file", res)
				code, stdout, stderr := vmcopy(t, newApp(), args...)
				if code != exitUsage || stdout != "" || !strings.Contains(stderr, c.want) {
					t.Fatalf("exit %d, stdout %q, stderr %q; want %d and %q", code, stdout, stderr, exitUsage, c.want)
				}
				noFile(t, res)
			})
		}
	}
}
