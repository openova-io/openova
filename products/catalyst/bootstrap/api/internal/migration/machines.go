package migration

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/migration/endpoint"
)

const (
	// ControllerURL is the in-cluster address of the vm-migration controller.
	ControllerURL = endpoint.ControllerURL
	// IdentityFile is the projected ServiceAccount token, of audience
	// vm-migration, that the controller's internal routes require.
	IdentityFile = "/var/run/secrets/vm-migration/token"
	// ControllerWait bounds one call of the controller, which itself waits
	// up to about 25 seconds for a source.
	ControllerWait = 40 * time.Second

	maxQueryName = 80
	maxLimit     = 500
	maxInventory = 8 << 20
)

// Machines reaches the machine inventory of a source through the
// vm-migration controller.
type Machines struct {
	// BaseURL is the controller's address; "" answers 503
	// machines-not-configured.
	BaseURL string
	// IdentityFile holds the bearer the controller accepts, read on every
	// call because the kubelet rotates it.
	IdentityFile string
	// Client calls the controller; nil is a client with ControllerWait.
	Client *http.Client
}

// SourceMachines answers the machines of source name as the controller
// lists them, filtered by the query's name (at most 80 bytes) and cut to its
// limit (1 to 500, 50 when absent). The controller's own answer passes
// through; 504 source-timeout when it does not answer in time, 503
// source-unreachable when it cannot be reached.
func (rt *Route) SourceMachines(w http.ResponseWriter, r *http.Request) {
	if _, ok := admin(w, r); !ok {
		return
	}
	name, ok := objectName(w, r)
	if !ok {
		return
	}
	q := url.Values{}
	if n := r.URL.Query().Get("name"); n != "" {
		if len(n) > maxQueryName {
			refuse(w, http.StatusBadRequest, "bad-request", "the query name holds at most 80 bytes")
			return
		}
		q.Set("name", n)
	}
	limit := 50
	if l := r.URL.Query().Get("limit"); l != "" {
		v, err := strconv.Atoi(l)
		if err != nil || v < 1 || v > maxLimit {
			refuse(w, http.StatusBadRequest, "bad-request", "the query limit is a number from 1 to 500")
			return
		}
		limit = v
	}
	q.Set("limit", strconv.Itoa(limit))
	m := rt.Machines
	if m.BaseURL == "" || m.IdentityFile == "" {
		refuse(w, http.StatusServiceUnavailable, "machines-not-configured", "the vm-migration controller is not configured on this API")
		return
	}
	bearer, err := os.ReadFile(m.IdentityFile)
	if err != nil || len(strings.TrimSpace(string(bearer))) == 0 {
		refuse(w, http.StatusServiceUnavailable, "machines-not-configured", "this API holds no identity of audience vm-migration")
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, strings.TrimRight(m.BaseURL, "/")+"/internal/v1/providers/"+url.PathEscape(name)+"/machines?"+q.Encode(), nil)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, "source-unreachable", "the vm-migration controller's address is not a URL")
		return
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(bearer)))
	client := m.Client
	if client == nil {
		client = &http.Client{Timeout: ControllerWait}
	}
	resp, err := client.Do(req)
	if err != nil {
		var ne net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
			refuse(w, http.StatusGatewayTimeout, "source-timeout", "the vm-migration controller did not answer in time")
			return
		}
		refuse(w, http.StatusServiceUnavailable, "source-unreachable", "the vm-migration controller could not be reached")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxInventory))
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, "source-unreachable", "the vm-migration controller's answer could not be read")
		return
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}
