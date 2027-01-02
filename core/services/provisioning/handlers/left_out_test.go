package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/provisioning/store"
)

// An application that nothing is installed for is named in plain words, and
// every product that installs is left alone.
func TestLeftOutSentence(t *testing.T) {
	for product := range applicationOfProduct {
		if _, retired := retiredProducts[product]; retired {
			continue
		}
		if s := leftOutSentence(product, deployStepPrefix+"X"); s != "" {
			t.Errorf("%s installs, yet: %q", product, s)
		}
	}
	for product, want := range map[string]string{
		"newapi": "Gateway One is no longer offered, so it was not installed.",
		"umami":  "Gateway One cannot be installed on this platform as it is offered today.",
		"":       "Gateway One cannot be installed on this platform as it is offered today.",
	} {
		got := leftOutSentence(product, deployStepPrefix+"Gateway One")
		if !strings.HasPrefix(got, want) || !strings.Contains(got, "The rest of your order goes on without it") || customerFacingMessage(got) != got {
			t.Errorf("%q: %q, want %q and that the order goes on", product, got, want)
		}
	}
}

// The record the page of the order reads marks such a step, also when it is the
// one the platform refused, and marks no other.
func TestTheStepOfALeftOutApplicationIsMarked(t *testing.T) {
	h, _, _ := apiHarness(t, http.StatusCreated, `{}`)
	ctx := context.Background()
	steps := buildProvisionSteps(nil, []string{"a", "b", "c", "d"}, map[string]string{"a": "Alpha", "b": "Beta", "c": "Gamma", "d": "Delta"})
	p := &store.Provision{TenantID: "org-1", OrderID: "order-1", Status: "provisioning", Steps: steps}
	if err := h.Provisions.CreateProvision(ctx, p); err != nil {
		t.Fatal(err)
	}
	at := map[string]int{}
	for i, s := range steps {
		at[s.Name] = i
	}
	h.completeStepAs(ctx, p.ID, "org-1", at["Deploying Alpha"], len(steps), store.ProvisionStep{Name: "Deploying Alpha", Message: "left", LeftOut: true})
	h.writeFailedStep(ctx, p.ID, at["Deploying Beta"], store.ProvisionStep{Name: "Deploying Beta", Message: "refused", LeftOut: true})
	h.completeStep(ctx, p.ID, "org-1", at["Deploying Gamma"], "Deploying Gamma", len(steps))
	h.failStep(ctx, p.ID, "org-1", at["Deploying Delta"], "Deploying Delta", "timed out")

	got, err := h.Provisions.GetProvision(ctx, p.ID)
	if err != nil || got == nil {
		t.Fatalf("%v %v", got, err)
	}
	if got.Progress != 2*100/len(steps) {
		t.Errorf("progress %d, want the two completed steps of %d", got.Progress, len(steps))
	}
	for name, want := range map[string][2]any{
		"Deploying Alpha": {"completed", true}, "Deploying Beta": {"failed", true},
		"Deploying Gamma": {"completed", false}, "Deploying Delta": {"failed", false},
	} {
		raw, _ := json.Marshal(got.Steps[at[name]])
		var wire struct {
			Status  string `json:"status"`
			Message string `json:"message"`
			DoneAt  string `json:"done_at"`
			LeftOut bool   `json:"left_out"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil || wire.Status != want[0] || wire.LeftOut != want[1] || wire.Message == "" || wire.DoneAt == "" {
			t.Errorf("%s: %s", name, raw)
		}
		if strings.Contains(string(raw), "left_out") != want[1].(bool) {
			t.Errorf("%s: %s, want the mark only where something was left out", name, raw)
		}
	}
}
