package controller

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/application/internal/render"
)

// commitRelease writes the region file of web, as anyone who may push to the
// Organization's repository can.
func commitRelease(t *testing.T, fg *fakeGitea, version string, values map[string]interface{}) {
	t.Helper()
	file := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]interface{}{"name": "web", "namespace": "acme"},
		"spec":     map[string]interface{}{"chart": map[string]interface{}{"spec": map[string]interface{}{"chart": "bp-web", "version": version}}, "values": values},
	}}
	data, err := file.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	path, sha := render.RegionAppPath(testRegionA, "web"), ""
	if f, err := fg.GetFile(context.Background(), "acme", "catalyst-tenant", "main", path); err == nil {
		sha = f.SHA
	}
	if _, _, err := fg.PutFile(context.Background(), "acme", "catalyst-tenant", "main", path, data, sha); err != nil {
		t.Fatal(err)
	}
}

// A release file proves nothing: the commit that writes the Application can
// carry it too (ADR-0078).
func TestReconcile_ACommittedReleaseProvesNoSetting(t *testing.T) {
	limit := map[string]interface{}{"type": "object", "properties": map[string]interface{}{
		"replicas": map[string]interface{}{"type": "integer", "maximum": int64(3)},
	}}
	over := map[string]interface{}{"replicas": int64(99)}

	t.Run("a new Application above the limit", func(t *testing.T) {
		r, fg := unnamedWorld(t, over)
		catalogBecomes(t, r, "bp-web", "0.1.0", limit)
		dropRecord(t, r)
		commitRelease(t, fg, "0.1.0", over)
		wantRefused(t, r, ReasonInvalid, "replicas")
	})
	t.Run("an installed Application changed above the limit", func(t *testing.T) {
		r, fg := unnamedWorld(t, map[string]interface{}{"replicas": int64(1)})
		catalogBecomes(t, r, "bp-web", "0.1.0", limit)
		platformWrites(t, r)
		wantTaken(t, r, fg)
		commitRelease(t, fg, "0.1.0", over)
		change(t, r, over)
		wantRefused(t, r, ReasonInvalid, "replicas")
	})
	t.Run("a new Application of a version nobody recorded", func(t *testing.T) {
		params := map[string]interface{}{"extra": "x", "image": map[string]interface{}{"registry": "elsewhere"}}
		r, fg := unnamedWorld(t, params)
		catalogBecomes(t, r, "bp-web", "0.2.0", nil)
		dropRecord(t, r)
		commitRelease(t, fg, "0.1.0", params)
		wantRefused(t, r, ReasonVersionUnknown, "0.1.0")
	})
	t.Run("a required setting taken away", func(t *testing.T) {
		r, fg := unnamedWorld(t, map[string]interface{}{"replicas": int64(1), "image": map[string]interface{}{"tag": "1"}})
		platformWrites(t, r)
		wantTaken(t, r, fg)
		limit["required"] = []interface{}{"replicas"}
		limit["properties"].(map[string]interface{})["image"] = map[string]interface{}{"type": "object", "properties": map[string]interface{}{"tag": map[string]interface{}{"type": "string"}}}
		catalogBecomes(t, r, "bp-web", "0.1.0", limit)
		rest := map[string]interface{}{"image": map[string]interface{}{"tag": "1"}}
		commitRelease(t, fg, "0.1.0", rest)
		change(t, r, rest)
		wantRefused(t, r, ReasonInvalid, "replicas")
	})
}
