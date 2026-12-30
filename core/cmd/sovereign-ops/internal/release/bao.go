package release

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

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// kvMount is the KV version 2 engine of the Sovereign's OpenBao.
const kvMount = "secret"

// store reads and writes KV version 2 values of the Sovereign's OpenBao. get
// returns nil when the path holds no value. It deletes nothing: the step
// keeps the custody bundle for the steps after it.
type store interface {
	get(ctx context.Context, path string) (map[string]interface{}, error)
	put(ctx context.Context, path string, data map[string]interface{}) error
	// update writes what change makes of the value at path, and nothing when it
	// makes nil. A value another writer changed meanwhile is read again.
	update(ctx context.Context, path string, change func(map[string]interface{}) (map[string]interface{}, error)) error
}

type bao struct {
	addr, token string
	client      *http.Client
}

// baoLogin logs in to OpenBao at addr with the projected service account
// token in jwtFile, under role. No error holds a token.
func baoLogin(ctx context.Context, hc *http.Client, addr, role, jwtFile string) (store, string, error) {
	jwt, err := os.ReadFile(jwtFile) // #nosec G304 -- the projected service account token the Job mounts
	if err != nil {
		return nil, "", fmt.Errorf("the service account token %s cannot be read: %w", jwtFile, err)
	}
	body, err := json.Marshal(map[string]string{"role": role, "jwt": strings.TrimSpace(string(jwt))})
	if err != nil {
		return nil, "", err
	}
	b := &bao{addr: strings.TrimRight(addr, "/"), client: hc}
	out, err := b.call(ctx, http.MethodPost, "auth/kubernetes/login", body)
	if err != nil {
		return nil, "", err
	}
	var login struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(out, &login); err != nil || login.Auth.ClientToken == "" {
		return nil, "", fmt.Errorf("OpenBao answered the login of role %s without a token", role)
	}
	b.token = login.Auth.ClientToken
	return b, b.token, nil
}

func (b *bao) get(ctx context.Context, path string) (map[string]interface{}, error) {
	out, err := b.call(ctx, http.MethodGet, kvMount+"/data/"+path, nil)
	if errors.Is(err, errNoValue) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var v struct {
		Data struct {
			Data map[string]interface{} `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, fmt.Errorf("OpenBao answered GET %s/data/%s with no KV value: %w", kvMount, path, err)
	}
	return v.Data.Data, nil
}

func (b *bao) put(ctx context.Context, path string, data map[string]interface{}) error {
	body, err := json.Marshal(map[string]interface{}{"data": data})
	if err != nil {
		return err
	}
	_, err = b.call(ctx, http.MethodPost, kvMount+"/data/"+path, body)
	return err
}

func (b *bao) update(ctx context.Context, path string, change func(map[string]interface{}) (map[string]interface{}, error)) error {
	for i := 0; ; i++ {
		var held struct {
			Data struct {
				Data     map[string]interface{} `json:"data"`
				Metadata struct {
					Version int `json:"version"`
				} `json:"metadata"`
			} `json:"data"`
		}
		out, err := b.call(ctx, http.MethodGet, kvMount+"/data/"+path, nil)
		if err != nil && !errors.Is(err, errNoValue) {
			return err
		}
		if err == nil {
			if err := json.Unmarshal(out, &held); err != nil || held.Data.Metadata.Version == 0 {
				return fmt.Errorf("OpenBao answered GET %s/data/%s with no version of a KV value", kvMount, path)
			}
		}
		next, err := change(held.Data.Data)
		if err != nil || next == nil {
			return err
		}
		body, err := json.Marshal(map[string]interface{}{"options": map[string]int{"cas": held.Data.Metadata.Version}, "data": next})
		if err != nil {
			return err
		}
		_, err = b.call(ctx, http.MethodPost, kvMount+"/data/"+path, body)
		if err == nil || !strings.Contains(err.Error(), "check-and-set") {
			return err
		}
		if i == 4 {
			return ops.Transient(err)
		}
	}
}

// errNoValue is a 404 of OpenBao.
var errNoValue = errors.New("no value")

// call sends one request to OpenBao. 429, 5xx and a failed connection may be
// retried; 404 is errNoValue; any other code fails with OpenBao's errors.
func (b *bao) call(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, b.addr+"/v1/"+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("OpenBao %s %s: %w", method, path, err)
	}
	if b.token != "" {
		req.Header.Set("X-Vault-Token", b.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, ops.Transient(fmt.Errorf("OpenBao %s %s did not answer: %w", method, path, err))
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, ops.Transient(fmt.Errorf("OpenBao %s %s: %w", method, path, err))
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return out, nil
	}
	if resp.StatusCode == http.StatusNotFound && method != http.MethodPost {
		return nil, errNoValue
	}
	var e struct {
		Errors []string `json:"errors"`
	}
	_ = json.Unmarshal(out, &e)
	err = fmt.Errorf("OpenBao %s %s: HTTP %d %s", method, path, resp.StatusCode, strings.Join(e.Errors, "; "))
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return nil, ops.Transient(err)
	}
	return nil, err
}
