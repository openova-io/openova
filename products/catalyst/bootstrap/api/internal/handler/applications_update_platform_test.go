package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// CTL-650: the Application routes commit the platform's own spine Applications.

// spineFile is the file of platform-gitea on the Sovereign of fluxSim.
var spineFile = intent.PlatformApplicationPath("omantel.omani.works", "platform-gitea")

// spineRouteFixture is a Handler whose cluster holds the spine Application
// platform-gitea with its file in the repository; path is its route.
func spineRouteFixture(t *testing.T) (h *Handler, client *dynamicfake.FakeDynamicClient, sim *fluxSim, path string) {
	t.Helper()
	h, client, sim, base := intentFixture(t, false)
	app := makeAppCR("catalyst", "platform-gitea", "1.2.3", "single-region", []string{"hz-fsn-rtz-prod"})
	app.SetLabels(map[string]string{intent.SpineLabel: "true"})
	app.SetAnnotations(map[string]string{intent.ChangeIDAnnotation: "registered"}) // its file is applied
	_ = unstructured.SetNestedField(app.Object, true, "spec", "bootstrap")
	_ = unstructured.SetNestedMap(app.Object, map[string]interface{}{"replicas": "2"}, "spec", "parameters")
	if _, err := client.Resource(ApplicationGVR()).Namespace("catalyst").Create(context.Background(), app, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	content, err := intent.Serialize(app)
	if err != nil {
		t.Fatal(err)
	}
	sim.Put(intent.OfferRepo, spineFile, content)
	client.ClearActions()
	return h, client, sim, base + "/platform-gitea?namespace=catalyst"
}

// spineBlob is the blob SHA of the file of platform-gitea, "" when it has none.
func spineBlob(sim *fluxSim) string {
	_, sha, _ := sim.Read(context.Background(), gitwrite.FleetIntent("omantel.omani.works"), intent.OfferRepo, spineFile)
	return sha
}

// spineCommits fails unless n commits were made, each to the file of
// platform-gitea alone.
func spineCommits(t *testing.T, sim *fluxSim, n int) {
	t.Helper()
	commits := sim.Commits()
	if len(commits) != n {
		t.Fatalf("%d commits; want %d: %+v", len(commits), n, commits)
	}
	for _, c := range commits {
		if c.Repo != intent.OfferRepo || !reflect.DeepEqual(c.Paths, []string{spineFile}) {
			t.Fatalf("a commit to %v wrote %v; want %v and %s", c.Repo, c.Paths, intent.OfferRepo, spineFile)
		}
	}
}

// answered fails unless rec has the code and the value of key; it returns the body.
func answered(t *testing.T, rec *httptest.ResponseRecorder, code int, key, value string) map[string]any {
	t.Helper()
	var body map[string]any
	if _ = json.Unmarshal(rec.Body.Bytes(), &body); rec.Code != code || body[key] != value {
		t.Fatalf("answer %d %s; want %d with %s %q", rec.Code, rec.Body.String(), code, key, value)
	}
	return body
}

// keepsParameters fails unless an update's answer carries the parameters of the
// committed file, the base of a screen's next edit (intent.AnswerUpdate).
func keepsParameters(t *testing.T, body map[string]any) {
	t.Helper()
	if want := map[string]any{"replicas": "2"}; !reflect.DeepEqual(body["parameters"], want) {
		t.Fatalf("the answer carries the parameters %v; want %v of the file", body["parameters"], want)
	}
}

func TestPlatformApplicationUpdateRouteCommits(t *testing.T) {
	shop := applicationUpdateRequest{DisplayName: "Shop"}
	t.Run("applied", func(t *testing.T) {
		h, client, sim, path := spineRouteFixture(t)
		rec := intentRequest(h, http.MethodPut, path, shop, map[string]string{"If-Match": `"` + spineBlob(sim) + `"`})
		keepsParameters(t, answered(t, rec, http.StatusOK, "displayName", "Shop"))
		spineCommits(t, sim, 1)
		live, err := client.Resource(ApplicationGVR()).Namespace("catalyst").Get(context.Background(), "platform-gitea", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if dn, _, _ := unstructured.NestedString(live.Object, "spec", "displayName"); dn != "Shop" {
			t.Fatalf("live displayName %q; want the committed Shop", dn)
		}
	})
	t.Run("committed, not applied yet", func(t *testing.T) {
		h, _, sim, path := spineRouteFixture(t)
		sim.off = true
		keepsParameters(t, answered(t, intentRequest(h, http.MethodPut, path, shop, nil), http.StatusAccepted, "state", "committed"))
		spineCommits(t, sim, 1)
	})
	t.Run("a stale If-Match", func(t *testing.T) {
		h, _, sim, path := spineRouteFixture(t)
		rec := intentRequest(h, http.MethodPut, path, shop, map[string]string{"If-Match": `"` + strings.Repeat("0", 40) + `"`})
		if body := answered(t, rec, http.StatusConflict, "error", "conflict"); body["currentRevision"] != spineBlob(sim) {
			t.Fatalf("the refusal names the revision %v; want the file's blob %s", body["currentRevision"], spineBlob(sim))
		}
		spineCommits(t, sim, 0)
	})
}

func TestPlatformApplicationDeleteRouteCommits(t *testing.T) {
	for _, c := range []struct {
		name       string
		off, hold  bool
		code       int
		key, value string
		gone       bool
	}{
		{name: "gone", code: http.StatusOK, key: "status", value: "deleted", gone: true},
		{name: "held by a finalizer", hold: true, code: http.StatusAccepted, key: "status", value: "uninstalling"},
		{name: "committed, not applied yet", off: true, code: http.StatusAccepted, key: "state", value: "committed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, client, sim, path := spineRouteFixture(t)
			sim.off, sim.hold = c.off, c.hold
			answered(t, intentRequest(h, http.MethodDelete, path, nil, nil), c.code, c.key, c.value)
			spineCommits(t, sim, 1)
			if sha := spineBlob(sim); sha != "" {
				t.Fatalf("the file is still there with the blob %s", sha)
			}
			_, err := client.Resource(ApplicationGVR()).Namespace("catalyst").Get(context.Background(), "platform-gitea", metav1.GetOptions{})
			if apierrors.IsNotFound(err) != c.gone {
				t.Fatalf("get after the delete: %v; want gone %v", err, c.gone)
			}
		})
	}
}

// With off the stand-in for Flux writes nothing, so every write the client
// records is one of the routes' own.
func TestPlatformApplicationRoutesNeverWriteToTheCluster(t *testing.T) {
	h, client, sim, path := spineRouteFixture(t)
	sim.off = true
	for _, rec := range []*httptest.ResponseRecorder{
		intentRequest(h, http.MethodPut, path, applicationUpdateRequest{DisplayName: "Shop"}, nil),
		intentRequest(h, http.MethodDelete, path, nil, nil),
	} {
		answered(t, rec, http.StatusAccepted, "state", "committed")
	}
	spineCommits(t, sim, 2)
	read := false
	for _, a := range client.Actions() {
		switch a.GetVerb() {
		case "get", "list", "watch":
			read = read || a.GetResource() == ApplicationGVR()
		default:
			t.Errorf("the routes sent a %s of %s to the cluster", a.GetVerb(), a.GetResource().Resource)
		}
	}
	if !read {
		t.Error("the recorded client saw no read of the Application: it is not the one the routes use")
	}
}
