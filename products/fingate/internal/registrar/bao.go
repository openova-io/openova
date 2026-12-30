package registrar

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// OpenBao signs in to OpenBao with the registrar's projected service-account token, read from
// its file at every sign-in, and keeps the OpenBao token for half of its lease.
type OpenBao struct {
	URL       string // the https address of OpenBao
	Role      string // the Kubernetes sign-in role
	TokenFile string // the projected service-account token for OpenBao
	HTTP      *http.Client
	Now       func() time.Time // nil: time.Now

	once   sync.Once
	signIn chan struct{} // held by the one sign-in under way; a waiter gives up at its deadline
	mu     sync.Mutex    // guards token and until only, never held across a call
	token  string
	until  time.Time
}

// cached is the OpenBao token while it is still to be used, or "".
func (o *OpenBao) cached() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.token != "" && o.now().Before(o.until) {
		return o.token
	}
	return ""
}

func (o *OpenBao) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// login returns an OpenBao token of the registrar. One sign-in runs at a time; a caller waiting
// for it gives up when its context ends, so the sign-in counts against the caller's deadline.
func (o *OpenBao) login(ctx context.Context) (string, error) {
	if t := o.cached(); t != "" {
		return t, nil
	}
	o.once.Do(func() { o.signIn = make(chan struct{}, 1) })
	select {
	case o.signIn <- struct{}{}:
	case <-ctx.Done():
		return "", fmt.Errorf("openbao: sign in: %w", ctx.Err())
	}
	defer func() { <-o.signIn }()
	if t := o.cached(); t != "" {
		return t, nil
	}
	jwt, err := os.ReadFile(o.TokenFile)
	if err != nil {
		return "", fmt.Errorf("openbao: read the service-account token: %w", err)
	}
	var answer struct {
		Auth struct {
			ClientToken   string `json:"client_token"`
			LeaseDuration int    `json:"lease_duration"`
		} `json:"auth"`
	}
	if err := o.post(ctx, "/v1/auth/kubernetes/login", "", map[string]string{"role": o.Role, "jwt": strings.TrimSpace(string(jwt))}, &answer); err != nil {
		return "", fmt.Errorf("openbao: sign in: %w", err)
	}
	if answer.Auth.ClientToken == "" {
		return "", errors.New("openbao: sign in: the answer holds no token")
	}
	o.mu.Lock()
	o.token, o.until = answer.Auth.ClientToken, o.now().Add(time.Duration(answer.Auth.LeaseDuration)*time.Second/2)
	o.mu.Unlock()
	return answer.Auth.ClientToken, nil
}

// call signs in and posts body to the path rel. A failed sign-in returns signIn true: it is the
// registrar's failure, never the request's. A token OpenBao refuses is forgotten, so the next
// call signs in again.
func (o *OpenBao) call(ctx context.Context, rel string, body, out any) (signIn bool, err error) {
	token, err := o.login(ctx)
	if err != nil {
		return true, err
	}
	err = o.post(ctx, rel, token, body, out)
	if code(err) == http.StatusForbidden {
		o.mu.Lock()
		if o.token == token {
			o.token = ""
		}
		o.mu.Unlock()
	}
	return false, err
}

// Call signs in and posts body to the path rel, decoding the answer into out, for a caller
// outside the package (the resource server's signing through the transit engine). A failed
// sign-in and a refused call are both errors; OpenBao's answer is in a *StatusError.
func (o *OpenBao) Call(ctx context.Context, rel string, body, out any) error {
	_, err := o.call(ctx, rel, body, out)
	return err
}

func (o *OpenBao) post(ctx context.Context, rel, token string, body, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.URL+rel, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	_, err = send(o.HTTP, req, out)
	return err
}

// StatusError is an answer of OpenBao that is not a success.
type StatusError struct {
	Code int
	Body string
}

func (e *StatusError) Error() string { return fmt.Sprintf("answered %d: %s", e.Code, e.Body) }

// code is the status of a refused call: 0 for none, -1 for a failure without an answer.
func code(err error) int {
	var se *StatusError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &se):
		return se.Code
	}
	return -1
}

// send makes the request and decodes a JSON answer into out when out is not nil.
func send(c *http.Client, req *http.Request, out any) (http.Header, error) {
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &StatusError{Code: resp.StatusCode, Body: strings.TrimSpace(string(body[:min(len(body), 300)]))}
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return nil, fmt.Errorf("answer is not JSON: %w", err)
		}
	}
	return resp.Header, nil
}
