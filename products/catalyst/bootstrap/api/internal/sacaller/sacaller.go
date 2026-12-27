// Package sacaller tells catalyst-api which in-cluster workload sent a
// request. The workload presents its projected ServiceAccount token as
// `Authorization: Bearer`; a TokenReview of the cluster the API runs in
// judges the token and names the account. The token is never read here:
// the review checks its signature, its expiry and that the ServiceAccount
// still exists. Validate takes a token of the cluster's default audience;
// ValidateAudience takes only a token made for the one named audience.
//
// The internal routes of internal/handler (internal_auth.go) and the
// agent-token route of internal/agenttoken call the same function.
package sacaller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Validate runs a TokenReview against the cluster's authentication chain.
// Returns the resolved username on success, for example
// system:serviceaccount:<namespace>:<name>, or an error describing why the
// token was rejected.
//
// Production wires core to a real kubernetes.Interface; tests inject a
// fake.NewSimpleClientset and prepend a reactor for the `tokenreviews`
// resource so the apiserver round-trip is mocked.
func Validate(ctx context.Context, core kubernetes.Interface, bearer string) (string, error) {
	status, err := reviewToken(ctx, core, authnv1.TokenReviewSpec{Token: bearer})
	if err != nil {
		return "", err
	}
	return username(status)
}

// ValidateAudience is Validate for a token made for audience alone. The answer
// must name the audience: an authenticator that knows none leaves it empty.
func ValidateAudience(ctx context.Context, core kubernetes.Interface, bearer, audience string) (string, error) {
	status, err := reviewToken(ctx, core, authnv1.TokenReviewSpec{Token: bearer, Audiences: []string{audience}})
	if err != nil {
		return "", err
	}
	if !slices.Contains(status.Audiences, audience) {
		return "", fmt.Errorf("token review rejected: the token is not made for the audience %q", audience)
	}
	return username(status)
}

func reviewToken(ctx context.Context, core kubernetes.Interface, spec authnv1.TokenReviewSpec) (authnv1.TokenReviewStatus, error) {
	var none authnv1.TokenReviewStatus
	if spec.Token == "" {
		return none, fmt.Errorf("empty bearer token")
	}
	if core == nil {
		return none, fmt.Errorf("no cluster client to review the token with")
	}
	tr := &authnv1.TokenReview{Spec: spec}
	resp, err := core.AuthenticationV1().TokenReviews().Create(ctx, tr, metav1.CreateOptions{})
	if err != nil {
		return none, fmt.Errorf("token review API call failed: %w", err)
	}
	if !resp.Status.Authenticated {
		// resp.Status.Error is operator-actionable (e.g. "token expired").
		// Returned verbatim so the caller can log it.
		detail := resp.Status.Error
		if detail == "" {
			detail = "token not authenticated by apiserver"
		}
		return none, fmt.Errorf("token review rejected: %s", detail)
	}
	return resp.Status, nil
}

func username(status authnv1.TokenReviewStatus) (string, error) {
	user := strings.TrimSpace(status.User.Username)
	if user == "" {
		return "", fmt.Errorf("token review returned empty username")
	}
	return user, nil
}
