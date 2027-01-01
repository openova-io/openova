package notifydomain

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	authnv1 "k8s.io/api/authentication/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	fakek8s "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sacaller/sacallertest"
)

// reviewer answers every TokenReview with user, or refuses the token when user
// is "".
func reviewer(user string) func() (kubernetes.Interface, error) {
	client := fakek8s.NewClientset()
	client.PrependReactor("create", "tokenreviews", func(action clienttesting.Action) (bool, k8sruntime.Object, error) {
		out := action.(clienttesting.CreateAction).GetObject().(*authnv1.TokenReview).DeepCopy()
		out.Status = authnv1.TokenReviewStatus{Error: "token expired"}
		if user != "" {
			out.Status = authnv1.TokenReviewStatus{Authenticated: true, User: authnv1.UserInfo{Username: user}}
		}
		return true, out, nil
	})
	return func() (kubernetes.Interface, error) { return client, nil }
}

// ask gives the code and the document of one read.
func ask(t *testing.T, rt *StatusRoute, authorization string) (int, map[string]string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", authorization)
	rec := httptest.NewRecorder()
	rt.HandleStatus(rec, req)
	var doc map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	return rec.Code, doc
}

// TestStatusRouteCallers: only the setup Job of the mail server reads the status.
func TestStatusRouteCallers(t *testing.T) {
	noCluster := func() (kubernetes.Interface, error) { return nil, errors.New("no cluster") }
	for name, c := range map[string]struct {
		core          func() (kubernetes.Interface, error)
		authorization string
		code          int
		reason        string
	}{
		"no token":        {reviewer(MailSetupServiceAccount), "", 401, "missing-bearer"},
		"another scheme":  {reviewer(MailSetupServiceAccount), "Basic eA==", 401, "missing-bearer"},
		"no cluster":      {noCluster, "Bearer x", 503, "no-cluster-client"},
		"a refused token": {reviewer(""), "Bearer x", 502, "token-review-failed"},
		"another account": {reviewer("system:serviceaccount:platform:default"), "Bearer x", 403, "unauthorized-sa"},
		"the setup Job":   {reviewer(MailSetupServiceAccount), "Bearer x", 200, ""},
	} {
		t.Run(name, func(t *testing.T) {
			rt := NewStatusRoute(c.core)
			rt.Report(OwnStatus{State: OwnPublished})
			code, doc := ask(t, rt, c.authorization)
			if code != c.code || doc["error"] != c.reason || (doc["state"] != "") != (code == 200) {
				t.Errorf("%d %v, want %d %s", code, doc, c.code, c.reason)
			}
		})
	}
}

// TestTheRouteTakesItsOwnToken: a token made for another service is refused.
func TestTheRouteTakesItsOwnToken(t *testing.T) {
	sacallertest.RouteTakesItsOwnToken(t, MailSetupServiceAccount, StatusAudience, http.StatusOK, http.StatusBadGateway,
		func(t *testing.T, review clienttesting.ReactionFunc) int {
			client := fakek8s.NewClientset()
			client.PrependReactor("create", "tokenreviews", review)
			code, _ := ask(t, NewStatusRoute(func() (kubernetes.Interface, error) { return client, nil }), "Bearer x")
			return code
		})
}

// TestStatusRouteKeepsReplaced: nothing is Published before the first report, and
// a value that was replaced is still named after the next comparison.
func TestStatusRouteKeepsReplaced(t *testing.T) {
	rt := NewStatusRoute(reviewer(MailSetupServiceAccount))
	if code, doc := ask(t, rt, "Bearer x"); code != 200 || doc["state"] != "" {
		t.Errorf("before the first report: %d %v", code, doc)
	}
	rt.Report(OwnStatus{State: OwnPublished, Version: "7", Replaced: []string{"a: 1", "b: 2"}})
	if _, doc := ask(t, rt, "Bearer x"); doc["dkim"] != "" {
		t.Errorf("DKIM keys nobody reported: %v", doc)
	}
	rt.Report(OwnStatus{State: OwnWaiting, Reason: "why", DKIM: true, Version: "8"})
	if _, doc := ask(t, rt, "Bearer x"); doc["state"] != OwnWaiting || doc["reason"] != "why" || doc["dkim"] != OwnPublished ||
		doc["observedResourceVersion"] != "8" || doc["replaced"] != "a: 1\nb: 2" {
		t.Errorf("%v", doc)
	}
}
