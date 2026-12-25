package tokenreview

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const walletAudience = "billing-wallet"

// apiServer is a TLS stand-in for the Kubernetes API: it records each
// TokenReview it receives and answers with status (or with body alone).
type apiServer struct {
	got    []tokenReview
	auth   []string
	code   int
	status string
	body   string
}

func (a *apiServer) start(t *testing.T) (*KubeTokenReviewer, string) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/apis/authentication.k8s.io/v1/tokenreviews" {
			http.Error(w, "wrong route", http.StatusNotFound)
			return
		}
		var tr tokenReview
		_ = json.NewDecoder(r.Body).Decode(&tr)
		a.got = append(a.got, tr)
		a.auth = append(a.auth, r.Header.Get("Authorization"))
		w.WriteHeader(a.code)
		if a.body != "" {
			_, _ = w.Write([]byte(a.body))
			return
		}
		_, _ = w.Write([]byte(`{"apiVersion":"authentication.k8s.io/v1","kind":"TokenReview","status":` + a.status + `}`))
	}))
	t.Cleanup(srv.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("pod-token-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &KubeTokenReviewer{
		URL:       srv.URL + "/apis/authentication.k8s.io/v1/tokenreviews",
		TokenFile: tokenFile,
		Audience:  walletAudience,
		Client:    srv.Client(),
	}, tokenFile
}

// The review sends the presented token with the reviewer's audience, signs
// the call with the pod's own token re-read on every call, and returns the
// account the API server names.
func TestKubeTokenReviewer_NamesTheAccount(t *testing.T) {
	a := &apiServer{code: http.StatusCreated,
		status: `{"authenticated":true,"user":{"username":"system:serviceaccount:chargeback:chargeback"},"audiences":["billing-wallet"]}`}
	k, tokenFile := a.start(t)
	user, err := k.Review(context.Background(), "engine-token")
	if err != nil || user != "system:serviceaccount:chargeback:chargeback" {
		t.Fatalf("Review = %q, %v; want the engine's account", user, err)
	}
	if err := os.WriteFile(tokenFile, []byte("pod-token-2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Review(context.Background(), "engine-token"); err != nil {
		t.Fatal(err)
	}
	if len(a.got) != 2 || a.got[0].Kind != "TokenReview" || a.got[0].APIVersion != "authentication.k8s.io/v1" ||
		a.got[0].Spec.Token != "engine-token" || len(a.got[0].Spec.Audiences) != 1 || a.got[0].Spec.Audiences[0] != "billing-wallet" {
		t.Fatalf("TokenReview sent: %+v", a.got)
	}
	if a.auth[0] != "Bearer pod-token-1" || a.auth[1] != "Bearer pod-token-2" {
		t.Fatalf("Authorization of the two calls: %q, want the pod token as read at each call", a.auth)
	}
}

func TestKubeTokenReviewer_Refusals(t *testing.T) {
	cases := []struct {
		name     string
		code     int
		status   string
		rejected bool
	}{
		{"not authenticated", http.StatusCreated, `{"authenticated":false,"error":"token expired"}`, true},
		{"API server not audience-aware", http.StatusCreated, `{"authenticated":true,"user":{"username":"system:serviceaccount:chargeback:chargeback"}}`, true},
		{"another audience", http.StatusCreated, `{"authenticated":true,"user":{"username":"system:serviceaccount:chargeback:chargeback"},"audiences":["https://kubernetes.default.svc"]}`, true},
		{"no user name", http.StatusCreated, `{"authenticated":true,"user":{},"audiences":["billing-wallet"]}`, true},
		{"the service may not create TokenReviews", http.StatusForbidden, `{}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			k, _ := (&apiServer{code: c.code, status: c.status}).start(t)
			user, err := k.Review(context.Background(), "engine-token")
			if err == nil || user != "" {
				t.Fatalf("Review = %q, %v; want a refusal", user, err)
			}
			if errors.Is(err, ErrTokenRejected) != c.rejected {
				t.Fatalf("errors.Is(%v, ErrTokenRejected) = %v, want %v", err, !c.rejected, c.rejected)
			}
		})
	}
}

// The error text names why the API server refused, and never the presented
// token when the answer echoes the review.
func TestKubeTokenReviewer_ErrorText(t *testing.T) {
	k, _ := (&apiServer{code: http.StatusForbidden,
		body: `{"kind":"Status","reason":"Forbidden","message":"tokenreviews is forbidden"}`}).start(t)
	if _, err := k.Review(context.Background(), "engine-token"); err == nil || !strings.Contains(err.Error(), "403 Forbidden: tokenreviews is forbidden") {
		t.Fatalf("Review = %v, want the reason of the API server", err)
	}
	k, _ = (&apiServer{code: http.StatusInternalServerError,
		body: `{"kind":"TokenReview","spec":{"token":"engine-token"}}`}).start(t)
	if _, err := k.Review(context.Background(), "engine-token"); err == nil || strings.Contains(err.Error(), "engine-token") {
		t.Fatal("the error text of a failed review is missing or holds the presented token")
	}
}

func TestKubeTokenReviewer_NoPodToken(t *testing.T) {
	k, tokenFile := (&apiServer{code: http.StatusCreated, status: `{}`}).start(t)
	if err := os.Remove(tokenFile); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Review(context.Background(), "engine-token"); err == nil || errors.Is(err, ErrTokenRejected) {
		t.Fatalf("Review without the pod token = %v, want a failed review (not a rejection)", err)
	}
}
