package runner

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/openbao"
)

// tlsStore moves a fake OpenBao to HTTPS and gives its address and the PEM of the
// certificate it serves, which stands for the listener CA.
func tlsStore(t *testing.T, srv **httptest.Server, h http.HandlerFunc) (string, string) {
	t.Helper()
	(*srv).Close()
	*srv = httptest.NewTLSServer(h)
	t.Cleanup((*srv).Close)
	return (*srv).URL, winPEM((*srv).Certificate().Raw)
}

// caFile writes a PEM to a file of the test and gives its path; an empty PEM gives
// the empty path, which trusts the system roots only.
func caFile(t *testing.T, data string) string {
	t.Helper()
	if data == "" {
		return ""
	}
	p := filepath.Join(t.TempDir(), "ca.crt")
	must(t, os.WriteFile(p, []byte(data), 0o600))
	return p
}

// The runner dials OpenBao over HTTPS trusting the listener CA it is given and
// nothing else: the system roots alone and an unrelated CA are refused, in every
// mode that reads the store (the facts over SSH, the enrolment and the remote
// management of Windows).
func TestRunnerTrustsOnlyTheListenerCAOfTheStore(t *testing.T) {
	setups := map[string]func(t *testing.T) (Config, Env, string){
		"ssh facts": func(t *testing.T) (Config, Env, string) {
			cfg, env, _, bao, _ := factsSetup(t)
			addr, ca := tlsStore(t, &bao.srv, bao.serve)
			cfg.OpenBaoAddress = addr
			return cfg, env, ca
		},
		"enrol": func(t *testing.T) (Config, Env, string) {
			cfg, env, _, bao, _, _ := enrolSetup(t, "admin", nil)
			addr, ca := tlsStore(t, &bao.srv, bao.serve)
			cfg.OpenBaoAddress = addr
			return cfg, env, ca
		},
		"winrm facts": func(t *testing.T) (Config, Env, string) {
			_, k, cfg, env := winrmSetup(t, TaskFacts)
			addr, ca := tlsStore(t, &k.srv, k.serve)
			cfg.OpenBaoAddress = addr
			return cfg, env, ca
		},
	}
	for name, setup := range setups {
		for _, c := range []struct {
			trust string
			ca    func(t *testing.T, listener string) string
			want  bool
		}{
			{"the system roots", func(*testing.T, string) string { return "" }, false},
			{"an unrelated CA", func(t *testing.T, _ string) string { return otherCert(t) }, false},
			{"the listener CA", func(_ *testing.T, listener string) string { return listener }, true},
		} {
			t.Run(name+" with "+c.trust, func(t *testing.T) {
				cfg, env, listener := setup(t)
				env.StoreCAFile = caFile(t, c.ca(t, listener))
				doc := runFacts(t, cfg, env)
				if got := doc.Outcome == runresult.Succeeded; got != c.want {
					t.Errorf("outcome %s %q, want succeeded %v", doc.Outcome, doc.Message, c.want)
				}
			})
		}
	}
}

// The node environment names the listener CA the Job mounts.
func TestNodeEnvReadsTheListenerCAOfTheStore(t *testing.T) {
	t.Setenv(openbao.CAFileEnv, StoreCAPath)
	if got := NodeEnv().StoreCAFile; got != StoreCAPath {
		t.Errorf("the CA file is %q, want %q", got, StoreCAPath)
	}
	t.Setenv(openbao.CAFileEnv, "")
	if got := NodeEnv().StoreCAFile; got != "" {
		t.Errorf("without the variable the CA file is %q, want none", got)
	}
}
