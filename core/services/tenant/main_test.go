package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/boot"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/handlers"
)

// fakeJetStream is a NATS server that answers one JetStream request, the
// info of the Stream CATALYST_ORG. It answers "stream is offline" (err_code
// 10118), as JetStream did for the organizations Pod on hw307 (29 Nov 2026)
// while the Stream had no leader after a node restart, except that each
// back.Store(true) lets exactly one lookup see the Stream.
type fakeJetStream struct {
	ln      net.Listener
	back    atomic.Bool
	offline atomic.Int32 // "stream is offline" answers
	bound   atomic.Int32 // Stream info answers
	orders  chan string  // the asked-for consumers, unless nil; none gets an answer
}

const (
	streamInfoSubject = "$JS.API.STREAM.INFO.CATALYST_ORG"
	consumerSubject   = "$JS.API.CONSUMER."
	streamOffline     = `{"type":"io.nats.jetstream.api.v1.stream_info_response","error":{"code":503,"err_code":10118,"description":"stream is offline"}}`
	streamInfo        = `{"type":"io.nats.jetstream.api.v1.stream_info_response","config":{"name":"CATALYST_ORG","subjects":["catalyst.>"]},"created":"2026-11-29T00:00:00Z","state":{}}`
)

func newFakeJetStream(t *testing.T) *fakeJetStream {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	f := &fakeJetStream{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

// serve speaks the NATS client protocol on c: INFO, CONNECT, PING/PONG, SUB,
// PUB/HPUB and MSG. A request on any other subject gets no answer.
func (f *fakeJetStream) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	_, _ = fmt.Fprintf(c, "INFO {\"server_id\":\"fake\",\"server_name\":\"fake\",\"version\":\"2.10.22\",\"proto\":1,\"host\":\"127.0.0.1\",\"port\":%d,\"headers\":true,\"max_payload\":1048576,\"jetstream\":true}\r\n",
		f.ln.Addr().(*net.TCPAddr).Port)
	r := bufio.NewReader(c)
	subs := map[string]string{} // subscribed subject -> sid
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		op := strings.Fields(line)
		if len(op) == 0 {
			continue
		}
		switch strings.ToUpper(op[0]) {
		case "PING":
			_, _ = io.WriteString(c, "PONG\r\n")
		case "SUB":
			subs[op[1]] = op[len(op)-1]
		case "PUB", "HPUB":
			size, err := strconv.Atoi(op[len(op)-1])
			if err != nil {
				return
			}
			said := make([]byte, size+2)
			if _, err := io.ReadFull(r, said); err != nil {
				return
			}
			if f.orders != nil && strings.HasPrefix(op[1], consumerSubject) {
				f.orders <- string(said)
			}
			// PUB <subject> <reply> <size>; HPUB <subject> <reply> <hdr> <size>.
			if op[1] != streamInfoSubject || len(op) < 4 {
				continue
			}
			answer := streamOffline
			if f.back.CompareAndSwap(true, false) {
				answer = streamInfo
				f.bound.Add(1)
			} else {
				f.offline.Add(1)
			}
			reply := op[2]
			for subject, sid := range subs {
				if subject == reply || (strings.HasSuffix(subject, "*") && strings.HasPrefix(reply, strings.TrimSuffix(subject, "*"))) {
					_, _ = fmt.Fprintf(c, "MSG %s %s %d\r\n%s\r\n", reply, sid, len(answer), answer)
					break
				}
			}
		}
	}
}

// The organizations Pod is created while the Organization stream is away,
// and the stream goes away again between the two binds. start must serve at
// once, answer the readiness probe 503 while either bind waits (not 200, and
// not a refused or hung connection), wait instead of exiting, and answer 200
// once both subscribers are bound. This fails if start's order is changed:
// the server started after the binds (the probe hangs), ready set before or
// between them (200 while a bind waits), or either bind made with one
// attempt (NewMultiSubscriber: start returns the offline error).
func TestStartIsNotReadyWhileTheStreamIsAwayAndReadyOnceBound(t *testing.T) {
	js := newFakeJetStream(t)
	nc, err := events.ConnectNATS("nats://" + js.ln.Addr().String())
	if err != nil {
		t.Fatalf("connect to the fake JetStream: %v", err)
	}
	t.Cleanup(nc.Close)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gate := &boot.Gate{}
	srv := &http.Server{Handler: gate, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	var ready atomic.Bool
	type result struct {
		s   *startup
		err error
	}
	done := make(chan result, 1)
	w := events.BindWait{First: 5 * time.Millisecond, Longest: 5 * time.Millisecond, Budget: time.Minute}
	go func() {
		s, err := start(gate, routes(&handlers.Handler{}, nil, nil, "*", &ready), &ready, nc, w)
		done <- result{s, err}
	}()

	probe := &http.Client{Timeout: 2 * time.Second}
	healthz := "http://" + ln.Addr().String() + "/healthz"
	notReadyWhileWaiting := func(bound int32) {
		t.Helper()
		// Three more offline answers: the bind is retrying, not done.
		want := js.offline.Load() + 3
		for deadline := time.Now().Add(10 * time.Second); js.offline.Load() < want; time.Sleep(5 * time.Millisecond) {
			select {
			case r := <-done:
				t.Fatalf("with %d of 2 subscribers bound, start returned while the stream was away (err %v): it must wait", bound, r.err)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("with %d of 2 subscribers bound, the stream was not asked again in 10s: the bind must retry", bound)
			}
		}
		if n := js.bound.Load(); n != bound {
			t.Fatalf("the stream was bound %d times, want %d", n, bound)
		}
		resp, err := probe.Get(healthz)
		if err != nil {
			t.Fatalf("with %d of 2 subscribers bound, /healthz did not answer (%v): the server must serve before the binds", bound, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("with %d of 2 subscribers bound, /healthz answered %d, want 503: the Pod must not be Ready until both are bound", bound, resp.StatusCode)
		}
	}

	notReadyWhileWaiting(0)
	js.back.Store(true) // the provision-events subscriber binds
	notReadyWhileWaiting(1)
	js.back.Store(true) // the members-cleanup subscriber binds
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("start with the stream back: %v", r.err)
		}
		t.Cleanup(func() {
			r.s.prov.Close()
			r.s.members.Close()
		})
	case <-time.After(10 * time.Second):
		t.Fatal("start did not return in 10s once the stream was back")
	}
	if n := js.bound.Load(); n != 2 {
		t.Fatalf("the stream was bound %d times, want 2 (provision-events and members-cleanup)", n)
	}
	resp, err := probe.Get(healthz)
	if err != nil {
		t.Fatalf("once both are bound /healthz did not answer: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != "ok" {
		t.Fatalf("once both are bound /healthz answered %d %q, want 200 ok", resp.StatusCode, body)
	}
}
