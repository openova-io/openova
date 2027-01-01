package handlers

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	noPods    = `{"items":[]}`
	readyPods = `{"items":[{"metadata":{"name":"wordpress-tenant-0","labels":{"app.kubernetes.io/name":"bp-wordpress-tenant","app.kubernetes.io/instance":"wordpress-tenant-rtz-a"}},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}}]}`
	preparing = `{"status":{"conditions":[{"type":"Ready","reason":"PreparingSignIn"}]}}`
	installs  = `{"status":{"conditions":[{"type":"Ready","reason":"Progressing"}]}}`
)

// cluster answers the two reads of a wait: the pods, and the Application.
type cluster struct{ pods, app atomic.Value }

func newCluster(app string) *cluster {
	c := &cluster{}
	c.pods.Store(noPods)
	c.app.Store(app)
	return c
}

func (c *cluster) get(path string) ([]byte, error) {
	if strings.HasSuffix(path, "/pods") {
		return []byte(c.pods.Load().(string)), nil
	}
	if path != "/apis/apps.openova.io/v1/namespaces/acme/applications/wordpress-tenant" {
		return nil, errors.New("unexpected read " + path)
	}
	return []byte(c.app.Load().(string)), nil
}

// The step says what the app waits for, the time spent on the sign-in is no
// time of the app's own install, and the step goes on by itself.
func TestAppWait_SaysThatSignInIsPreparedAndGoesOnByItself(t *testing.T) {
	c := newCluster(preparing)
	said := make(chan string, 64)
	const ready = 300 * time.Millisecond
	done := make(chan error, 1)
	go func() {
		done <- appWait{get: c.get, say: func(s string) { said <- s }, ready: ready, signIn: time.Minute, pollEvery: 5 * time.Millisecond}.
			run(context.Background(), "acme", "wordpress")
	}()
	time.Sleep(2 * ready) // longer than the app itself is given
	select {
	case err := <-done:
		t.Fatalf("the wait ended while sign-in was prepared: %v", err)
	default:
	}
	c.app.Store(installs)
	time.Sleep(ready / 6)
	c.pods.Store(readyPods)
	if err := <-done; err != nil {
		t.Fatalf("the app is ready and the wait failed: %v", err)
	}
	close(said)
	var words []string
	for s := range said {
		words = append(words, s)
	}
	// Said again while it lasts (the order must not look abandoned), then cleared.
	if len(words) < 3 || words[len(words)-1] != "" {
		t.Fatalf("said %q; want the sentence more than once, then nothing", words)
	}
	for _, s := range words[:len(words)-1] {
		if s != preparingSignInSentence {
			t.Fatalf("said %q", s)
		}
	}
}

func TestAppWait_EndsWithAPlainSentence(t *testing.T) {
	c := newCluster(preparing)
	w := appWait{get: c.get, ready: 10 * time.Millisecond, signIn: 40 * time.Millisecond, pollEvery: time.Millisecond}
	err := w.run(context.Background(), "acme", "wordpress")
	if err == nil || !strings.Contains(err.Error(), "the sign-in of your Organization was not ready") || !strings.Contains(err.Error(), "installs by itself") {
		t.Errorf("a sign-in that never comes: %v", err)
	}
	c.app.Store(installs)
	if err := w.run(context.Background(), "acme", "wordpress"); err == nil || !strings.Contains(err.Error(), "wordpress not ready") {
		t.Errorf("an app that never comes: %v", err)
	}
}

// A healthy wait refreshes the order often enough for the reaper (#3898).
func TestSignInWaitRefreshesTheOrder(t *testing.T) {
	if appReadyTimeout > longestHealthyStep || appReadyTimeout/2 >= staleProvisionTimeout {
		t.Fatalf("app %s, longest silent wait %s, stale after %s", appReadyTimeout, longestHealthyStep, staleProvisionTimeout)
	}
}

// The reason word is written in one module and read in another, and the
// service may read the Application only when its role says so.
func TestTheReasonAndTheRightToReadIt(t *testing.T) {
	for file, want := range map[string]string{
		"../../../controllers/application/internal/controller/application_controller.go": `ReasonPreparingSignIn = "` + reasonPreparingSignIn + `"`,
		"../../../../products/catalyst/chart/templates/org-services/provisioning.yaml":   "  - apiGroups: [\"apps.openova.io\"]\n    resources: [\"applications\"]\n    verbs: [\"get\"]\n",
	} {
		b, err := os.ReadFile(file) // #nosec G304 -- the two files named above
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(string(b), want); n != 1 {
			t.Errorf("%s holds %q %d times, want once", file, want, n)
		}
	}
	if app, ok := applicationOf("wordpress"); !ok || app != "wordpress-tenant" {
		t.Errorf("the Application of wordpress is %q %v", app, ok)
	}
}
