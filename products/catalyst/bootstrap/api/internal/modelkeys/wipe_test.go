package modelkeys

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/upstream"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	_ "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/aws" // registers the adapter
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// refusing is a Git that answers every read with 403.
type refusing struct{ gitwrite.Writer }

func (refusing) Read(context.Context, gitwrite.Scope, gitwrite.Repo, string) ([]byte, string, error) {
	return nil, "", errors.New("HTTP 403")
}

// AIP-623: in the order of a wipe (EndModelKey, then the provider's wipe with
// its real adapter and the engine's real Destroy) the destroy runs whatever
// Git answers, the registry is asked whatever the offer is, and a key is named
// unless the registry showed that it is not registered.
func TestWipeDestroysWhateverTheRegistryAnswers(t *testing.T) {
	saved := provisioner.OwnVariables
	provisioner.OwnVariables = func(context.Context) (upstream.Variables, bool, error) { return upstream.Variables{}, false, nil }
	bounds := provisioner.SetModelKeyEndBounds(provisioner.ModelKeyEndBounds{Total: 400 * time.Millisecond, First: 20 * time.Millisecond})
	t.Cleanup(func() {
		provisioner.OwnVariables = saved
		provisioner.SetModelKeyEndBounds(*bounds)
	})
	const id = "0123456789abcdef"
	const published = "https://models.t1.example.org"
	down := func(h *harness) { h.git.Close() }
	refuse := func(h *harness) {
		d, _ := h.route.Intent()
		d.Git = refusing{h.git}
		h.route.Intent = func() (intent.Deps, error) { return d, nil }
	}
	none := func(h *harness) {
		h.route.Intent = func() (intent.Deps, error) { return intent.Deps{}, ErrNoRegistry }
	}
	for _, c := range []struct {
		name, address string
		issued        bool
		setup         func(h *harness)
		asked, stands bool
	}{
		{"offer off, not registered", "", false, nil, true, false},
		{"offer off, key given, registry readable", "", true, nil, true, false},
		{"offer off, Git down", "", false, down, true, true},
		{"offer off, Git refuses", "", false, refuse, true, true},
		{"offer off, no Sovereign and so no registry", "", false, none, true, false},
		{"offer on, not registered", published, false, nil, true, false},
		{"offer on, key given, registry readable", published, true, nil, true, false},
		{"offer on, key given, Git down", published, true, down, true, true},
		{"offer on, key given, Git refuses", published, true, refuse, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			t.Setenv("CATALYST_TOFU_WORKDIR", t.TempDir())
			t.Setenv("CATALYST_MODEL_GATEWAY_URL", c.address)
			if c.issued {
				if _, err := h.route.Issue(context.Background(), childFQDN, id); err != nil {
					t.Fatal(err)
				}
			}
			if c.setup != nil {
				c.setup(h)
			}
			var mu sync.Mutex
			asked := 0
			provisioner.SetModelKeyRevoker(func(ctx context.Context, f, d string) error {
				mu.Lock()
				asked++
				mu.Unlock()
				return h.route.Revoke(ctx, f, d)
			})
			t.Cleanup(func() { provisioner.SetModelKeyRevoker(nil) })
			req := provisioner.Request{Provider: "aws", SovereignFQDN: childFQDN, DeploymentID: id}
			note := provisioner.EndModelKey(&sync.Mutex{}, &req, id, func(string, string, string) {}, func() {})
			mu.Lock()
			if (asked > 0) != c.asked || (note != "") != c.stands || c.stands && !strings.Contains(note, ChildKeyName(id)+" ") {
				t.Errorf("asked %d times, note %q; want asked: %v, a note that names %s: %v", asked, note, c.asked, ChildKeyName(id), c.stands)
			}
			asked = 0
			mu.Unlock()
			g, _ := providergroup.Wipe(context.Background(), providergroup.WipeInput{DeploymentID: id, FQDN: childFQDN}, providergroup.Call{Group: provisioner.ProviderGroup{Provider: "aws"}, Request: req}, true, func(string, string, string) {})
			if !g.TofuDestroyed {
				t.Errorf("the destroy did not run: %v", g.Errors)
			}
			mu.Lock()
			defer mu.Unlock()
			if asked != 0 {
				t.Errorf("the provider's wipe asked for %d revokes, want none", asked)
			}
		})
	}
}
