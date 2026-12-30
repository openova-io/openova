// Package writerlease is the writer lease of a Sovereign and the writer value
// it guards (decision record 0027 R3 and R4).
//
// The lease is one slot of the witness Worker (products/continuum/
// cloudflare-worker), <fqdn>/writer, held by a region id. The holder renews it
// every 20 seconds with a 60-second TTL. A region acts as writer only while it
// holds the lease: this region's Continuum commits only then (Fence), and a
// holder that cannot renew before its own deadline stops on its own, before
// the Worker lets another region take the slot.
//
// The writer value is one file of the Sovereign region repo,
// clusters/<fqdn>/continuum/writer.yaml, which names the writer region. The
// region that holds the lease renders it, in the same commit, into one
// ConfigMap per region (clusters/<fqdn>/regions/<id>/writer.yaml), which the
// kit of every region reads through postBuild.substituteFrom. Promotion is the
// commit that sets the value to the survivor, made on the survivor's own Git
// server (Promoter).
package writerlease

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Lease is the state of one slot of the witness Worker. A released slot has no
// holder; the release raised its generation by one.
type Lease struct {
	Holder     string `json:"holder"`
	AcquiredAt string `json:"acquiredAt"`
	ExpiresAt  string `json:"expiresAt"`
	Generation int64  `json:"generation"`
}

// HeldAt reports whether the slot has a holder whose expiry is after now. An
// expiry that does not parse counts as held: a region never takes a slot it
// cannot read.
func (l Lease) HeldAt(now time.Time) bool {
	if l.Holder == "" {
		return false
	}
	exp, err := time.Parse(time.RFC3339Nano, l.ExpiresAt)
	if err != nil {
		return true
	}
	return exp.After(now)
}

// ErrLost — the Worker refused a write (HTTP 412): the generation moved, or
// another region holds the slot, or a renew came from a region that no longer
// holds it.
var ErrLost = errors.New("writer lease: compare-and-swap lost")

// LostError is ErrLost with the slot's state as the Worker returned it
// (Found false when the slot is empty).
type LostError struct {
	Current Lease
	Found   bool
}

func (e *LostError) Error() string {
	if !e.Found {
		return ErrLost.Error() + " (slot empty)"
	}
	return fmt.Sprintf("%s (holder %q, generation %d)", ErrLost, e.Current.Holder, e.Current.Generation)
}

// Is makes errors.Is(err, ErrLost) true.
func (e *LostError) Is(target error) bool { return target == ErrLost }

// Client speaks the Worker's lease contract: GET, PUT (acquire and renew, CAS
// on the generation in If-Match) and DELETE (release) of /lease/<slot>, each
// with a bearer credential.
type Client struct {
	BaseURL string
	// Auth returns the bearer credential; it is called on every request so a
	// rotated credential is used without a restart.
	Auth func() (string, error)
	HTTP *http.Client
}

func (c Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 5 * time.Second}
}

func (c Client) do(ctx context.Context, method, slot string, body []byte, hdr map[string]string) (*http.Response, error) {
	if c.BaseURL == "" || slot == "" {
		return nil, errors.New("writer lease: no Worker URL or no slot")
	}
	u := strings.TrimRight(c.BaseURL, "/") + "/lease/" + url.PathEscape(slot)
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if c.Auth != nil {
		cred, err := c.Auth()
		if err != nil {
			return nil, fmt.Errorf("writer lease: credential: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+cred)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return c.http().Do(req)
}

// Get reads the slot; found is false when the Worker has never held it.
func (c Client) Get(ctx context.Context, slot string) (Lease, bool, error) {
	resp, err := c.do(ctx, http.MethodGet, slot, nil, nil)
	if err != nil {
		return Lease{}, false, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusNotFound:
		return Lease{}, false, nil
	case http.StatusOK:
		var l Lease
		if err := json.NewDecoder(resp.Body).Decode(&l); err != nil {
			return Lease{}, false, fmt.Errorf("writer lease: read %s: %w", slot, err)
		}
		return l, true, nil
	}
	return Lease{}, false, fmt.Errorf("writer lease: read %s: HTTP %d", slot, resp.StatusCode)
}

// Acquire takes the slot for holder; gen is the generation last read (0 for
// an empty slot). The Worker grants it when the slot is empty, released,
// expired or already held by holder.
func (c Client) Acquire(ctx context.Context, slot, holder string, ttl time.Duration, gen int64) (Lease, error) {
	return c.put(ctx, slot, holder, "acquire", ttl, gen)
}

// Renew extends holder's unexpired lease.
func (c Client) Renew(ctx context.Context, slot, holder string, ttl time.Duration, gen int64) (Lease, error) {
	return c.put(ctx, slot, holder, "renew", ttl, gen)
}

func (c Client) put(ctx context.Context, slot, holder, op string, ttl time.Duration, gen int64) (Lease, error) {
	body, err := json.Marshal(map[string]interface{}{
		"holder":     holder,
		"ttlSeconds": int64(math.Ceil(ttl.Seconds())),
		"op":         op,
	})
	if err != nil {
		return Lease{}, err
	}
	resp, err := c.do(ctx, http.MethodPut, slot, body, map[string]string{"If-Match": strconv.FormatInt(gen, 10)})
	if err != nil {
		return Lease{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
		var l Lease
		if err := json.NewDecoder(resp.Body).Decode(&l); err != nil {
			return Lease{}, fmt.Errorf("writer lease: %s %s: %w", op, slot, err)
		}
		return l, nil
	case http.StatusPreconditionFailed:
		return Lease{}, lost(resp.Body)
	}
	return Lease{}, fmt.Errorf("writer lease: %s %s: HTTP %d", op, slot, resp.StatusCode)
}

// Release gives the slot up; gen is the generation of holder's lease.
func (c Client) Release(ctx context.Context, slot, holder string, gen int64) error {
	resp, err := c.do(ctx, http.MethodDelete, slot, nil, map[string]string{
		"If-Match": strconv.FormatInt(gen, 10),
		"X-Holder": holder,
	})
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusOK:
		return nil
	case http.StatusPreconditionFailed:
		return lost(resp.Body)
	}
	return fmt.Errorf("writer lease: release %s: HTTP %d", slot, resp.StatusCode)
}

// lost reads the body of a 412: the slot's state, or nothing when the slot is
// empty.
func lost(r io.Reader) error {
	b, _ := io.ReadAll(io.LimitReader(r, 1<<16))
	var l Lease
	if len(bytes.TrimSpace(b)) == 0 || json.Unmarshal(b, &l) != nil {
		return &LostError{}
	}
	return &LostError{Current: l, Found: true}
}
