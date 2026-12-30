package gitea

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// TestOAuthApplications_TheFourCalls holds the requests and the reading of
// Gitea's answers: a list over more than one short page, a confidential
// application with one redirect address, a new secret at a change, and an
// absent application at a delete.
func TestOAuthApplications_TheFourCalls(t *testing.T) {
	var requests, bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.RequestURI())
		if r.Method == http.MethodPost || r.Method == http.MethodPatch {
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			b, _ := json.Marshal(in)
			bodies = append(bodies, string(b))
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Get("page") == "1":
			_, _ = w.Write([]byte(`[{"id":1,"name":"one"},{"id":2,"name":"two"}]`))
		case r.Method == http.MethodGet && r.URL.Query().Get("page") == "2":
			_, _ = w.Write([]byte(`[{"id":3,"name":"three","client_id":"c3","client_secret":"","confidential_client":true,"redirect_uris":["https://a.example/cb"]}]`))
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":4,"client_id":"c4","client_secret":"first"}`))
		case r.Method == http.MethodPatch:
			_, _ = w.Write([]byte(`{"id":4,"client_id":"c4","client_secret":"second"}`))
		default:
			http.Error(w, `{"message":"not found"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c, ctx := New(srv.URL, "t"), context.Background()

	apps, err := c.ListOAuthApplications(ctx)
	if err != nil || len(apps) != 3 || !reflect.DeepEqual(apps[2], OAuthApplication{ID: 3, Name: "three", ClientID: "c3", Confidential: true, RedirectURIs: []string{"https://a.example/cb"}}) {
		t.Fatalf("list: %+v, %v", apps, err)
	}
	made, err := c.CreateOAuthApplication(ctx, "n", "https://a.example/cb")
	if err != nil || made.ClientSecret != "first" {
		t.Fatalf("create: %+v, %v", made, err)
	}
	changed, err := c.UpdateOAuthApplication(ctx, 4, "n", "https://b.example/cb")
	if err != nil || changed.ClientSecret != "second" {
		t.Fatalf("change: %+v, %v", changed, err)
	}
	if err := c.DeleteOAuthApplication(ctx, 4); err != nil {
		t.Fatalf("delete of an absent application: %v", err)
	}
	const p = " /api/v1/user/applications/oauth2"
	if want := []string{"GET" + p + "?limit=50&page=1", "GET" + p + "?limit=50&page=2", "GET" + p + "?limit=50&page=3", "POST" + p, "PATCH" + p + "/4", "DELETE" + p + "/4"}; !reflect.DeepEqual(requests, want) {
		t.Errorf("requests\n got %v\nwant %v", requests, want)
	}
	if want := []string{
		`{"confidential_client":true,"name":"n","redirect_uris":["https://a.example/cb"]}`,
		`{"confidential_client":true,"name":"n","redirect_uris":["https://b.example/cb"]}`,
	}; !reflect.DeepEqual(bodies, want) {
		t.Errorf("bodies\n got %v\nwant %v", bodies, want)
	}
}

// TestOAuthApplications_AnAnswerWithoutASecretIsAFault: the secret is shown
// once, so an answer without one can never be stored as if it were complete.
func TestOAuthApplications_AnAnswerWithoutASecretIsAFault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":4,"client_id":"c4"}`))
	}))
	defer srv.Close()
	if _, err := New(srv.URL, "t").CreateOAuthApplication(context.Background(), "n", "https://a.example/cb"); err == nil || !strings.Contains(err.Error(), "no secret") {
		t.Fatalf("got %v", err)
	}
}

// TestOAuthRegions_OwnFirstThenEveryFollower: each region has a client of its
// own address and admin.
func TestOAuthRegions_OwnFirstThenEveryFollower(t *testing.T) {
	c := New("https://own.example", "t")
	c.Followers = []Follower{{Region: "b", BaseURL: "https://b.example", Username: "admin-b", Password: "pw-b"}}
	got := c.OAuthRegions()
	if len(got) != 2 || got[0].Region != "" || got[0].Client != c || got[1].Region != "b" {
		t.Fatalf("regions: %+v", got)
	}
	if f := got[1].Client; f.Username != "admin-b" || f.Password != "pw-b" || f.Token != "" || len(f.Followers) != 0 {
		t.Errorf("the follower's client carries another identity: user %q, followers %d", f.Username, len(f.Followers))
	}
}
