package handlers

// The caller check of the debit port (POST /billing/metering/record).
//
// The engine presents a projected ServiceAccount token with audience
// billing-wallet as `Authorization: Bearer`. Order capture never reads the
// token itself: one TokenReview call to the Kubernetes API, made with the
// pod's own token and the cluster's certificate authority, judges its
// signature, expiry, audience and that the ServiceAccount still exists, and
// names the account. The route then admits only the account named by the
// setting WALLET_CALLER. Standard library only: this module imports no
// Kubernetes client library.

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

// WalletAudience is the audience the engine's projected token carries and the
// TokenReview asks for.
const WalletAudience = "billing-wallet"

// DefaultWalletCaller is the account the debit port admits when WALLET_CALLER
// is unset: the engine, bp-chargeback in namespace chargeback.
const DefaultWalletCaller = "system:serviceaccount:chargeback:chargeback"

// In-cluster defaults: the API server's Service name and the files the pod's
// projected kube-api-access volume holds.
const (
	DefaultReviewURL     = "https://kubernetes.default.svc/apis/authentication.k8s.io/v1/tokenreviews"
	DefaultPodJWTFile    = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	DefaultClusterCAFile = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
)

// ErrTokenRejected means the cluster's authentication did not accept the
// token for the audience: the caller is unauthenticated (401).
var ErrTokenRejected = errors.New("token review: token rejected")

// TokenReviewer names the account a bearer token belongs to. It returns an
// error wrapping ErrTokenRejected when the token is not valid for the
// audience, and another error when the review itself could not be made.
type TokenReviewer interface {
	Review(ctx context.Context, token string) (username string, err error)
}

// KubeTokenReviewer posts a TokenReview to the Kubernetes API.
type KubeTokenReviewer struct {
	URL       string       // the tokenreviews collection URL
	TokenFile string       // the pod's own token; read on every call, it rotates
	Audience  string       // the audience the presented token must carry
	Client    *http.Client // trusts the cluster's certificate authority
}

// NewInClusterTokenReviewer builds a KubeTokenReviewer from the pod's
// projected token and certificate authority at their standard paths.
func NewInClusterTokenReviewer(audience string) (*KubeTokenReviewer, error) {
	pem, err := os.ReadFile(DefaultClusterCAFile)
	if err != nil {
		return nil, fmt.Errorf("token review: read cluster CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("token review: %s holds no certificate", DefaultClusterCAFile)
	}
	return &KubeTokenReviewer{
		URL:       DefaultReviewURL,
		TokenFile: DefaultPodJWTFile,
		Audience:  audience,
		Client: &http.Client{
			Timeout:   5 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
		},
	}, nil
}

type tokenReview struct {
	APIVersion string            `json:"apiVersion"`
	Kind       string            `json:"kind"`
	Spec       tokenReviewSpec   `json:"spec"`
	Status     tokenReviewStatus `json:"status"`
}

type tokenReviewSpec struct {
	Token     string   `json:"token"`
	Audiences []string `json:"audiences"`
}

type tokenReviewStatus struct {
	Authenticated bool `json:"authenticated"`
	User          struct {
		Username string `json:"username"`
	} `json:"user"`
	Audiences []string `json:"audiences"`
	Error     string   `json:"error"`
}

// Review asks the API server who the token belongs to. The answer counts only
// when it is authenticated and its status names the audience: an API server
// that is not audience-aware returns no audiences, and such an answer is a
// rejection, not a pass.
func (k *KubeTokenReviewer) Review(ctx context.Context, token string) (string, error) {
	own, err := os.ReadFile(k.TokenFile)
	if err != nil {
		return "", fmt.Errorf("token review: read pod token: %w", err)
	}
	body, err := json.Marshal(tokenReview{
		APIVersion: "authentication.k8s.io/v1",
		Kind:       "TokenReview",
		Spec:       tokenReviewSpec{Token: token, Audiences: []string{k.Audience}},
	})
	if err != nil {
		return "", fmt.Errorf("token review: encode: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, k.URL, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("token review: request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(own)))
	resp, err := k.Client.Do(req)
	if err != nil {
		return "", fmt.Errorf("token review: call: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("token review: read answer: %w", err)
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("token review: API server answered %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var got tokenReview
	if err := json.Unmarshal(raw, &got); err != nil {
		return "", fmt.Errorf("token review: decode answer: %w", err)
	}
	if !got.Status.Authenticated {
		return "", fmt.Errorf("%w: %s", ErrTokenRejected, got.Status.Error)
	}
	audienceOK := false
	for _, a := range got.Status.Audiences {
		if a == k.Audience {
			audienceOK = true
		}
	}
	if !audienceOK {
		return "", fmt.Errorf("%w: audiences %v do not include %s", ErrTokenRejected, got.Status.Audiences, k.Audience)
	}
	if got.Status.User.Username == "" {
		return "", fmt.Errorf("%w: no user name", ErrTokenRejected)
	}
	return got.Status.User.Username, nil
}

// walletCallerRefusal judges the caller of the debit port. It returns 0 when
// the request comes from the account allowed, otherwise the status and the
// error text to answer with: 401 unauthenticated (no bearer, no reviewer, or
// a token the review rejects), 403 forbidden (a valid token of another
// account), 502 token-review-failed (the review could not be made; the
// failure is on the cluster side, as catalyst-api answers it on its internal
// routes).
func (h *Handler) walletCallerRefusal(r *http.Request) (int, string) {
	auth := r.Header.Get("Authorization")
	token := strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	if !strings.HasPrefix(auth, "Bearer ") || token == "" || h.WalletReviewer == nil {
		return http.StatusUnauthorized, "unauthenticated"
	}
	user, err := h.WalletReviewer.Review(r.Context(), token)
	if errors.Is(err, ErrTokenRejected) {
		return http.StatusUnauthorized, "unauthenticated"
	}
	if err != nil {
		slog.Error("debit port: token review failed", "error", err)
		return http.StatusBadGateway, "token-review-failed"
	}
	if user != h.WalletCaller {
		slog.Warn("debit port: caller refused", "user", user, "allowed", h.WalletCaller)
		return http.StatusForbidden, "forbidden"
	}
	return 0, ""
}
