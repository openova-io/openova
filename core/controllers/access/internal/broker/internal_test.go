package broker

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

const uid = "5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11"

// TestInternal_Routes: who may report, and what a report must hold. The
// session's pod is 10.0.0.7; its status holds that address, or none (""),
// and names the pod, or not (podRef false).
func TestInternal_Routes(t *testing.T) {
	s := runtime.NewScheme()
	_, _ = clientgoscheme.AddToScheme(s), accessv1.AddToScheme(s)
	ready, closed, other := "/internal/v1/sessions/"+uid+"/ready", "/internal/v1/sessions/"+uid+"/closed", "10.0.0.8"
	for _, c := range []struct {
		name, method, path, from, body, podIP string
		podRef, apply                         bool
		code                                  int
		errCode                               string
	}{
		{"ready from the session's pod", "POST", ready, "10.0.0.7", `{"credentialID": "1a:2b"}`, "10.0.0.7", true, true, 204, ""},
		{"closed from the session's pod", "POST", closed, "10.0.0.7", `{"reason": "user"}`, "10.0.0.7", true, true, 204, ""},
		{"ready from the pod before the status holds its address", "POST", ready, "10.0.0.7", `{"credentialID": "1a:2b"}`, "", true, true, 204, ""},
		{"ready from another address, X-Forwarded-For naming the pod", "POST", ready, other, `{"credentialID": "1a:2b"}`, "10.0.0.7", true, false, 403, "address-mismatch"},
		{"ready before the session names its pod", "POST", ready, "10.0.0.7", `{"credentialID": "1a:2b"}`, "", false, false, 503, "not-started"},
		{"ready the reconciler does not write in time", "POST", ready, "10.0.0.7", `{"credentialID": "1a:2b"}`, "10.0.0.7", true, false, 503, "not-applied"},
		{"an unknown session", "POST", "/internal/v1/sessions/0b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11/ready", "10.0.0.7", `{"credentialID": "x"}`, "10.0.0.7", true, false, 404, "not-found"},
		{"ready without a credential", "POST", ready, "10.0.0.7", `{"credentialID": ""}`, "10.0.0.7", true, false, 400, "bad-body"},
		{"ready with a reason", "POST", ready, "10.0.0.7", `{"credentialID": "x", "reason": "user"}`, "10.0.0.7", true, false, 400, "bad-body"},
		{"closed with no end reason", "POST", closed, "10.0.0.7", `{"reason": "because"}`, "10.0.0.7", true, false, 400, "bad-body"},
		{"an unknown field", "POST", closed, "10.0.0.7", `{"reason": "user", "x": 1}`, "10.0.0.7", true, false, 400, "bad-body"},
		{"ready with the mount's token accessor", "POST", ready, "10.0.0.7", `{"credentialID": "1a:2b", "tokenAccessor": "Xy7.ab-3"}`, "10.0.0.7", true, true, 204, ""},
		{"closed with the mount's token accessor", "POST", closed, "10.0.0.7", `{"reason": "user", "tokenAccessor": "Xy7.ab-3"}`, "10.0.0.7", true, true, 204, ""},
		{"a token accessor that is not one", "POST", ready, "10.0.0.7", `{"credentialID": "1a:2b", "tokenAccessor": "../x"}`, "10.0.0.7", true, false, 400, "bad-body"},
		{"an empty token accessor", "POST", closed, "10.0.0.7", `{"reason": "user", "tokenAccessor": ""}`, "10.0.0.7", true, false, 400, "bad-body"},
		{"closed with what was recorded", "POST", closed, "10.0.0.7", `{"reason": "user", "streams": [{"name": "typescript-0", "chunks": 2, "bytes": 11, "chain": "` + c2Hex + `"}]}`, "10.0.0.7", true, true, 204, ""},
		{"closed with nothing recorded", "POST", closed, "10.0.0.7", `{"reason": "user", "streams": []}`, "10.0.0.7", true, true, 204, ""},
		{"closed with a stream of no kind", "POST", closed, "10.0.0.7", `{"reason": "user", "streams": [{"name": "audio-0", "chunks": 2, "bytes": 11, "chain": "` + c2Hex + `"}]}`, "10.0.0.7", true, false, 400, "bad-body"},
		{"closed with a chain that is none", "POST", closed, "10.0.0.7", `{"reason": "user", "streams": [{"name": "typescript-0", "chunks": 2, "bytes": 11, "chain": "a5df"}]}`, "10.0.0.7", true, false, 400, "bad-body"},
		{"closed with a stream of no chunk", "POST", closed, "10.0.0.7", `{"reason": "user", "streams": [{"name": "typescript-0", "chunks": 0, "bytes": 11, "chain": "` + c2Hex + `"}]}`, "10.0.0.7", true, false, 400, "bad-body"},
		{"closed with a stream named twice", "POST", closed, "10.0.0.7", `{"reason": "user", "streams": [{"name": "typescript-0", "chunks": 2, "bytes": 11, "chain": "` + c2Hex + `"}, {"name": "typescript-0", "chunks": 2, "bytes": 11, "chain": "` + c2Hex + `"}]}`, "10.0.0.7", true, false, 400, "bad-body"},
		{"closed with the controller's own mark", "POST", closed, "10.0.0.7", `{"reason": "user", "streams": [{"name": "typescript-0", "chunks": 2, "bytes": 11, "chain": "` + c2Hex + `", "unanswered": true}]}`, "10.0.0.7", true, false, 400, "bad-body"},
		{"ready with what was recorded", "POST", ready, "10.0.0.7", `{"credentialID": "1a:2b", "streams": []}`, "10.0.0.7", true, false, 400, "bad-body"},
		{"GET", "GET", ready, "10.0.0.7", ``, "10.0.0.7", true, false, 405, "method-not-allowed"},
		{"another route", "POST", "/internal/v1/sessions/" + uid + "/chunks", "10.0.0.7", `{}`, "10.0.0.7", true, false, 404, "not-found"},
	} {
		sess := &accessv1.AccessSession{ObjectMeta: metav1.ObjectMeta{Name: "s-1", Namespace: "acme", UID: uid}, Status: accessv1.AccessSessionStatus{PodIP: c.podIP}}
		if c.podRef {
			sess.Status.PodRef = &accessv1.PodRef{Namespace: "guacamole", Name: "access-s-1"}
		}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "access-s-1", Namespace: "guacamole", Labels: map[string]string{"access.openova.io/session-uid": uid}},
			Status: corev1.PodStatus{PodIP: "10.0.0.7"}}
		h := &Internal{Reader: fake.NewClientBuilder().WithScheme(s).WithObjects(sess, pod).Build(), Signals: NewSignals(), Wait: 200 * time.Millisecond}
		req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		req.RemoteAddr = c.from + ":40000"
		req.Header.Set("X-Forwarded-For", "10.0.0.7")
		rec, done := httptest.NewRecorder(), make(chan struct{})
		go func() { h.ServeHTTP(rec, req); close(done) }()
		var seen Signal
		if c.apply { // the reconciler's part: read the report, write it, say so
			ev := <-h.Signals.Wake
			seen = h.Signals.Get(ev.Object.GetUID())
			h.Signals.Applied(ev.Object.GetUID(), seen, false)
		}
		<-done
		if rec.Code != c.code || (c.errCode != "" && !strings.Contains(rec.Body.String(), `"error":"`+c.errCode+`"`)) {
			t.Errorf("%s: %d %s; want %d %s", c.name, rec.Code, strings.TrimSpace(rec.Body.String()), c.code, c.errCode)
		}
		if c.apply && (!seen.Ready || seen.CredentialID != "1a:2b") && (!seen.Closed || seen.Reason != "user") {
			t.Errorf("%s: the reconciler saw %+v", c.name, seen)
		}
		if want := map[bool]string{true: "Xy7.ab-3"}[strings.Contains(c.body, "tokenAccessor")]; c.apply && seen.TokenAccessor != want {
			t.Errorf("%s: the reconciler saw the token accessor %q; want %q", c.name, seen.TokenAccessor, want)
		}
		// A report without the field states nothing; an empty one states that nothing was recorded.
		if stated := strings.Contains(c.body, "streams"); c.apply && stated != (seen.Recorded != nil) {
			t.Errorf("%s: the reconciler saw the recorded streams %+v", c.name, seen.Recorded)
		}
		if strings.Contains(c.body, c2Hex) && c.apply && (len(*seen.Recorded) != 1 ||
			(*seen.Recorded)[0] != (accessv1.RecordingStream{Name: "typescript-0", Chunks: 2, Bytes: 11, Chain: c2Hex})) {
			t.Errorf("%s: the reconciler saw %+v", c.name, *seen.Recorded)
		}
	}
}

// TestSignals_AppliedReleasesOnlyWhatWasSeen: a report newer than what the
// reconciler wrote keeps its caller waiting.
func TestSignals_AppliedReleasesOnlyWhatWasSeen(t *testing.T) {
	x, s := NewSignals(), &accessv1.AccessSession{ObjectMeta: metav1.ObjectMeta{UID: uid}}
	first := x.Post(s, func(g *Signal) { g.Ready, g.CredentialID = true, "a" })
	seen := x.Get(uid)
	second := x.Post(s, func(g *Signal) { g.Closed, g.Reason = true, "user" })
	x.Applied(uid, seen, false)
	select {
	case <-first:
		t.Fatal("a report was answered although a newer one was not written")
	default:
	}
	x.Applied(uid, x.Get(uid), true)
	<-first
	<-second
	if x.Get(uid) != (Signal{}) {
		t.Fatal("the entry of a final session was kept")
	}
}
