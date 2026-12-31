package release

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

const (
	// The status keys that name the session key in use and the one it
	// replaced, by the thumbprint of their public keys.
	keySessionKey         = "sessionKey.id"
	keySessionKeyReplaced = "sessionKey.replaced"

	renewPath   = "/api/v1/internal/session-key/renew"
	whoamiPath  = "/api/v1/whoami"
	signersPath = "/api/v1/auth/signers.jwks"

	// apiDeployment is the console API. It signs and checks the sessions of
	// every region and runs in the own region only.
	apiDeployment = "/apis/apps/v1/namespaces/catalyst-system/deployments/catalyst-api"
	// mcpDeployment is the tool server, which every kit installs in the own
	// region. It reads the published keys once, when its Pod starts.
	mcpDeployment = "/apis/apps/v1/namespaces/catalyst-system/deployments/openova-mcp-bp-openova-mcp"

	// tokenCacheAge covers the ten seconds for which an API server may
	// remember that it accepted a ServiceAccount token deleted since.
	tokenCacheAge = 15 * time.Second
	rollDeadline  = 3 * time.Minute
	rollInterval  = 5 * time.Second
)

// sessionKeyRenew has the console API replace the key that signs the sessions
// and proves that a session signed before is refused. It runs once no access
// of the parent is left in any region, so that nobody but the Sovereign sees
// the new key made. Every region is asked before the renewal: one that does
// not answer fails the sub-step with the present key still in use. A repeat
// makes one more key.
func (r *releaser) sessionKeyRenew(ctx context.Context) (string, map[string]string, error) {
	regs, left, _, err := r.parentAccessLeft(ctx)
	if err != nil {
		return "", nil, err
	}
	if len(left) > 0 {
		return "", nil, fmt.Errorf("the parent's access is not ended: %s", strings.Join(left, "; "))
	}
	for _, g := range regs[1:] {
		code, body, err := g.c.Get(ctx, apiDeployment)
		if err != nil {
			return "", nil, fmt.Errorf("region %s: %w", g.name, err)
		}
		if code == http.StatusNotFound {
			continue
		}
		if err := status(http.MethodGet, apiDeployment, code, body); err != nil {
			return "", nil, fmt.Errorf("region %s: %w", g.name, err)
		}
		return "", nil, fmt.Errorf("region %s runs a console API of its own, whose session key this step does not renew", g.name)
	}
	if err := r.readerRuns(ctx); err != nil {
		return "", nil, err
	}
	if err := r.d.sleep(ctx, tokenCacheAge); err != nil {
		return "", nil, err
	}

	var done struct {
		Replaced  string    `json:"replaced"`
		Key       string    `json:"key"`
		Probe     string    `json:"probe"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	code, body, err := r.api(ctx, http.MethodPost, renewPath, func(h http.Header) { h.Set("Authorization", "Bearer "+r.d.saToken) })
	if err != nil {
		return "", nil, err
	}
	if code != http.StatusOK {
		return "", nil, apiError(http.MethodPost, renewPath, code, body)
	}
	if err := json.Unmarshal(body, &done); err != nil {
		return "", nil, fmt.Errorf("POST %s: the answer is not the renewal", renewPath)
	}
	r.red.add(done.Probe)
	if done.Key == "" || done.Replaced == "" || done.Key == done.Replaced || done.Probe == "" {
		return "", nil, fmt.Errorf("POST %s: the answer names no new key or no session to prove it with", renewPath)
	}

	// The older session, at the front of the API as a browser sends it.
	code, _, err = r.api(ctx, http.MethodGet, whoamiPath, func(h http.Header) { h.Set("Cookie", "catalyst_session="+done.Probe) })
	if err != nil {
		return "", nil, err
	}
	if code != http.StatusUnauthorized {
		return "", nil, fmt.Errorf("GET %s with a session signed before the renewal: HTTP %d, want 401", whoamiPath, code)
	}
	if !r.d.now().Before(done.ExpiresAt) {
		return "", nil, errors.New("the session that was refused had expired, so its refusal proves nothing")
	}
	if ok, why, err := r.servesSessionKey(ctx, done.Key); err != nil {
		return "", nil, err
	} else if !ok {
		return "", nil, errors.New(why)
	}
	rolled, err := r.rollReader(ctx)
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("the key that signs the console's sessions is renewed (%s replaces %s) for %d regions; a session signed before is refused; %s",
			done.Key, done.Replaced, len(regs), rolled),
		map[string]string{keySessionKey: done.Key, keySessionKeyReplaced: done.Replaced}, nil
}

// sessionKeyHolds: the console API still signs with the key the sub-step made.
func (r *releaser) sessionKeyHolds(ctx context.Context) (bool, string, error) {
	return r.servesSessionKey(ctx, r.status[keySessionKey])
}

// servesSessionKey tells whether want is the one key the console API serves
// to verifiers, which is the one it signs and checks sessions with.
func (r *releaser) servesSessionKey(ctx context.Context, want string) (bool, string, error) {
	code, body, err := r.api(ctx, http.MethodGet, signersPath, nil)
	if err != nil {
		return false, "", err
	}
	if code != http.StatusOK {
		return false, "", apiError(http.MethodGet, signersPath, code, body)
	}
	var set struct {
		Keys []struct {
			Kid string `json:"kid"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(body, &set); err != nil {
		return false, "", fmt.Errorf("GET %s: the answer is not a key set", signersPath)
	}
	var kids []string
	for _, k := range set.Keys {
		kids = append(kids, k.Kid)
	}
	if want == "" || len(kids) != 1 || kids[0] != want {
		return false, fmt.Sprintf("the console API signs sessions with %q, not with the renewed key %q", strings.Join(kids, ","), want), nil
	}
	return true, "the console's sessions are signed with the renewed key " + want, nil
}

// readerRuns: the tool server is there to be restarted. The kit always
// installs it, so its absence is a fault and never "nothing to restart".
func (r *releaser) readerRuns(ctx context.Context) error {
	code, body, err := r.d.cluster.Get(ctx, mcpDeployment)
	if err != nil {
		return err
	}
	if code == http.StatusNotFound {
		return ops.Transient(errors.New("the tool server, which holds the published keys from its start on, is not found: there is no Deployment " + mcpDeployment))
	}
	return status(http.MethodGet, mcpDeployment, code, body)
}

// rollReader restarts the one workload that holds the published keys from its
// start on, and waits until none of its older Pods is left.
func (r *releaser) rollReader(ctx context.Context) (string, error) {
	if err := r.readerRuns(ctx); err != nil {
		return "", err
	}
	patch := []byte(`{"spec":{"template":{"metadata":{"annotations":{"kubectl.kubernetes.io/restartedAt":"` + r.d.now().UTC().Format(time.RFC3339) + `"}}}}}`)
	if err := r.d.cluster.patch(ctx, mcpDeployment, patch); err != nil {
		return "", err
	}
	end := r.d.now().Add(rollDeadline)
	for {
		code, body, err := r.d.cluster.Get(ctx, mcpDeployment)
		if err == nil {
			err = status(http.MethodGet, mcpDeployment, code, body)
		}
		if err != nil {
			return "", err
		}
		var dep struct {
			Metadata struct {
				Generation int64 `json:"generation"`
			} `json:"metadata"`
			Spec struct {
				Replicas *int64 `json:"replicas"`
			} `json:"spec"`
			Status struct {
				ObservedGeneration int64 `json:"observedGeneration"`
				Replicas           int64 `json:"replicas"`
				UpdatedReplicas    int64 `json:"updatedReplicas"`
			} `json:"status"`
		}
		if err := json.Unmarshal(body, &dep); err != nil {
			return "", fmt.Errorf("GET %s: %w", mcpDeployment, err)
		}
		want := int64(1)
		if dep.Spec.Replicas != nil {
			want = *dep.Spec.Replicas
		}
		if s := dep.Status; dep.Metadata.Generation > 0 && s.ObservedGeneration >= dep.Metadata.Generation && s.UpdatedReplicas == want && s.Replicas == want {
			return "the tool server runs with the renewed key", nil
		}
		if !r.d.now().Before(end) {
			return "", ops.Transient(fmt.Errorf("the tool server still has a Pod from before the renewal after %s", rollDeadline))
		}
		if err := r.d.sleep(ctx, rollInterval); err != nil {
			return "", err
		}
	}
}

// api sends one request to the console API; a request without an answer may
// be retried.
func (r *releaser) api(ctx context.Context, method, path string, set func(http.Header)) (int, []byte, error) {
	return r.apiWith(ctx, method, path, nil, set)
}

// apiWith is api with a request body.
func (r *releaser) apiWith(ctx context.Context, method, path string, doc []byte, set func(http.Header)) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(r.cfg.apiURL, "/")+path, bytes.NewReader(doc))
	if err != nil {
		return 0, nil, err
	}
	if set != nil {
		set(req.Header)
	}
	resp, err := r.d.http.Do(req) // #nosec G107 -- the console API of --catalyst-api-url
	if err != nil {
		return 0, nil, ops.Transient(fmt.Errorf("the console API did not answer %s %s: %w", method, path, err))
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, ops.Transient(fmt.Errorf("%s %s: %w", method, path, err))
	}
	return resp.StatusCode, body, nil
}

// apiError names the code and the detail the console API answered with; 429
// and 5xx may be retried.
func apiError(method, path string, code int, body []byte) error {
	var a struct{ Error, Detail string }
	_ = json.Unmarshal(body, &a)
	err := fmt.Errorf("the console API answered %s %s with HTTP %d %s %s", method, path, code, a.Error, a.Detail)
	if code == http.StatusTooManyRequests || code >= 500 {
		return ops.Transient(err)
	}
	return err
}
