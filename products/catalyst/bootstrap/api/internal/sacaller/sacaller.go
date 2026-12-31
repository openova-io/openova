// Package sacaller tells catalyst-api which in-cluster workload sent a
// request. The workload presents its projected ServiceAccount token as
// `Authorization: Bearer`; a TokenReview of the cluster the API runs in
// judges the token and names the account. The token is never read here:
// the review checks its signature, its expiry and that the ServiceAccount
// still exists. Validate takes a token of the cluster's default audience;
// ValidateFor takes only a token made for the one named audience.
//
// The internal routes of internal/handler (internal_auth.go) and the
// agent-token route of internal/agenttoken call the same function. A route
// whose token is made for one purpose asks for that audience (ValidateFor,
// internal/productdoor, internal/signinrelay).
package sacaller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// ErrNotReviewed marks the errors where no judgement was made: there is no
// cluster client or the call failed. Every other error is a refused token.
var ErrNotReviewed = errors.New("token not reviewed")

// Validate runs a TokenReview against the cluster's authentication chain.
// Returns the resolved username on success, for example
// system:serviceaccount:<namespace>:<name>, or an error describing why the
// token was rejected.
//
// Production wires core to a real kubernetes.Interface; tests inject a
// fake.NewSimpleClientset and prepend a reactor for the `tokenreviews`
// resource so the apiserver round-trip is mocked.
func Validate(ctx context.Context, core kubernetes.Interface, bearer string) (string, error) {
	return validate(ctx, core, bearer, nil)
}

// ValidateFor is Validate for a token that was made for audience: a token made
// for anything else is refused. An authenticator that knows no audiences names
// none in its answer; such an answer says nothing about the audience and is a
// refusal too.
func ValidateFor(ctx context.Context, core kubernetes.Interface, bearer, audience string) (string, error) {
	if audience == "" {
		return "", fmt.Errorf("no audience to review the token for")
	}
	return validate(ctx, core, bearer, []string{audience})
}

func validate(ctx context.Context, core kubernetes.Interface, bearer string, audiences []string) (string, error) {
	if bearer == "" {
		return "", fmt.Errorf("empty bearer token")
	}
	if core == nil {
		return "", notReviewed{errors.New("no cluster client to review the token with")}
	}
	tr := &authnv1.TokenReview{Spec: authnv1.TokenReviewSpec{Token: bearer, Audiences: audiences}}
	resp, err := core.AuthenticationV1().TokenReviews().Create(ctx, tr, metav1.CreateOptions{})
	if err != nil {
		return "", notReviewed{fmt.Errorf("token review API call failed: %w", err)}
	}
	if !resp.Status.Authenticated {
		// resp.Status.Error is operator-actionable (e.g. "token expired").
		// Returned verbatim so the caller can log it.
		detail := resp.Status.Error
		if detail == "" {
			detail = "token not authenticated by apiserver"
		}
		return "", fmt.Errorf("token review rejected: %s", detail)
	}
	for _, a := range audiences {
		if !slices.Contains(resp.Status.Audiences, a) {
			return "", fmt.Errorf("token review rejected: token not made for the audience %s", a)
		}
	}
	user := strings.TrimSpace(resp.Status.User.Username)
	if user == "" {
		return "", fmt.Errorf("token review returned empty username")
	}
	return user, nil
}

// notReviewed keeps the words of an error and makes it an ErrNotReviewed.
type notReviewed struct{ error }

func (e notReviewed) Unwrap() []error { return []error{ErrNotReviewed, e.error} }
