// Package tokenreview names the workload behind a projected service-account
// token of this cluster.
//
// A caller presents the token as `Authorization: Bearer`, for the audience of
// the service it calls. The service never reads the token itself: one
// TokenReview call to the Kubernetes API, made with the pod's own token and
// the cluster's certificate authority, judges its signature, expiry, audience
// and that the service account still exists, and names the account. Standard
// library only: no Kubernetes client library.
package tokenreview

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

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
		return "", fmt.Errorf("token review: API server answered %d %s", resp.StatusCode, refusal(raw))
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

// refusal names the reason and the message of the API server's Status object.
// Any other body is left out of the error text, because an answer that echoes
// the review holds the presented token.
func refusal(raw []byte) string {
	var st struct {
		Kind    string `json:"kind"`
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &st) != nil || st.Kind != "Status" {
		return "without a Status object"
	}
	return st.Reason + ": " + st.Message
}
