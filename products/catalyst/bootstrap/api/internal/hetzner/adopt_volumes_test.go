package hetzner

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// The API replaces the whole label set of a disk, so the labels the storage
// driver gave it are sent back with the Sovereign's one added, and a second
// run changes nothing.
func TestLabelAttachedVolumes_KeepsTheOtherLabels(t *testing.T) {
	const fqdn = "test-adopt-volumes.example.com"
	labels := map[string]string{"managed-by": "csi-driver"}
	changes := 0
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/servers", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"servers":[{"id":7,"name":"cp1"}]}`))
	})
	mux.HandleFunc("GET /v1/volumes", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"volumes": []any{map[string]any{"id": 42, "name": "pvc-a", "server": 7, "labels": labels}}})
	})
	mux.HandleFunc("PUT /v1/volumes/42", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Labels map[string]string `json:"labels"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		labels = body.Labels
		changes++
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	to, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	previous := purgeHTTPClient
	purgeHTTPClient = &http.Client{Transport: &rewriteTransport{from: "api.hetzner.cloud", to: to, base: http.DefaultTransport}}
	defer func() { purgeHTTPClient = previous }()

	for range 2 {
		if unowned, err := LabelAttachedVolumes(context.Background(), "token", fqdn, nil); err != nil || len(unowned) != 0 {
			t.Fatal(unowned, err)
		}
	}
	if want := map[string]string{"managed-by": "csi-driver", PurgeLabelKey: fqdn}; !maps.Equal(labels, want) || changes != 1 {
		t.Errorf("labels %v after %d changes, want %v after 1", labels, changes, want)
	}
}
