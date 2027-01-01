package givenserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// Everything this package says, sends or hands on, in good and bad runs, is
// searched for any line of the owner's key.
func TestTheKeyIsNowhere(t *testing.T) {
	r := newRegistry(t, "amd64", true)
	for name, change := range map[string]func(*standIn, *providers.ProvisionSpec){
		"good": func(*standIn, *providers.ProvisionSpec) {},
		"another host key": func(_ *standIn, p *providers.ProvisionSpec) {
			p.Creds.Raw[fieldHostKey] = "SHA256:" + strings.Repeat("a", 43)
		},
		"key not let in": func(_ *standIn, p *providers.ProvisionSpec) { p.Creds.Raw[fieldKey], _ = newKey(t) },
		"half a key":     func(_ *standIn, p *providers.ProvisionSpec) { p.Creds.Raw[fieldKey] = p.Creds.Raw[fieldKey][:120] },
		"no address":     func(_ *standIn, p *providers.ProvisionSpec) { p.Creds.Raw[fieldAddress] = "127.0.0.1:1" },
		"no sudo":        func(s *standIn, p *providers.ProvisionSpec) { p.Creds.Raw[fieldUser] = "ops"; s.noSudo = true },
		"refused":        func(s *standIn, _ *providers.ProvisionSpec) { s.says["machine-check"] = failed("does not fit") },
		"broken layer":   func(s *standIn, _ *providers.ProvisionSpec) { s.brokenLayer = true },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStandIn(t)
			s.record = `{"installation":"` + testID + `","nodeIP":"192.0.2.10"}`
			spec := s.spec()
			change(s, &spec)
			var said strings.Builder
			progress := func(x string) { said.WriteString(x + "\n") }
			p := adapter(t, r)
			p.destroy = func(_ context.Context, req provisioner.Request, _ chan<- provisioner.Event) error {
				b, _ := json.Marshal(req)
				_, _ = fmt.Fprintf(&said, "%s %+v\n", b, req.Credentials)
				return nil
			}
			_, e1 := p.Preflight(context.Background(), providers.PreflightInput{Spec: spec, Progress: progress})
			_, e2 := p.PostApply(context.Background(), providers.PostApplyInput{Spec: spec, Progress: progress, Outputs: map[string]any{outputDocument: map[string]any{"site-1": testDoc}}})
			w, e3 := p.Wipe(context.Background(), providers.WipeSpec{DeploymentID: testID, SovereignFQDN: "sov.example.test", Creds: spec.Creds}, progress)
			vars, e4 := p.TfVars(spec, packProfile(t))
			_, _ = fmt.Fprintf(&said, "%v %v %v %v %+v %v %v %v %v", e1, e2, e3, e4, w, vars, s.commands(), s.got, os.Environ())
			if name == "another host key" && s.commands() != nil {
				t.Errorf("commands ran on a machine with another host key: %v", s.commands())
			}
			if strings.Contains(strings.Join(s.commands(), "\n"), "a-secret-of-the-installation") {
				t.Error("the document is on a command line")
			}
			for _, l := range strings.Split(spec.Creds.Raw[fieldKey], "\n") {
				if len(l) > 20 && strings.Contains(said.String(), l) {
					t.Errorf("a line of the key is in what was said: %q", l)
				}
			}
			t.Logf("%v | %v | %v", e1, e2, w.Errors)
		})
	}
}
