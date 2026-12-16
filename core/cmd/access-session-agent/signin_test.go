package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/openova-io/openova/core/cmd/access-session-agent/internal/webfill"
)

// The two values of the sign-in in the tests, as the credential files hold
// them (each with one ending newline).
const (
	fillName   = "jane.roe"
	fillSecond = `q'7"<x>`
)

// newFillWorld is newKindWorld for a session of kind web whose target has a
// sign-in: the configuration names the selectors, the two credential files
// and the launcher's socket, and the credential folder holds the two values.
func newFillWorld(t *testing.T) *world {
	t.Helper()
	w := newKindWorld(t, "web")
	path := filepath.Join(w.dir, "config.json")
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["fill"] = map[string]string{"usernameSelector": `input[name="u"]`, "passwordSelector": "#p", "submitSelector": "button[type=submit]",
		"successSelector": "#ok", "usernameFile": "web-username", "passwordFile": "web-password", "socket": "/run/browser/fill/fill.sock"}
	if b, err = json.Marshal(cfg); err != nil {
		t.Fatal(err)
	}
	w.write(t, path, string(b))
	w.write(t, filepath.Join(w.creds, "web-username"), fillName+"\n")
	w.write(t, filepath.Join(w.creds, "web-password"), fillSecond+"\n")
	return w
}

// fakeFill plays webfill.Run: it sends the sign-in it is asked for on got and
// returns what the test sends on result.
type fakeFill struct {
	got    chan webfill.Fill
	result chan error
}

func newFakeFill() *fakeFill {
	return &fakeFill{got: make(chan webfill.Fill, 1), result: make(chan error, 1)}
}

func (f *fakeFill) run(_ context.Context, x webfill.Fill) error {
	f.got <- x
	return <-f.result
}

// tunnelStatus opens the tunnel and returns the status of a refusal, or 101
// for a tunnel that opened.
func tunnelStatus(t *testing.T, addr string) int {
	t.Helper()
	ws, resp, err := websocket.DefaultDialer.Dial("ws://"+addr+"/tunnel?width=1024&height=768&dpi=96&timezone=UTC",
		http.Header{"X-Access-Session-UID": {uid}})
	if err == nil {
		_ = ws.Close()
		return http.StatusSwitchingProtocols
	}
	if resp == nil {
		t.Fatalf("the tunnel failed without an answer: %v", err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// TestWebSignInReadyOnlyAfterTheFill: a session of kind web whose target has a
// sign-in starts the fill once the display answers and guacd accepts, with the
// configuration's selectors and socket and the two values the credential files
// hold. While the fill runs, it posts nothing and refuses the tunnel with 503,
// so guacd never attaches to the display; once the fill ended and the display
// answers again it posts ready, and the tunnel opens.
func TestWebSignInReadyOnlyAfterTheFill(t *testing.T) {
	w := newFillWorld(t)
	s := newScreen(t, rfb)
	f := newFakeFill()
	ln, code := w.runWith(t, context.Background(), func(o *options) { o.display, o.start, o.fill = s.ln.Addr().String(), bound, f.run })
	k := w.clock
	k.next(t, bound)
	k.next(t, greetingWait)
	got := <-f.got
	want := []string{"/run/browser/fill/fill.sock", `input[name="u"]`, "#p", "button[type=submit]", "#ok", fillName, fillSecond}
	if have := []string{got.Socket, got.UsernameSelector, got.PasswordSelector, got.SubmitSelector, got.SuccessSelector, got.Username, got.Password}; !slices.Equal(have, want) || got.After == nil {
		t.Fatalf("the fill got %q (clock set %t), want %q and the agent's clock", have, got.After != nil, want)
	}
	if calls := w.seen(); len(calls) != 0 {
		t.Fatalf("during the fill the agent called %+v; want nothing", calls)
	}
	if status := tunnelStatus(t, ln.Addr().String()); status != http.StatusServiceUnavailable {
		t.Fatalf("a tunnel during the fill got %d, want 503", status)
	}
	select {
	case c := <-w.connects:
		t.Fatalf("guacd was asked to connect during the fill: %q", c)
	default:
	}
	f.result <- nil
	k.next(t, greetingWait) // the display is asked again after the fill
	w.session(t, ln)
	if c := exitCode(t, code); c != 0 {
		t.Fatalf("exit code %d", c)
	}
	calls := w.seen()
	if len(calls) != 2 || calls[0].path != "/internal/v1/sessions/"+uid+"/ready" || calls[1].body != `{"reason":"user"}` {
		t.Fatalf("the calls are %+v, want ready, then closed with reason user", calls)
	}
}

// TestProductionFillsOverTheLauncher: the agent's main fills the sign-in with
// webfill.Run, on the real clock, and reads the values from the credential
// folder the session pod mounts.
func TestProductionFillsOverTheLauncher(t *testing.T) {
	o := production(nil, nil)
	if o.fill == nil || reflect.ValueOf(o.fill).Pointer() != reflect.ValueOf(webfill.Run).Pointer() {
		t.Fatal("the agent's main does not fill the sign-in with webfill.Run")
	}
	if o.creds != "/var/run/secrets/openova" || o.display != "127.0.0.1:5900" || o.after == nil {
		t.Fatalf("the agent's main reads credentials from %q and asks the display at %q", o.creds, o.display)
	}
}

// TestWebSignInFailureEndsTheSession: a fill that fails, a value the agent
// cannot read, and a display that no longer answers after the fill each end
// the session with the reason sign-in-failed, and it never posts ready.
func TestWebSignInFailureEndsTheSession(t *testing.T) {
	for _, n := range []string{"fill", "value", "display"} {
		t.Run(n, func(t *testing.T) {
			w := newFillWorld(t)
			if n == "value" {
				if err := os.Remove(filepath.Join(w.creds, "web-password")); err != nil {
					t.Fatal(err)
				}
			}
			s := newScreen(t, rfb)
			f := newFakeFill()
			_, code := w.runWith(t, context.Background(), func(o *options) { o.display, o.start, o.fill = s.ln.Addr().String(), bound, f.run })
			k := w.clock
			k.next(t, bound)
			k.next(t, greetingWait)
			switch n {
			case "fill":
				<-f.got
				f.result <- errors.New("the page did not show that the sign-in succeeded")
			case "display":
				<-f.got
				s.say.Store("")
				f.result <- nil
			}
			if c := exitCode(t, code); c != 0 {
				t.Fatalf("exit code %d", c)
			}
			if calls := w.seen(); len(calls) != 1 || calls[0].body != `{"reason":"sign-in-failed"}` {
				t.Fatalf("the calls are %+v, want closed with reason sign-in-failed only", calls)
			}
			if n == "value" && len(f.got) != 0 {
				t.Fatal("the fill ran without its values")
			}
		})
	}
}
