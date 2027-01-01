package iacbootstrap

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

var testGitClient = GitClientRef{Namespace: "acme", Account: "workspace", Declaration: "workspace"}

// twoStores is this region's store (region-a) and the store of region-b. The
// peer knows no ServiceAccount of region-a, only the identity token that
// region-a's store signs.
type twoStores struct {
	own, peer map[string]map[string]string // path below mounted/data/ → fields
	requests  []string
	peerHost  string // the host name the writer asked for
}

func (s *twoStores) kv(w http.ResponseWriter, r *http.Request, token string, values map[string]map[string]string) {
	if r.Header.Get("X-Vault-Token") != token {
		http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
		return
	}
	data, isData := strings.CutPrefix(r.URL.Path, "/v1/mounted/data/")
	meta, isMeta := strings.CutPrefix(r.URL.Path, "/v1/mounted/metadata/")
	switch {
	case isData && r.Method == http.MethodPost:
		var in struct {
			Data map[string]string `json:"data"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		values[data] = in.Data
		_, _ = w.Write([]byte(`{"data":{"version":1}}`))
	case isMeta && r.Method == http.MethodGet && values[meta] == nil:
		http.Error(w, `{"errors":[]}`, http.StatusNotFound)
	case isMeta && r.Method == http.MethodGet:
		_, _ = w.Write([]byte(`{"data":{"current_version":1,"versions":{"1":{"deletion_time":"","destroyed":false}}}}`))
	case isMeta && r.Method == http.MethodDelete:
		delete(values, meta)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
	}
}

// newTwoStores returns the stores, the own one and the HTTP client of the peer's,
// which knows the role alone.
func newTwoStores(t *testing.T, role string) (*twoStores, *OpenBaoStore, *http.Client) {
	t.Helper()
	s := &twoStores{own: map[string]map[string]string{}, peer: map[string]map[string]string{}}
	own := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests = append(s.requests, "own "+r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/v1/auth/kubernetes/login":
			_, _ = w.Write([]byte(`{"auth":{"client_token":"own-token"}}`))
		case "/v1/identity/oidc/token/openbao-peer-" + role:
			if r.Header.Get("X-Vault-Token") != "own-token" {
				http.Error(w, `{}`, http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"data":{"token":"signed-by-a"}}`))
		default:
			s.kv(w, r, "own-token", s.own)
		}
	}))
	t.Cleanup(own.Close)
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.requests = append(s.requests, "peer "+r.Method+" "+r.URL.Path)
		if r.URL.Path != "/v1/auth/jwt-peer-region-a/login" {
			s.kv(w, r, "peer-token", s.peer)
			return
		}
		var in struct{ Role, JWT string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Role != role || in.JWT != "signed-by-a" {
			http.Error(w, `{}`, http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"auth":{"client_token":"peer-token"}}`))
	}))
	t.Cleanup(peer.Close)
	to, err := url.Parse(peer.URL)
	if err != nil {
		t.Fatal(err)
	}
	hc := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		s.peerHost = r.URL.Hostname()
		r = r.Clone(r.Context())
		r.URL.Host = to.Host
		return http.DefaultTransport.RoundTrip(r)
	})}
	return s, newTestStore(t, own.URL, Role), hc
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestGitClientStore_EachRegionsValueLiesInItsOwnStore: a value of the own
// region never leaves it, and one of a peer region is written there under the
// signed identity, at the place the product's ServiceAccount alone reads.
func TestGitClientStore_EachRegionsValueLiesInItsOwnStore(t *testing.T) {
	ctx := context.Background()
	const path = "acme/sa/workspace/git-client-workspace/e1"
	for region, isPeer := range map[string]bool{"": false, "region-a": false, "region-b": true} {
		t.Run("region "+region, func(t *testing.T) {
			s, own, hc := newTwoStores(t, GitClientPeerRole)
			store := NewGitClientStore(own, "region-a", hc)
			here, there := s.own, s.peer
			if isPeer {
				here, there = s.peer, s.own
			}
			if has, err := store.Has(ctx, region, testGitClient); err != nil || has {
				t.Fatalf("before: has=%v, %v", has, err)
			}
			if err := store.Put(ctx, region, testGitClient, "id-1", "secret-1"); err != nil {
				t.Fatal(err)
			}
			if want := map[string]string{"client_id": "id-1", "client_secret": "secret-1"}; !reflect.DeepEqual(here[path], want) || len(here) != 1 {
				t.Errorf("stored %v at %v", here[path], here)
			}
			if len(there) != 0 {
				t.Errorf("the other region's store holds %v", there)
			}
			if has, err := store.Has(ctx, region, testGitClient); err != nil || !has {
				t.Fatalf("after: has=%v, %v", has, err)
			}
			for range 2 { // an absent value is not a fault
				if err := store.Delete(ctx, region, testGitClient); err != nil {
					t.Fatal(err)
				}
			}
			if len(here) != 0 {
				t.Errorf("left after the delete: %v", here)
			}
			if isPeer && s.peerHost != "openbao-region-b.openbao.svc.cluster.local" {
				t.Errorf("asked the peer as %q", s.peerHost)
			}
		})
	}
}

// TestGitClientStore_NoNameLeavesItsPlace: a name that would address another
// path sends no request at all.
func TestGitClientStore_NoNameLeavesItsPlace(t *testing.T) {
	s, own, hc := newTwoStores(t, GitClientPeerRole)
	store := NewGitClientStore(own, "region-a", hc)
	for _, ref := range []GitClientRef{
		{"acme", "workspace", "../../other"}, {"acme/sa/x", "workspace", "a"}, {"acme", "", "a"}, {"acme", "*", "a"},
	} {
		if err := store.Put(context.Background(), "", ref, "id", "secret"); err == nil {
			t.Errorf("%+v was accepted", ref)
		}
	}
	if err := store.Put(context.Background(), "", testGitClient, "id", ""); err == nil {
		t.Error("an empty secret was accepted")
	}
	if len(s.requests) != 0 {
		t.Errorf("requests: %v", s.requests)
	}
}

// TestPeerStoreAddr: the peer listens at the same stage as the own store.
func TestPeerStoreAddr(t *testing.T) {
	for own, want := range map[string]string{
		"https://openbao.openbao.svc.cluster.local:8202": "https://openbao-b.openbao.svc.cluster.local:8202",
		"https://openbao.openbao.svc.cluster.local":      "https://openbao-b.openbao.svc.cluster.local:8202",
		"http://openbao.openbao.svc.cluster.local":       "http://openbao-b.openbao.svc.cluster.local:8200",
	} {
		if got, err := peerStoreAddr(own, "b"); err != nil || got != want {
			t.Errorf("%s: %s, %v", own, got, err)
		}
	}
	if _, err := peerStoreAddr("https://openbao:8202", "b.evil.example/"); err == nil {
		t.Error("a region that is a host name was accepted")
	}
}
