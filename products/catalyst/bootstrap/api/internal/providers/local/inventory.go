// inventory.go — providers.InventoryLister of the local pack: the machines
// of one Sovereign, read from the machine driver's container list
// (GET /containers/json, every state) with one read request. The driver
// answers the whole list at once; it has no pages.
//
// A machine is listed when the scope owns one of its names
// (InventoryScope.Owns) and it is attached to a network of the scope (by the
// network id, fact network_ids_json). The list call gives no flavor, no
// size, no address outside the host and no instance UUID: those fields are
// not known.
package local

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.InventoryLister = (*Provider)(nil)

// container is the part of one container of the list call the inventory reads.
type container struct {
	ID              string            `json:"Id"`
	Names           []string          `json:"Names"`
	ImageID         string            `json:"ImageID"`
	State           string            `json:"State"`
	Labels          map[string]string `json:"Labels"`
	NetworkSettings struct {
		Networks map[string]struct {
			NetworkID  string `json:"NetworkID"`
			IPAddress  string `json:"IPAddress"`
			MacAddress string `json:"MacAddress"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

// ListMachines implements providers.InventoryLister. creds hold the address
// of the machine driver (runner_socket).
func (p *Provider) ListMachines(ctx context.Context, creds providers.ProviderCreds, scope providers.InventoryScope) (providers.InventoryResult, error) {
	if err := scope.Check(); err != nil {
		return providers.InventoryResult{}, err
	}
	e, err := p.engine(runnerSocket(creds))
	if err != nil {
		return providers.InventoryNotKnown(scope, err)
	}
	e.client.Transport = providers.InventoryTransport(ctx, e.client.Transport)
	body, err := e.do(ctx, http.MethodGet, "/containers/json", nameFilter(scope.NamePrefix, url.Values{"all": {"true"}}))
	if err != nil {
		return providers.InventoryNotKnown(scope, err)
	}
	var list []container
	if err := json.Unmarshal(body, &list); err != nil {
		return providers.InventoryNotKnown(scope, fmt.Errorf("GET /containers/json: the answer cannot be read: %w", err))
	}
	var machines []providers.InventoryMachine
	for _, c := range list {
		name := ownedName(c.Names, scope)
		if name == "" {
			continue
		}
		if c.ID == "" {
			return providers.InventoryNotKnown(scope, fmt.Errorf("GET /containers/json: machine %s has no id", name))
		}
		if network := scopeNetwork(c, scope); network != "" {
			machines = append(machines, inventoryMachine(c, name, network, scope.CloudRegion))
		}
	}
	return providers.InventoryComplete(scope, machines), nil
}

// ownedName is the first name of names, without its leading slash, that the
// scope owns; "" when there is none.
func ownedName(names []string, scope providers.InventoryScope) string {
	for _, n := range names {
		if n = strings.TrimPrefix(n, "/"); scope.Owns(n) {
			return n
		}
	}
	return ""
}

// scopeNetwork is the first network of the scope that c is attached to; ""
// when there is none.
func scopeNetwork(c container, scope providers.InventoryScope) string {
	for _, n := range scope.NetworkIDs {
		for _, s := range c.NetworkSettings.Networks {
			if s.NetworkID == n {
				return n
			}
		}
	}
	return ""
}

// inventoryMachine is the entry of container c named name, attached to
// network, read in region. A field the answer does not give is named in
// NotKnown.
func inventoryMachine(c container, name, network, region string) providers.InventoryMachine {
	m := providers.InventoryMachine{ID: c.ID, Name: name, Region: region, Network: network, ImageID: c.ImageID}
	notKnown := []string{providers.FieldFlavor, providers.FieldVCPU, providers.FieldMemoryMiB,
		providers.FieldPublicIPs, providers.FieldInstanceUUID}
	switch c.State {
	case "":
		notKnown = append(notKnown, providers.FieldStatus)
	case "running":
		m.Status = providers.StatusRunning
	case "exited":
		m.Status = providers.StatusStopped
	default:
		m.Status = providers.StatusOther
	}
	if m.ImageID == "" {
		notKnown = append(notKnown, providers.FieldImageID)
	}
	private, macs := []string{}, []string{}
	addressed, withMAC := true, true
	for _, s := range c.NetworkSettings.Networks {
		if s.IPAddress == "" {
			addressed = false
		}
		if s.MacAddress == "" {
			withMAC = false
		}
		private, macs = append(private, s.IPAddress), append(macs, s.MacAddress)
	}
	if addressed {
		sort.Strings(private)
		m.PrivateIPs = private
	} else {
		notKnown = append(notKnown, providers.FieldPrivateIPs)
	}
	if withMAC {
		sort.Strings(macs)
		m.MACs = macs
	} else {
		notKnown = append(notKnown, providers.FieldMACs)
	}
	if c.Labels == nil {
		notKnown = append(notKnown, providers.FieldTags)
	} else {
		m.Tags = c.Labels
	}
	sort.Strings(notKnown)
	m.NotKnown = notKnown
	return m
}
