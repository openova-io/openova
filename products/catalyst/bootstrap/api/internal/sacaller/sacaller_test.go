package sacaller

import (
	"context"
	"errors"
	"strings"
	"testing"

	dto "github.com/prometheus/client_model/go"
	authnv1 "k8s.io/api/authentication/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	fakek8s "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sacaller/sacallertest"
)

// answers returns a fake cluster whose TokenReview answers with status, or
// fails with err when err is not nil. seen receives the token reviewed.
func answers(status authnv1.TokenReviewStatus, err error, seen *string) *fakek8s.Clientset {
	client := fakek8s.NewSimpleClientset()
	client.PrependReactor("create", "tokenreviews", func(action clienttesting.Action) (bool, k8sruntime.Object, error) {
		tr := action.(clienttesting.CreateAction).GetObject().(*authnv1.TokenReview)
		*seen = tr.Spec.Token
		if err != nil {
			return true, nil, err
		}
		out := tr.DeepCopy()
		out.Status = status
		return true, out, nil
	})
	return client
}

// TestValidateReturnsTheReviewedUser: the token goes to the review
// unchanged and the user name the review resolved comes back.
func TestValidateReturnsTheReviewedUser(t *testing.T) {
	var seen string
	core := answers(authnv1.TokenReviewStatus{Authenticated: true, Audiences: []string{"this-route"},
		User: authnv1.UserInfo{Username: " system:serviceaccount:ops:ops-records "}}, nil, &seen)
	user, err := Validate(context.Background(), core, "this-route", "projected-token")
	if err != nil || user != "system:serviceaccount:ops:ops-records" {
		t.Fatalf("Validate = %q, %v", user, err)
	}
	if seen != "projected-token" {
		t.Fatalf("the review saw the token %q", seen)
	}
}

// TestValidateRefuses: every way a token is not accepted is an error, and
// no error ever names the token.
func TestValidateRefuses(t *testing.T) {
	var seen string
	cases := []struct {
		name   string
		core   *fakek8s.Clientset
		bearer string
		want   string
	}{
		{"no bearer", answers(authnv1.TokenReviewStatus{Authenticated: true}, nil, &seen), "", "empty bearer token"},
		{"the review fails", answers(authnv1.TokenReviewStatus{}, errors.New("connection refused"), &seen), "secret-token", "token review API call failed: connection refused"},
		{"not authenticated", answers(authnv1.TokenReviewStatus{Error: "token expired"}, nil, &seen), "secret-token", "token review rejected: token expired"},
		{"not authenticated, no reason", answers(authnv1.TokenReviewStatus{}, nil, &seen), "secret-token", "token review rejected: token not authenticated by apiserver"},
		{"no user name", answers(authnv1.TokenReviewStatus{Authenticated: true, Audiences: []string{"this-route"}}, nil, &seen), "secret-token", "token review returned empty username"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			user, err := Validate(context.Background(), c.core, "this-route", c.bearer)
			if err == nil || user != "" {
				t.Fatalf("Validate = %q, %v; want an error", user, err)
			}
			if !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "secret-token") {
				t.Fatalf("error %q, want %q and never the token", err, c.want)
			}
		})
	}
	if _, err := Validate(context.Background(), nil, "this-route", "secret-token"); err == nil || err.Error() != "no cluster client to review the token with" {
		t.Fatalf("no cluster client: %v", err)
	}
}

// TestValidateForAcceptsOnlyItsAudience: the review is asked for the audience,
// only an answer that names it is accepted, and an error tells a refused token
// from a review that did not happen.
func TestValidateForAcceptsOnlyItsAudience(t *testing.T) {
	const want = "system:serviceaccount:ops:ops-records"
	ok := authnv1.TokenReviewStatus{Authenticated: true, User: authnv1.UserInfo{Username: want}}
	with := func(audiences ...string) authnv1.TokenReviewStatus {
		s := ok
		s.Audiences = audiences
		return s
	}
	for name, c := range map[string]struct {
		status      authnv1.TokenReviewStatus
		err         error
		audience    string
		user        string
		notReviewed bool
	}{
		"its audience":      {status: with("other", "door:shop"), audience: "door:shop", user: want},
		"another audience":  {status: with("door:blog"), audience: "door:shop"},
		"no audience named": {status: ok, audience: "door:shop"},
		"no audience asked": {status: with(""), audience: ""},
		"not authenticated": {status: authnv1.TokenReviewStatus{Audiences: []string{"door:shop"}}, audience: "door:shop"},
		"the review fails":  {err: errors.New("down"), audience: "door:shop", notReviewed: true},
	} {
		t.Run(name, func(t *testing.T) {
			var seen string
			core := answers(c.status, c.err, &seen)
			user, err := ValidateFor(context.Background(), core, "projected-token", c.audience)
			if user != c.user || (err == nil) != (c.user != "") || errors.Is(err, ErrNotReviewed) != c.notReviewed {
				t.Fatalf("ValidateFor = %q, %v", user, err)
			}
			for _, a := range core.Actions() {
				got := a.(clienttesting.CreateAction).GetObject().(*authnv1.TokenReview).Spec.Audiences
				if len(got) != 1 || got[0] != c.audience {
					t.Fatalf("the review was asked for %v", got)
				}
			}
		})
	}
	if _, err := ValidateFor(context.Background(), nil, "projected-token", "door:shop"); !errors.Is(err, ErrNotReviewed) {
		t.Fatalf("no cluster client: %v", err)
	}
}

// ordinaryCount reads how many ordinary tokens were counted for audience.
func ordinaryCount(t *testing.T, audience string) float64 {
	t.Helper()
	var m dto.Metric
	if err := ordinaryTokens.WithLabelValues(audience).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

// TestValidateAudience: a token made for the route passes and is not counted,
// one made for another service is refused, and the ordinary token passes and is
// counted for the route.
func TestValidateAudience(t *testing.T) {
	const user = "system:serviceaccount:ops:ops-records"
	for _, c := range []struct {
		name, madeFor string
		accepted      bool
		counted       float64
	}{
		{"made for the route", "count-route", true, 0},
		{"made for another service", "another-service", false, 0},
		{"the ordinary token", sacallertest.Ordinary, true, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := ordinaryCount(t, "count-route")
			got, err := Validate(context.Background(), sacallertest.Cluster(user, c.madeFor), "count-route", "projected-token")
			if c.accepted != (err == nil) || c.accepted != (got == user) {
				t.Fatalf("Validate = %q, %v; accepted want %v", got, err, c.accepted)
			}
			if !c.accepted && !errors.Is(err, ErrRejected) {
				t.Fatalf("the refusal %v is not ErrRejected", err)
			}
			if n := ordinaryCount(t, "count-route") - before; n != c.counted {
				t.Fatalf("counted %v ordinary tokens, want %v", n, c.counted)
			}
		})
	}
	if _, err := Validate(context.Background(), sacallertest.Cluster(user, "count-route"), "", "projected-token"); err == nil {
		t.Fatal("a route that names no audience accepted a token")
	}
}
