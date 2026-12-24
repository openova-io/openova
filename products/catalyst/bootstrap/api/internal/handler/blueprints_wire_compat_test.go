// Package handler — blueprints_wire_compat_test.go: unit tests for
// the simplified-shape decoders introduced by qa-loop iter-15 Fix #58.
//
// Each test exercises a single matrix-shape body (the exact bytes the
// qa-loop test executor sends per the test-matrix-target-state-final
// .json `action` field) and asserts the promoted canonical struct
// matches what the downstream Gitea client expects.

package handler

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/gitea"
)

func TestDecodeBlueprintPublishBody_Canonical(t *testing.T) {
	t.Parallel()
	in := []byte(`{"org":"acme","name":"bp-x","version":"1.0.0","blueprintYaml":"apiVersion: catalyst.openova.io/v1\nkind: Blueprint\nmetadata:\n  name: bp-x\nspec:\n  version: 1.0.0\n"}`)
	got, err := decodeBlueprintPublishBody(in, "default-org-from-fqdn")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Org != "acme" || got.Name != "bp-x" || got.Version != "1.0.0" {
		t.Fatalf("canonical decode mangled: %+v", got)
	}
	if !strings.Contains(got.BlueprintYAML, "Blueprint") {
		t.Fatalf("yaml lost: %q", got.BlueprintYAML)
	}
}

func TestDecodeBlueprintPublishBody_Simplified_TC081(t *testing.T) {
	t.Parallel()
	// Exact matrix shape per TC-081 action.
	in := []byte(`{"name":"bp-qa-custom","version":"0.1.0","chartTar":"BASE64GOESHERE"}`)
	got, err := decodeBlueprintPublishBody(in, "omantel")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Name != "bp-qa-custom" {
		t.Fatalf("name not promoted: %q", got.Name)
	}
	if got.Version != "0.1.0" {
		t.Fatalf("version not promoted: %q", got.Version)
	}
	if got.ChartTarball != "BASE64GOESHERE" {
		t.Fatalf("chartTar not aliased to chartTarball: %q", got.ChartTarball)
	}
	if got.Org != "omantel" {
		t.Fatalf("org default not applied from defaultOrg: %q", got.Org)
	}
	// Synthesized YAML must satisfy validateBlueprintYAML.
	if msg, ok := validateBlueprintYAML(got); !ok {
		t.Fatalf("synthesized yaml invalid: %s", msg)
	}
}

func TestDecodeBlueprintCurateBody_Simplified_TC083(t *testing.T) {
	t.Parallel()
	in := []byte(`{"name":"bp-qa-custom","newOrigin":"sovereign-curated"}`)
	got, newOrigin, err := decodeBlueprintCurateBody(in, "omantel")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.BlueprintName != "bp-qa-custom" {
		t.Fatalf("blueprintName not promoted: %q", got.BlueprintName)
	}
	if got.SourceOrg != "omantel" {
		t.Fatalf("sourceOrg default: %q", got.SourceOrg)
	}
	if newOrigin != "sovereign-curated" {
		t.Fatalf("newOrigin not extracted: %q", newOrigin)
	}
}

func TestDecodeBlueprintEditPRBody_Simplified_TC085(t *testing.T) {
	t.Parallel()
	in := []byte(`{"name":"bp-qa-custom","diff":"---\napiVersion: v1\n"}`)
	got, err := decodeBlueprintEditPRBody(in, "omantel")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Path != "bp-qa-custom/blueprint.yaml" {
		t.Fatalf("path inference from name failed: %q", got.Path)
	}
	if !strings.Contains(got.Content, "apiVersion") {
		t.Fatalf("diff alias not applied to content: %q", got.Content)
	}
	if got.Org != "omantel" {
		t.Fatalf("org default not applied: %q", got.Org)
	}
}

func TestDecodeBlueprintEditPRBody_Canonical_PreservesEmpty(t *testing.T) {
	t.Parallel()
	// The canonical strict-decode path MUST preserve an explicitly-empty
	// org so the downstream validator returns 400 — matches the pre-Fix
	// #58 contract that TestHandleBlueprintEditPR_BadRequest asserts.
	in := []byte(`{"path":"x","content":"y","title":"z"}`)
	got, err := decodeBlueprintEditPRBody(in, "omantel")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Org != "" {
		t.Fatalf("canonical decode should not default org: %q", got.Org)
	}
}

func TestSynthesizeMinimalBlueprintYAML(t *testing.T) {
	t.Parallel()
	yaml := synthesizeMinimalBlueprintYAML("bp-foo", "1.2.3")
	for _, want := range []string{"apiVersion: catalyst.openova.io/v1", "kind: Blueprint", "name: bp-foo", "version: 1.2.3"} {
		if !strings.Contains(yaml, want) {
			t.Fatalf("synthesized yaml missing %q:\n%s", want, yaml)
		}
	}
	// Must satisfy validateBlueprintYAML when wired into a request.
	req := blueprintPublishRequest{Name: "bp-foo", Version: "1.2.3", BlueprintYAML: yaml}
	if msg, ok := validateBlueprintYAML(req); !ok {
		t.Fatalf("synthesized yaml fails validateBlueprintYAML: %s", msg)
	}
}

// TestBlueprintListCuratable_ShowsWhatWasPublishedIntoTheOwnOrganization —
// a Blueprint published into the Sovereign's own Organization is in the list
// that is asked without "orgs", also when the publish named no Org.
func TestBlueprintListCuratable_ShowsWhatWasPublishedIntoTheOwnOrganization(t *testing.T) {
	const ownOrg = "env1-example-com"
	for name, body := range map[string]any{
		"publish names the Organization": blueprintPublishRequest{
			Org: ownOrg, Name: "bp-x", Version: "1.0.0", BlueprintYAML: validBlueprintYAML("bp-x", "1.0.0"),
		},
		"publish names no Organization": map[string]string{"name": "bp-x", "version": "1.0.0", "chartTar": "QkFTRTY0"},
	} {
		t.Run(name, func(t *testing.T) {
			h := NewWithPDM(silentLogger(), &fakePDM{})
			gc := newFakeGitea()
			h.SetGiteaClient(gc)
			dep := installUserAccessDeployment(t, h, "dep-bp-own-org")
			dep.Request.SovereignFQDN = "env1.example.com"
			if got := spineOrganizationSlug(dep); got != ownOrg {
				t.Fatalf("the Organization committed at start-up is %q, want %q", got, ownOrg)
			}
			base := "/api/v1/sovereigns/" + dep.ID + "/blueprints/"

			rec := callUserAccess(t, h, http.MethodPost, base+"publish", body, registerBlueprintRoutes)
			if rec.Code != http.StatusOK {
				t.Fatalf("publish: got %d want 200; body=%s", rec.Code, rec.Body.String())
			}
			// The fake keeps files and folders apart: show the folder of each
			// committed file in the Org it was really committed to.
			for _, c := range gc.changes {
				for _, f := range c.Files {
					folder, _, _ := strings.Cut(f.Path, "/")
					key := c.Repo.Owner + "/" + c.Repo.Name + "/"
					gc.dirs[key] = append(gc.dirs[key], gitea.ContentEntry{Name: folder, Type: "dir"})
				}
			}

			rec = callUserAccess(t, h, http.MethodGet, base+"curatable", nil, registerBlueprintRoutes)
			if rec.Code != http.StatusOK {
				t.Fatalf("list: got %d want 200; body=%s", rec.Code, rec.Body.String())
			}
			var got curatableBlueprintsResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("decode the list: %v", err)
			}
			if len(got.Items) != 1 || got.Items[0].Org != ownOrg || got.Items[0].Name != "bp-x" {
				t.Fatalf("list without orgs: got %+v, want bp-x of %s", got.Items, ownOrg)
			}
		})
	}
}

// TestDeploymentDefaultOrg_EmptyWithoutAnAddress — no deployment and no
// address give no Org, so the caller falls back to "default-org".
func TestDeploymentDefaultOrg_EmptyWithoutAnAddress(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	h := NewWithPDM(silentLogger(), &fakePDM{})
	if got := h.deploymentDefaultOrg("dep-unknown"); got != "" {
		t.Errorf("unknown deployment: got %q, want none", got)
	}
	dep := installUserAccessDeployment(t, h, "dep-bp-no-address")
	dep.Request.SovereignFQDN = " "
	if got := h.deploymentDefaultOrg(dep.ID); got != "" {
		t.Errorf("deployment without an address: got %q, want none", got)
	}
}
