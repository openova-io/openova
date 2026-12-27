package signinrelay

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authnv1 "k8s.io/api/authentication/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	fakek8s "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/signinmail"
)

const (
	address = "customer@example.org"
	code    = "481516"
	good    = `{"email":"` + address + `","code":"` + code + `"}`
)

// reviewer answers every TokenReview with this user, or rejects the token when
// user is "".
func reviewer(user string) func() (kubernetes.Interface, error) {
	client := fakek8s.NewClientset()
	client.PrependReactor("create", "tokenreviews", func(action clienttesting.Action) (bool, k8sruntime.Object, error) {
		out := action.(clienttesting.CreateAction).GetObject().(*authnv1.TokenReview).DeepCopy()
		if user == "" {
			out.Status = authnv1.TokenReviewStatus{Error: "token expired"}
		} else {
			out.Status = authnv1.TokenReviewStatus{Authenticated: true, User: authnv1.UserInfo{Username: user}}
		}
		return true, out, nil
	})
	return func() (kubernetes.Interface, error) { return client, nil }
}

func TestHandleCode(t *testing.T) {
	noCluster := func() (kubernetes.Interface, error) { return nil, errors.New("not in a cluster") }
	storefront := reviewer(SignInServiceAccount)
	for name, c := range map[string]struct {
		core   func() (kubernetes.Interface, error)
		auth   string
		body   string
		result error // what the send answers
		status int
		want   string // part of the answer
		sent   bool   // whether a send was tried
	}{
		"sent":              {storefront, "Bearer t", good, nil, 200, `"carrier":"notification","outcome":"sent"`, true},
		"not carried":       {storefront, "Bearer t", good, signinmail.ErrNotCarried, 200, `{"carrier":"own"}`, true},
		"outcome unknown":   {storefront, "Bearer t", good, fmt.Errorf("%w: reset", signinmail.ErrUnconfirmed), 200, `"outcome":"unconfirmed"`, true},
		"address refused":   {storefront, "Bearer t", good, signinmail.ErrRecipient, 422, "invalid-recipient", true},
		"service refuses":   {storefront, "Bearer t", good, errors.New("answered 503"), 502, "notice-failed", true},
		"no bearer":         {storefront, "", good, nil, 401, "missing-bearer", false},
		"another scheme":    {storefront, "Basic t", good, nil, 401, "missing-bearer", false},
		"token rejected":    {reviewer(""), "Bearer t", good, nil, 502, "token-review-failed", false},
		"no cluster":        {noCluster, "Bearer t", good, nil, 503, "no-cluster-client", false},
		"another account":   {reviewer("system:serviceaccount:org-services:gateway"), "Bearer t", good, nil, 403, "unauthorized-sa", false},
		"another namespace": {reviewer("system:serviceaccount:default:auth"), "Bearer t", good, nil, 403, "unauthorized-sa", false},
		"no JSON":           {storefront, "Bearer t", "code", nil, 400, "invalid-body", false},
		"five digits":       {storefront, "Bearer t", `{"email":"a@example.org","code":"12345"}`, nil, 400, "invalid-body", false},
		"letters":           {storefront, "Bearer t", `{"email":"a@example.org","code":"12345a"}`, nil, 400, "invalid-body", false},
		"no address":        {storefront, "Bearer t", `{"code":"123456"}`, nil, 400, "invalid-body", false},
		"two addresses":     {storefront, "Bearer t", `{"email":"a@example.org,b@example.org","code":"123456"}`, nil, 400, "invalid-body", false},
		"a header line":     {storefront, "Bearer t", `{"email":"a@example.org\r\nBcc: b","code":"123456"}`, nil, 400, "invalid-body", false},
		"too long":          {storefront, "Bearer t", `{"email":"` + strings.Repeat("a", 4096) + `@example.org","code":"123456"}`, nil, 400, "invalid-body", false},
	} {
		t.Run(name, func(t *testing.T) {
			var logged bytes.Buffer
			rt := New(slog.New(slog.NewTextHandler(&logged, nil)), c.core)
			sent := false
			rt.send = func(to, pin string) error {
				sent = true
				if to != address || pin != code {
					t.Error("the send got another address or code than the request holds")
				}
				return c.result
			}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/sign-in-codes", strings.NewReader(c.body))
			if c.auth != "" {
				req.Header.Set("Authorization", c.auth)
			}
			rec := httptest.NewRecorder()
			rt.HandleCode(rec, req)

			if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.want) {
				t.Errorf("answer %d %s, want %d with %s", rec.Code, rec.Body, c.status, c.want)
			}
			if sent != c.sent {
				t.Errorf("a send was tried: %v, want %v", sent, c.sent)
			}
			for _, private := range []string{code, address} {
				if strings.Contains(rec.Body.String()+logged.String(), private) {
					t.Error("the answer or the log holds the code or the address")
				}
			}
		})
	}
}

// A slow notification service is no failure: the storefront gets its answer
// after Patience, not after the send.
func TestHandleCode_SlowServiceIsUnconfirmed(t *testing.T) {
	prev := signinmail.Patience
	signinmail.Patience = 10 * time.Millisecond
	t.Cleanup(func() { signinmail.Patience = prev })

	rt := New(slog.New(slog.DiscardHandler), reviewer(SignInServiceAccount))
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	rt.send = func(string, string) error { <-release; return nil }

	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/sign-in-codes", strings.NewReader(good))
	req.Header.Set("Authorization", "Bearer t")
	rec := httptest.NewRecorder()
	rt.HandleCode(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"outcome":"unconfirmed"`) {
		t.Errorf("answer %d %s, want 200 and the outcome unconfirmed", rec.Code, rec.Body)
	}
}
