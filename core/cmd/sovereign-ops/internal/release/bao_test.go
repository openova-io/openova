package release

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/pivot"
)

// TestTheListKeepsWhatAnotherWriterAdds: OpenBao takes the list only on the
// version that was read, so an entry the console adds meanwhile is not lost.
func TestTheListKeepsWhatAnotherWriterAdds(t *testing.T) {
	version, value, posts := 0, map[string]interface{}(nil), 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if version == 0 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"data": map[string]interface{}{"data": value, "metadata": map[string]int{"version": version}}})
			return
		}
		var in struct {
			Options struct{ Cas *int }
			Data    map[string]interface{}
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Options.Cas == nil {
			t.Errorf("a write without check-and-set: %v", err)
			return
		}
		if posts++; posts == 1 {
			version, value = 1, map[string]interface{}{"fingerprints": []string{"of-the-console"}}
		}
		if *in.Options.Cas != version {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"errors":["check-and-set parameter did not match the current version"]}`)
			return
		}
		version, value = version+1, in.Data
	}))
	defer srv.Close()
	b := &bao{addr: srv.URL, token: "t", client: srv.Client()}
	key := map[string]string{"access_key": "a", "secret_key": "s"}
	add := func(held map[string]interface{}) (map[string]interface{}, error) {
		return pivot.AddToList(held, "huawei", key)
	}
	for i := 0; i < 2; i++ {
		if err := b.update(context.Background(), pivot.SharedListPath("huawei"), add); err != nil {
			t.Fatal(err)
		}
	}
	if posts != 2 || !strings.Contains(fmt.Sprint(value), "of-the-console") || !pivot.Listed(value, "huawei", key) {
		t.Fatalf("%d writes, value %v", posts, value)
	}
	value = map[string]interface{}{"fingerprints": "x"}
	if err := b.update(context.Background(), pivot.SharedListPath("huawei"), add); err == nil || posts != 2 {
		t.Fatalf("a list of another form was written over: %v", err)
	}
}
