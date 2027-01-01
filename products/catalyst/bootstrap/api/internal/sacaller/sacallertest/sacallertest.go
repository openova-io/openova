// Package sacallertest is the TokenReview of the API server for the tests of
// the internal routes: a review for an audience passes only a token made for
// it, and a review without one passes only a workload's ordinary token.
package sacallertest

import (
	"slices"
	"testing"

	authnv1 "k8s.io/api/authentication/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	fakek8s "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// Ordinary is the audience of the token every Pod gets by default: the API
// server's own.
const Ordinary = "https://kubernetes.default.svc"

// Reactor answers every TokenReview as the API server does for a token of
// user made for audience. An empty user is a token the cluster refuses.
func Reactor(user, audience string) clienttesting.ReactionFunc {
	return func(action clienttesting.Action) (bool, k8sruntime.Object, error) {
		tr := action.(clienttesting.CreateAction).GetObject().(*authnv1.TokenReview).DeepCopy()
		asked := tr.Spec.Audiences
		if len(asked) == 0 {
			asked = []string{Ordinary}
		}
		switch {
		case user == "":
			tr.Status = authnv1.TokenReviewStatus{Error: "token expired"}
		case !slices.Contains(asked, audience):
			tr.Status = authnv1.TokenReviewStatus{Error: "token audiences do not match"}
		default:
			tr.Status = authnv1.TokenReviewStatus{Authenticated: true, Audiences: []string{audience},
				User: authnv1.UserInfo{Username: user}}
		}
		return true, tr, nil
	}
}

// Cluster is a cluster that answers every TokenReview with Reactor and holds
// objects.
func Cluster(user, audience string, objects ...k8sruntime.Object) kubernetes.Interface {
	client := fakek8s.NewClientset(objects...)
	client.PrependReactor("create", "tokenreviews", Reactor(user, audience))
	return client
}

// RouteTakesItsOwnToken proves the audience of one route: user's token made
// for audience is accepted, the same user's token made for another service is
// refused, and the ordinary token is still accepted for one release. call
// sends one request to the route with the given answers to its TokenReview and
// returns the status.
func RouteTakesItsOwnToken(t *testing.T, user, audience string, accepted, refused int, call func(*testing.T, clienttesting.ReactionFunc) int) {
	t.Helper()
	for _, c := range []struct {
		name, audience string
		want           int
	}{
		{"made for this route", audience, accepted},
		{"made for another service", "another-service", refused},
		{"the ordinary token, for one release", Ordinary, accepted},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := call(t, Reactor(user, c.audience)); got != c.want {
				t.Errorf("a token for %q: status %d, want %d", c.audience, got, c.want)
			}
		})
	}
}
