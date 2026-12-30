// Package orgnames is the registrar step of the Organization pool domains of
// a parent (SOV-330). The names themselves are written by the
// organization-controller alone (CTL-202).
package orgnames

import (
	"context"
	"errors"
	"fmt"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// NameServerSetter is the part of the pool-domain manager's client
// (internal/pdm.Client) that sets a domain's name servers at its registrar.
type NameServerSetter interface {
	SetNameServers(ctx context.Context, registrar, domain, token string, nameServers []string, glueIP string) error
}

// Registrar sets the name servers of an Organization pool domain at its
// registrar through the pool-domain manager, signed in with the parent's own
// registrar credential: the step by which a parent gives the domain to one
// Sovereign at provisioning and takes it back at the wipe.
type Registrar struct {
	PDM         NameServerSetter
	Key, Secret string // the parent's Dynadot credential
}

// SetNameServers implements provisioner.PoolZoneRegistrar. The parent holds
// the credential of one registrar, Dynadot; a pool domain of another is
// refused, and so is a call without the credential.
func (r Registrar) SetNameServers(ctx context.Context, kind, zone string, nameServers []string, glueIP string) error {
	if kind != "dynadot" {
		return fmt.Errorf("the parent holds no credential of the registrar %q", kind)
	}
	if r.Key == "" || r.Secret == "" {
		return errors.New("the parent's Dynadot credential (DYNADOT_API_KEY, DYNADOT_API_SECRET) is not set")
	}
	return r.PDM.SetNameServers(ctx, kind, zone, r.Key+":"+r.Secret, nameServers, glueIP)
}

// RegistrarOf is the registrar of the parent's Organization pool domains
// through client, its client of the pool-domain manager: nil when that client
// cannot set name servers.
func RegistrarOf(client any, key, secret string) provisioner.PoolZoneRegistrar {
	setter, ok := client.(NameServerSetter)
	if !ok {
		return nil
	}
	return Registrar{PDM: setter, Key: key, Secret: secret}
}
