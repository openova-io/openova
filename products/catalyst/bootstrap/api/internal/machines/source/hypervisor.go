package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

// TypeHypervisor is the source type of the virtual machines a hypervisor
// provider of the migration controller lists.
const TypeHypervisor = "hypervisor"

// MigrationTokenFile is where the inventory controller's projected
// ServiceAccount token of audience vm-migration is mounted: the token the
// migration controller's internal route reviews.
const MigrationTokenFile = "/var/run/secrets/vm-migration/token" //nolint:gosec // G101: a file path, not a credential

// HypervisorPageSize is the most machines one listing of the migration
// controller's internal route returns. A listing of exactly this many is not
// known to be whole, so it is reported incomplete and marks nothing stale.
const HypervisorPageSize = 500

// Hypervisor lists the virtual machines of one SourceProvider through the
// migration controller's internal route
// GET /internal/v1/providers/{name}/machines. The route resolves the provider
// in the migration controller's own namespace; Namespace is the MachineSource's
// own namespace, taken from the object, so the controller reached and the
// provider named are always those of the source's namespace.
type Hypervisor struct {
	// Namespace is the MachineSource's namespace: the migration controller of
	// that namespace is the one asked.
	Namespace string
	// Provider is the name of the SourceProvider whose machines are listed.
	Provider string
	// BaseURL overrides the migration controller's address, for tests.
	BaseURL string
	// TokenFile overrides MigrationTokenFile, for tests.
	TokenFile string
	// Client overrides the HTTP client, for tests.
	Client *http.Client
	Now    func() time.Time
}

// Type implements Source.
func (h *Hypervisor) Type() string { return TypeHypervisor }

// hypervisorMachine is one machine of the route's answer. Its guestFamily is
// not read: it is the hypervisor's guess at the guest, not the os-release, so a
// hypervisor source reports no OS and the operations controller's facts run
// stays the one writer of status.os (v1alpha1.SourceReportsOS).
type hypervisorMachine struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	PoweredOn bool   `json:"poweredOn"`
}

// Enumerate implements Source. A call that fails or is refused is an error,
// never an empty listing: the inventory then keeps what it knew.
func (h *Hypervisor) Enumerate(ctx context.Context) (Enumeration, error) {
	now := time.Now
	if h.Now != nil {
		now = h.Now
	}
	started := now()
	if h.Provider == "" {
		return Enumeration{}, errors.New("hypervisor: no provider named")
	}
	machines, err := h.list(ctx)
	if err != nil {
		return Enumeration{}, fmt.Errorf("hypervisor: provider %q: %w", h.Provider, err)
	}
	e := Enumeration{StartedAt: started, Complete: len(machines) < HypervisorPageSize}
	e.Scopes = append(e.Scopes, ScopeResult{Name: h.Provider, Readable: true, Count: len(machines)})
	for _, m := range machines {
		if m.ID == "" {
			return Enumeration{}, fmt.Errorf("hypervisor: provider %q: a machine without an id", h.Provider)
		}
		power := PowerStopped
		if m.PoweredOn {
			power = PowerRunning
		}
		e.Sightings = append(e.Sightings, Sighting{
			ExternalID:  m.ID,
			DisplayName: m.Name,
			Class:       ClassVirtualMachine,
			PowerState:  power,
			Parent:      h.Provider,
		})
	}
	sort.Slice(e.Sightings, func(i, j int) bool { return e.Sightings[i].ExternalID < e.Sightings[j].ExternalID })
	e.FinishedAt = now()
	return e, nil
}

// list calls the route and decodes its machines.
func (h *Hypervisor) list(ctx context.Context) ([]hypervisorMachine, error) {
	base := h.BaseURL
	if base == "" {
		if h.Namespace == "" {
			return nil, errors.New("no namespace")
		}
		base = "http://vm-migration-controller." + h.Namespace + ".svc:8080"
	}
	path := h.TokenFile
	if path == "" {
		path = MigrationTokenFile
	}
	tok, err := os.ReadFile(path) //nolint:gosec // the mounted token's fixed path, or a test's file
	if err != nil {
		return nil, fmt.Errorf("read token: %w", err)
	}
	u := strings.TrimRight(base, "/") + "/internal/v1/providers/" + url.PathEscape(h.Provider) + "/machines?limit=" + fmt.Sprint(HypervisorPageSize)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	c := h.Client
	if c == nil {
		c = &http.Client{Timeout: 2 * time.Minute}
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		var refusal struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(body, &refusal)
		return nil, fmt.Errorf("the migration controller answered %d %s: %s", resp.StatusCode, refusal.Error, refusal.Message)
	}
	var out struct {
		Machines *[]hypervisorMachine `json:"machines"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode the listing: %w", err)
	}
	if out.Machines == nil {
		return nil, errors.New("the listing has no machines field")
	}
	return *out.Machines, nil
}
