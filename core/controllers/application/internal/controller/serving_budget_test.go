package controller

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/serving"
)

// A region that needs longer than one short client limit for its answer, because
// a probe over there is slow, is waited for: its verdict is the answer.
func TestAskPeerServing_ASlowAnswerIsWaitedFor(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(3500 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte(`{"region":"` + testRegionB + `","status":"True","reason":"Serving","message":"answered HTTP 200"}`))
	}))
	defer srv.Close()
	r := peerPrimaryApp(t, srv.URL)
	reconcileFromCluster(t, r, "acme", "obs")
	c := d7Cond(t, d7AppConds(t, readApp(t, r, "acme", "obs")), "Serving")
	if c["status"] != "True" || c["reason"] != serving.ReasonServing {
		t.Fatalf("Serving = %v, want the slow region's True/%s", c, serving.ReasonServing)
	}
}

// The connection has its own short limit: a region that takes no connection is
// known long before the time of a whole answer is over.
func TestPeerServingHTTP_TheConnectionHasItsOwnShortLimit(t *testing.T) {
	t.Parallel()
	held := &net.Dialer{Timeout: serving.AskConnectTimeout,
		Resolver: &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}}
	start := time.Now()
	resp, err := newPeerServingHTTP(held).Get("http://peer.region.example:8082/v1/serving")
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("a connection that never stands gave an answer")
	}
	if took := time.Since(start); took > serving.AskConnectTimeout+2*time.Second {
		t.Fatalf("known after %s, want about %s", took, serving.AskConnectTimeout)
	}
	if peerServingHTTP.Timeout <= serving.AnswerBudget {
		t.Fatalf("the client waits %s, the other side may take %s", peerServingHTTP.Timeout, serving.AnswerBudget)
	}
}

// The short limit of the connection holds for every question only when every
// question makes its own connection: a kept one to a region that went down
// would cost the time of a whole answer.
func TestPeerServingHTTP_EveryQuestionMakesItsOwnConnection(t *testing.T) {
	t.Parallel()
	var opened atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("{}"))
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			opened.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	for range 2 {
		resp, err := peerServingHTTP.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	if n := opened.Load(); n != 2 {
		t.Fatalf("%d connections for 2 questions, want 2", n)
	}
}
