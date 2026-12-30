// Package webfill is the agent's side of the sign-in fill of a web session
// (ACC-212). It connects once to the launcher's socket, which carries the
// browser's DevTools protocol pipe, finds the form of the page the browser
// shows by the target's selectors, sets the two values read from the agent's
// credential files, submits it and waits for the sign-in to succeed: the
// success selector appears or, when the target names none, the password field
// is gone. It then sends Launcher.close and returns once the launcher answered
// that the pipe is closed. It navigates nowhere and logs nothing.
//
// Selectors and values reach the page as DATA, the arguments of one constant
// function (Runtime.callFunctionOn), never spliced into script text.
package webfill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/openova-io/openova/core/cmd/access-session-agent/internal/config"
	"github.com/openova-io/openova/core/cmd/access-session-agent/internal/launcher"
)

const (
	// Bound is the longest time from Run's start to the sign-in's success.
	Bound = 90 * time.Second
	// CloseBound is the longest wait for the launcher's answer to
	// Launcher.close; the launcher decides by 26 s at the latest.
	CloseBound = 30 * time.Second
	// MaxValue is the longest value, in characters, the fill hands to a page.
	MaxValue = 1024
	// poll is the time between two looks at the browser or the page.
	poll = 500 * time.Millisecond
	// writeWait bounds one write to the launcher.
	writeWait = 10 * time.Second
	// callFunction is the one method that carries the values.
	callFunction = "Runtime.callFunctionOn"
)

// fillPage is called on the page's document with the arguments (username
// selector, password selector, submit selector, username, password). It
// answers "wait" while the document loads or a field is missing, else it sets
// the two values as a person typing would (the value setter of the field's
// prototype, then input and change), clicks the submit field and answers
// "sent".
const fillPage = `function (user, pass, submit, userValue, passValue) {
  if (this.readyState === "loading") return "wait";
  const u = this.querySelector(user), p = this.querySelector(pass), s = this.querySelector(submit);
  if (u === null || p === null || s === null) return "wait";
  const set = function (field, value) {
    const d = Object.getOwnPropertyDescriptor(Object.getPrototypeOf(field), "value");
    if (d && d.set) { d.set.call(field, value); } else { field.value = value; }
    field.dispatchEvent(new Event("input", { bubbles: true }));
    field.dispatchEvent(new Event("change", { bubbles: true }));
  };
  set(u, userValue);
  set(p, passValue);
  s.click();
  return "sent";
}`

// signedIn is called on the page's document with the arguments (password
// selector, success selector). It answers true once the document is complete
// and the success selector matches or, when it is "", the password field is
// gone.
const signedIn = `function (pass, success) {
  if (this.readyState !== "complete") return false;
  if (success !== "") return this.querySelector(success) !== null;
  return this.querySelector(pass) === null;
}`

// errGone is the failure when the launcher closed the socket: the browser
// ended, or the launcher's own bound passed.
var errGone = errors.New("the launcher closed the socket")

// Fill is one sign-in.
type Fill struct {
	// Socket is the launcher's socket as the agent mounts it.
	Socket string
	// The selectors of the target's form; SuccessSelector may be "".
	UsernameSelector, PasswordSelector, SubmitSelector, SuccessSelector string
	// The two values, read by Value.
	Username, Password string
	// After is the clock: time.After when nil, a fake in tests.
	After func(time.Duration) <-chan time.Time
}

// Value reads one value of the sign-in from the credential file at path: its
// text without one ending newline, of 1 to MaxValue characters and no control
// character. An error names the file, never the value.
func Value(path string) (string, error) {
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("read the sign-in value %s: %w", filepath.Base(path), err)
	}
	v := strings.TrimSuffix(string(b), "\n")
	if why := config.Text(v, MaxValue); why != "" {
		return "", fmt.Errorf("the sign-in value %s %s", filepath.Base(path), why)
	}
	return v, nil
}

// Run fills the sign-in over the launcher's socket and has the launcher close
// the pipe. It returns nil only when the sign-in succeeded and the launcher
// answered that the pipe is closed. An error names the step and never holds a
// value.
func Run(ctx context.Context, f Fill) error {
	after := f.After
	if after == nil {
		after = time.After
	}
	fill, cancel, late := bounded(ctx, after, Bound)
	defer cancel()
	c, err := dial(fill, f.Socket, after)
	if err == nil {
		defer c.close()
		err = c.signIn(fill, f, after)
	}
	if err != nil {
		if late() {
			return fmt.Errorf("the sign-in did not complete within %s: %w", Bound, err)
		}
		return err
	}
	shut, cancelShut, lateShut := bounded(ctx, after, CloseBound)
	defer cancelShut()
	var res struct {
		Closed bool `json:"closed"`
	}
	err = c.call(shut, "", launcher.Close, nil, &res)
	var r *refused
	switch {
	case err != nil && lateShut():
		return fmt.Errorf("the launcher did not answer %s within %s", launcher.Close, CloseBound)
	case errors.As(err, &r):
		return fmt.Errorf("the launcher did not close the pipe: %s", r.msg)
	case err != nil:
		return fmt.Errorf("%s: %w", launcher.Close, err)
	case !res.Closed:
		return fmt.Errorf("the launcher answered %s without closing the pipe", launcher.Close)
	}
	return nil
}

// bounded is ctx cancelled once d passed on the clock; late reports whether
// that is why it ended.
func bounded(ctx context.Context, after func(time.Duration) <-chan time.Time, d time.Duration) (context.Context, context.CancelFunc, func() bool) {
	ctx, cancel := context.WithCancel(ctx)
	fire := after(d)
	var late atomic.Bool
	go func() {
		select {
		case <-fire:
			late.Store(true)
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, cancel, late.Load
}

// dial connects to the socket, again every poll until ctx ends: the launcher
// makes the socket when it starts.
func dial(ctx context.Context, socket string, after func(time.Duration) <-chan time.Time) (*conn, error) {
	for {
		u, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: socket, Net: "unix"})
		if err == nil {
			return newConn(u), nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("the launcher's socket did not accept the fill: %w", err)
		case <-after(poll):
		}
	}
}

// signIn attaches to the browser's page, fills and submits the form, and
// waits for the sign-in to succeed.
func (c *conn) signIn(ctx context.Context, f Fill, after func(time.Duration) <-chan time.Time) error {
	var session string
	err := until(ctx, after, "no page of the browser could be attached", func() (bool, error) {
		var ts struct {
			TargetInfos []struct {
				TargetID string `json:"targetId"`
				Type     string `json:"type"`
			} `json:"targetInfos"`
		}
		if err := c.call(ctx, "", "Target.getTargets", nil, &ts); err != nil {
			return false, err
		}
		for _, t := range ts.TargetInfos {
			if t.Type != "page" {
				continue
			}
			var a struct {
				SessionID string `json:"sessionId"`
			}
			if err := c.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": t.TargetID, "flatten": true}, &a); err != nil {
				return false, err
			}
			session = a.SessionID
			return session != "", nil
		}
		return false, nil
	})
	if err != nil {
		return err
	}
	err = until(ctx, after, "the page did not show the fields of the sign-in", func() (bool, error) {
		v, err := c.run(ctx, session, fillPage, f.UsernameSelector, f.PasswordSelector, f.SubmitSelector, f.Username, f.Password)
		switch {
		case err != nil:
			return false, err
		case v == `"sent"`:
			return true, nil
		case v == `"wait"`:
			return false, nil
		}
		return false, errors.New("the page answered the sign-in fill with neither wait nor sent")
	})
	if err != nil {
		return err
	}
	return until(ctx, after, "the page did not show that the sign-in succeeded", func() (bool, error) {
		v, err := c.run(ctx, session, signedIn, f.PasswordSelector, f.SuccessSelector)
		return v == "true", err
	})
}

// until calls step every poll until it is done or fails. A call the browser
// refused is tried again: the page may be loading. When ctx ends first, the
// error says what was waited for.
func until(ctx context.Context, after func(time.Duration) <-chan time.Time, what string, step func() (bool, error)) error {
	var last *refused
	for {
		done, err := step()
		var r *refused
		switch {
		case ctx.Err() != nil:
			if last != nil {
				return fmt.Errorf("%s; %w", what, last)
			}
			return errors.New(what)
		case errors.As(err, &r):
			last = r
		case err != nil:
			return err
		case done:
			return nil
		}
		select {
		case <-ctx.Done():
		case <-after(poll):
		}
	}
}

// run calls the constant function fn on the document of the page, with args
// as its arguments, and returns the function's value as JSON.
func (c *conn) run(ctx context.Context, session, fn string, args ...string) (string, error) {
	var doc remote
	if err := c.call(ctx, session, "Runtime.evaluate", map[string]any{"expression": "document"}, &doc); err != nil {
		return "", err
	}
	if doc.Result.ObjectID == "" {
		return "", &refused{method: "Runtime.evaluate", msg: "the page has no document yet"}
	}
	in := make([]map[string]string, len(args))
	for i, a := range args {
		in[i] = map[string]string{"value": a}
	}
	var out remote
	params := map[string]any{"functionDeclaration": fn, "objectId": doc.Result.ObjectID, "arguments": in, "returnByValue": true}
	if err := c.call(ctx, session, callFunction, params, &out); err != nil {
		return "", err
	}
	if len(out.ExceptionDetails) > 0 {
		return "", errors.New("the page threw on the sign-in: a selector is not valid, or names a field that takes no text")
	}
	return string(out.Result.Value), nil
}

// remote is the reply to Runtime.evaluate and Runtime.callFunctionOn.
type remote struct {
	Result struct {
		ObjectID string          `json:"objectId"`
		Value    json.RawMessage `json:"value"`
	} `json:"result"`
	ExceptionDetails json.RawMessage `json:"exceptionDetails"`
}

// refused is a call the browser or the launcher answered with an error. The
// message is kept only when the call carried no value.
type refused struct{ method, msg string }

func (r *refused) Error() string {
	if r.msg == "" {
		return "the browser refused " + r.method
	}
	return "the browser refused " + r.method + ": " + r.msg
}

// reply is a message with an id: the answer to one call.
type reply struct {
	ID     int64           `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// conn is the connection to the launcher's socket.
type conn struct {
	u       *net.UnixConn
	replies chan reply
	stop    chan struct{}
	id      int64
}

// newConn reads the socket at once and for good, so the launcher's relay
// never waits on the fill: the browser's events are dropped, the replies kept.
func newConn(u *net.UnixConn) *conn {
	c := &conn{u: u, replies: make(chan reply, 8), stop: make(chan struct{})}
	in := launcher.Frames(u, c.stop)
	go func() {
		defer close(c.replies)
		for msg := range in {
			var probe struct {
				ID *int64 `json:"id"`
			}
			var r reply
			if json.Unmarshal(msg, &probe) != nil || probe.ID == nil || json.Unmarshal(msg, &r) != nil {
				continue
			}
			select {
			case c.replies <- r:
			case <-c.stop:
				return
			}
		}
	}()
	return c
}

func (c *conn) close() {
	close(c.stop)
	_ = c.u.Close()
}

// call sends method with params, in the page's session when session is set,
// and decodes the result of its reply into out.
func (c *conn) call(ctx context.Context, session, method string, params, out any) error {
	c.id++
	m := map[string]any{"id": c.id, "method": method}
	if params != nil {
		m["params"] = params
	}
	if session != "" {
		m["sessionId"] = session
	}
	b, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("encode %s: %w", method, err)
	}
	if err := c.u.SetWriteDeadline(time.Now().Add(writeWait)); err != nil {
		return errGone
	}
	if _, err := c.u.Write(append(b, 0)); err != nil {
		return errGone
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case r, ok := <-c.replies:
			switch {
			case !ok:
				return errGone
			case r.ID != c.id:
				continue // the reply to a call given up
			case r.Error != nil:
				e := &refused{method: method}
				if method != callFunction {
					e.msg = r.Error.Message
				}
				return e
			case out == nil || len(r.Result) == 0:
				return nil
			}
			if err := json.Unmarshal(r.Result, out); err != nil {
				return fmt.Errorf("the reply to %s: %w", method, err)
			}
			return nil
		}
	}
}
