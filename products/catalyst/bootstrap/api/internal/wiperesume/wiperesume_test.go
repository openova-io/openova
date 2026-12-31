package wiperesume

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	_ "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/all"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// mounted lays the parent's own access: every key both clouds
// require, each value beginning with prefix.
func mounted(t *testing.T, prefix string) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"aws.aws_access_key", "aws.aws_secret_key", "hetzner.hcloud_token", "hetzner.hcloud_project_id", "hetzner.object_storage_access_key", "hetzner.object_storage_secret_key", "hetzner.object_storage_region"} {
		if err := os.WriteFile(filepath.Join(dir, "cloud-credential."+name), []byte(prefix+name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	was := provisioner.CloudCredentialsDir()
	provisioner.SetCloudCredentialsDir(dir)
	t.Cleanup(func() { provisioner.SetCloudCredentialsDir(was) })
	wasProviders := provisioner.ProvidersDir
	provisioner.ProvidersDir = "../../../../../../infra/providers"
	t.Cleanup(func() { provisioner.ProvidersDir = wasProviders })
}

func twoClouds() Wipe {
	return Wipe{ID: "dep", Root: "no-such-folder", Request: provisioner.Request{
		SovereignFQDN: "one.example.com", Provider: "aws",
		Regions: []provisioner.RegionSpec{{Provider: "aws", CloudRegion: "region-a"}, {Provider: "hetzner", CloudRegion: "fsn1"}},
	}}
}

func call(provider string, creds map[string]string) providergroup.Call {
	return providergroup.Call{Group: provisioner.ProviderGroup{Provider: provider}, Creds: creds}
}

func TestOrderOf_SaysWhoseAccessAndNeverAValue(t *testing.T) {
	mounted(t, "parents-")
	parents := map[string]string{"aws_access_key": "parents-aws.aws_access_key", "aws_secret_key": "parents-aws.aws_secret_key", "region": "anywhere"}
	for _, c := range []struct {
		name  string
		admin bool
		creds map[string]string
		want  string
	}{
		{"a sovereign-admin with the parent's access", true, parents, accessParent},
		{"the same values from anyone else", false, parents, accessOwn},
		{"one value of the caller's own", true, map[string]string{"aws_access_key": "parents-aws.aws_access_key", "aws_secret_key": "callers"}, accessOwn},
		{"no access, only a setting", true, map[string]string{"region": "anywhere"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			order := OrderOf(c.admin, []providergroup.Call{call("aws", c.creds)})
			if got := order.Access["aws"]; got != c.want {
				t.Errorf("access = %q, want %q", got, c.want)
			}
			raw, err := json.Marshal(order)
			if err != nil {
				t.Fatal(err)
			}
			for key, value := range c.creds {
				if strings.Contains(string(raw), value) {
					t.Errorf("the order holds the value of %s: %s", key, raw)
				}
			}
		})
	}
}

func TestDecide(t *testing.T) {
	parent := map[string]string{"aws": accessParent, "hetzner": accessParent}
	taken := []provisioner.Holder{{ID: "other", Request: provisioner.Request{SovereignFQDN: "one.example.com"}}}
	for _, c := range []struct {
		name   string
		change func(*Wipe)
		stops  []string // none: the wipe goes on
	}{
		{"the parent's access to both", func(w *Wipe) { w.Order = &store.WipeOrder{Access: parent} }, nil},
		{"the second cloud's access came with the request", func(w *Wipe) {
			w.Order = &store.WipeOrder{Access: map[string]string{"aws": accessParent, "hetzner": accessOwn}}
		}, []string{`"hetzner"`, "credentialsByProvider.hetzner.hcloud_token", "ended with it"}},
		{"the first cloud's access came with the request", func(w *Wipe) {
			w.Order = &store.WipeOrder{Access: map[string]string{"aws": accessOwn, "hetzner": accessParent}}
		}, []string{`"aws"`, "credentials.aws_access_key", "ended with it"}},
		{"asked before the order existed", func(*Wipe) {}, []string{`"aws"`, "credentials.aws_access_key"}},
		{"asked before the order existed, the name is taken", func(w *Wipe) { w.Others = taken }, []string{"one.example.com", "other"}},
		{"the name is taken, with an order", func(w *Wipe) { w.Order, w.Others = &store.WipeOrder{Access: parent}, taken }, []string{"one.example.com", "other"}},
		{"a wiped record of the same name stands beside", func(w *Wipe) {
			w.Order, w.Others = &store.WipeOrder{Access: parent}, []provisioner.Holder{{ID: "other", Wiped: true, Request: taken[0].Request}}
		}, nil},
		{"the fifth time", func(w *Wipe) { w.Order = &store.WipeOrder{Access: parent, TakenUp: maxTakenUp - 1} }, nil},
		{"the sixth time", func(w *Wipe) { w.Order = &store.WipeOrder{Access: parent, TakenUp: maxTakenUp} }, []string{"5 times"}},
		{"this Sovereign itself", func(w *Wipe) { w.Order, w.Self = &store.WipeOrder{Access: parent}, "One.example.com" }, []string{"never wipes itself"}},
		{"no cloud in the record", func(w *Wipe) { w.Request.Provider, w.Request.Regions = "", nil }, []string{"names no cloud"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			mounted(t, "parents-")
			w := twoClouds()
			c.change(&w)
			before := 0
			if w.Order != nil {
				before = w.Order.TakenUp
			}
			p := Decide(w)
			if p.Order.TakenUp != before+1 || (w.Order != nil && w.Order.TakenUp != before) {
				t.Errorf("taken up %d after %d", p.Order.TakenUp, before)
			}
			if len(c.stops) == 0 {
				if p.Stopped != "" || len(p.Calls) != 2 {
					t.Fatalf("stopped by %q with %d calls; want both clouds", p.Stopped, len(p.Calls))
				}
				if a, b := p.Calls[0].Creds["aws_access_key"], p.Calls[1].Creds["hcloud_token"]; a != "parents-aws.aws_access_key" || b != "parents-hetzner.hcloud_token" {
					t.Errorf("the clouds got %q and %q, want each its own access", a, b)
				}
				return
			}
			if p.Stopped == "" || p.Calls != nil {
				t.Fatalf("the wipe goes on with %d calls", len(p.Calls))
			}
			for _, want := range c.stops {
				if !strings.Contains(p.Stopped, want) {
					t.Errorf("the reason does not say %q: %s", want, p.Stopped)
				}
			}
			if strings.Contains(p.Stopped, "parents-") {
				t.Errorf("the reason shows a value: %s", p.Stopped)
			}
		})
	}
}

// Nothing is destroyed on an order that is not on disk.
func TestTakeUp_StopsWhenTheOrderCannotBeSaved(t *testing.T) {
	mounted(t, "parents-")
	w := twoClouds()
	w.Order = &store.WipeOrder{Access: map[string]string{"aws": accessParent, "hetzner": accessParent}}
	calls, report := w.TakeUp(slog.New(slog.DiscardHandler), func(*store.WipeOrder) error { return errors.New("disk full") })
	if calls != nil || report == nil {
		t.Fatalf("the wipe goes on with %d calls", len(calls))
	}
	if !report.RecordRetained || !strings.Contains(strings.Join(report.Errors, " "), "disk full") || !strings.Contains(report.NextStep, "ask for the wipe again") {
		t.Errorf("the report does not say why, or what to do: %+v", report)
	}
}
