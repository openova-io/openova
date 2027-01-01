package pivot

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

// store reads and writes KV version 2 values of the Sovereign's OpenBao.
// get returns nil when the path holds no value.
type store interface {
	get(ctx context.Context, path string) (map[string]interface{}, error)
	put(ctx context.Context, path string, data map[string]interface{}) error
}

// versionedStore is a store that can write a path only if nobody wrote it since
// it was read, and remove a path with every older version of it. The
// replacement of the cloud key needs both; the other subcommands need neither,
// so store does not ask for them.
type versionedStore interface {
	store
	// getVersion is get with the version of the value, 0 for an absent path.
	getVersion(ctx context.Context, path string) (map[string]interface{}, int, error)
	// putVersion is put when the path still has the version it was read with,
	// and errVersion when it has another one by now.
	putVersion(ctx context.Context, path string, data map[string]interface{}, version int) error
	// remove deletes the path with all its versions. An absent path is removed.
	remove(ctx context.Context, path string) error
}

// listingStore is a store that lists the names below a path and removes a path,
// what the removal of the used custody bundle needs.
type listingStore interface {
	store
	// list returns the names directly below path, a folder's with a slash at its
	// end, and none when nothing lies there.
	list(ctx context.Context, path string) ([]string, error)
	remove(ctx context.Context, path string) error
}

// errVersion is a write that another writer got to first.
var errVersion = errors.New("another writer wrote the path first")

// bao is a store logged in with a token of the Kubernetes auth method.
type bao struct {
	addr, token string
	client      *http.Client
}

// baoLogin logs in to OpenBao at addr with the projected service account
// token in jwtFile, under role, and returns the store and the token it got.
// No error holds the token or the service account token.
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
	data, _, err := b.getVersion(ctx, path)
	return data, err
}

func (b *bao) getVersion(ctx context.Context, path string) (map[string]interface{}, int, error) {
	out, err := b.call(ctx, http.MethodGet, kvMount+"/data/"+path, nil)
	if errors.Is(err, errNoValue) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var v struct {
		Data struct {
			Data     map[string]interface{} `json:"data"`
			Metadata struct {
				Version int `json:"version"`
			} `json:"metadata"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, 0, fmt.Errorf("OpenBao answered GET %s/data/%s with no KV value: %w", kvMount, path, err)
	}
	return v.Data.Data, v.Data.Metadata.Version, nil
}

func (b *bao) putVersion(ctx context.Context, path string, data map[string]interface{}, version int) error {
	body, err := json.Marshal(map[string]interface{}{"data": data, "options": map[string]int{"cas": version}})
	if err != nil {
		return err
	}
	_, err = b.call(ctx, http.MethodPost, kvMount+"/data/"+path, body)
	if err != nil && strings.Contains(err.Error(), "check-and-set") {
		return fmt.Errorf("%w: %w", errVersion, err)
	}
	return err
}

func (b *bao) remove(ctx context.Context, path string) error {
	_, err := b.call(ctx, http.MethodDelete, kvMount+"/metadata/"+path, nil)
	if errors.Is(err, errNoValue) {
		return nil
	}
	return err
}

func (b *bao) list(ctx context.Context, path string) ([]string, error) {
	out, err := b.call(ctx, http.MethodGet, kvMount+"/metadata/"+path+"/?list=true", nil)
	if errors.Is(err, errNoValue) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var v struct {
		Data struct {
			Keys []string `json:"keys"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, fmt.Errorf("OpenBao answered the list of %s/metadata/%s with no list: %w", kvMount, path, err)
	}
	return v.Data.Keys, nil
}

func (b *bao) put(ctx context.Context, path string, data map[string]interface{}) error {
	body, err := json.Marshal(map[string]interface{}{"data": data})
	if err != nil {
		return err
	}
	_, err = b.call(ctx, http.MethodPost, kvMount+"/data/"+path, body)
	return err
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
	if resp.StatusCode == http.StatusNotFound && (method == http.MethodGet || method == http.MethodDelete) {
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

// peerRole is the role of sovereign-ops in a peer region's OpenBao, and the
// identity token role of its own OpenBao that signs the login there.
const peerRole = "sovereign-ops"

// baoPeer logs in to the OpenBao of a peer region at addr: the own OpenBao
// signs an identity token of role openbao-peer-sovereign-ops, which the peer's
// auth method jwt-peer-<self> trusts. It returns the peer's store and token.
// No error holds a token.
func baoPeer(ctx context.Context, hc *http.Client, own store, self, addr string) (store, string, error) {
	b, ok := own.(*bao)
	if !ok || b.token == "" {
		return nil, "", errors.New("the own OpenBao is not logged in")
	}
	if !packName.MatchString(self) {
		return nil, "", fmt.Errorf("the own region %q is not the name of a region", self)
	}
	out, err := b.call(ctx, http.MethodGet, "identity/oidc/token/openbao-peer-"+peerRole, nil)
	if err != nil {
		return nil, "", err
	}
	var id struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &id); err != nil || id.Data.Token == "" {
		return nil, "", errors.New("the own OpenBao answered the identity token of the peer login without a token")
	}
	body, err := json.Marshal(map[string]string{"role": peerRole, "jwt": id.Data.Token})
	if err != nil {
		return nil, "", err
	}
	peer := &bao{addr: strings.TrimRight(addr, "/"), client: hc}
	out, err = peer.call(ctx, http.MethodPost, "auth/jwt-peer-"+self+"/login", body)
	if err != nil {
		return nil, "", err
	}
	var login struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(out, &login); err != nil || login.Auth.ClientToken == "" {
		return nil, "", fmt.Errorf("the OpenBao at %s answered the peer login without a token", peer.addr)
	}
	peer.token = login.Auth.ClientToken
	return peer, peer.token, nil
}
