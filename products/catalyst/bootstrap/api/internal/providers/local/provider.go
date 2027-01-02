// Package local is the providers.CloudProvider adapter of the local provider
// pack (infra/providers/local): every machine of a Sovereign is a privileged
// container on one host, started by the module through the host's container
// engine (the machine driver). No cloud account is used. The pack is the
// hermetic environment of the conformance proof on a CI runner.
//
// Architectural role: adapter (Ports + Adapters). The engine and the handlers
// speak the port of package providers; this package answers it for the local
// pack. It holds the six required methods and two capabilities,
// providers.LivenessProber and providers.IdentityManager (identity.go, which
// includes providers.KeyProber), and no other.
//
// Every value of the pack comes from its cloud profile
// (infra/providers/local/profile.yaml): the regions, zones, flavors and
// their defaults, and the driver of the default storage class, which TfVars
// writes as the module input storage_driver. The adapter writes none of them
// as a literal.
//
// What the module creates for one deployment carries one name prefix,
// namePrefix below (local.name_prefix of infra/providers/local/main.tf):
// the machines, the machine network and the machine volumes. ListServers,
// HasLiveInfrastructure and the sweep of Wipe find them by that prefix.
package local

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// Name is the pack name: infra/providers/local and this folder.
const Name = "local"

// Credential field and module inputs of the pack.
const (
	// credRunnerSocket is the one credential field of the profile, the
	// address of the machine driver. It is not secret.
	credRunnerSocket = "runner_socket"
	// varRunnerSocket and varStorageDriver are inputs of the module
	// infra/providers/local that belong to this pack alone.
	varRunnerSocket  = "runner_socket"
	varStorageDriver = "storage_driver"
	// defaultRunnerSocket is the default of the module input runner_socket
	// (infra/providers/local/variables.tf): the address the machine driver
	// is reached at when the credential field is empty.
	defaultRunnerSocket = "unix:///var/run/docker.sock"
)

// Flavor roles of the cloud profile.
const (
	roleControlPlane = "control-plane"
	roleWorker       = "worker"
)

// Provider implements providers.CloudProvider for the local pack.
type Provider struct {
	// destroy runs `tofu destroy` of one deployment. New sets it to the
	// engine's Destroy; a test replaces it.
	destroy func(ctx context.Context, req provisioner.Request, events chan<- provisioner.Event) error
	// engine returns the client of the machine driver at addr. A test
	// replaces it.
	engine func(addr string) (*engine, error)
}

// New returns a ready-to-use adapter. Cheap; no I/O.
func New() *Provider {
	return &Provider{
		destroy: func(ctx context.Context, req provisioner.Request, events chan<- provisioner.Event) error {
			return provisioner.New().Destroy(ctx, req, events)
		},
		engine: newEngine,
	}
}

// init registers the adapter, so providers.Get("local") returns it.
func init() {
	providers.RegisterProvider(Name, New())
}

var (
	_ providers.CloudProvider  = (*Provider)(nil)
	_ providers.LivenessProber = (*Provider)(nil)
	_ providers.AddressNamer   = (*Provider)(nil)
)

// Name returns the pack name.
func (p *Provider) Name() string { return Name }

// Normalize fills the defaults of the profile into spec and checks every
// value against it. A region without a cloud region gets the first region of
// the profile, without a code its cloud region, without a zone the default
// zone of its cloud region, and without a flavor the profile's default flavor
// of the role. It then refuses, as a *providers.FieldError: a required
// credential that is missing, more regions or cloud regions than the
// profile's capabilities allow, a cloud region or zone the profile does not
// list, and a flavor the profile does not list for its role (the worker
// flavor only when the region has workers). It does not call the machine
// driver.
func (p *Provider) Normalize(spec *providers.ProvisionSpec, profile *cloudprofile.Profile) error {
	if profile == nil {
		return &providers.FieldError{Field: "provider", Message: "no cloud profile"}
	}
	if len(spec.Regions) == 0 {
		return &providers.FieldError{Field: "regions", Message: "at least one region is required"}
	}
	ps := profile.Spec
	for i := range spec.Regions {
		r := &spec.Regions[i]
		if r.CloudRegion == "" && len(ps.Regions) > 0 {
			r.CloudRegion = ps.Regions[0].Code
		}
		if r.Code == "" {
			r.Code = r.CloudRegion
		}
		if pr, ok := profileRegion(ps.Regions, r.CloudRegion); ok && r.Zone == "" {
			r.Zone = pr.DefaultZone
		}
		if d := ps.Compute.Defaults; d != nil {
			if r.ControlPlaneSize == "" {
				r.ControlPlaneSize = d.ControlPlaneFlavor
			}
			if r.WorkerSize == "" {
				r.WorkerSize = d.WorkerFlavor
			}
		}
	}
	if err := providers.CheckCredentials(spec, profile); err != nil {
		return err
	}
	if err := providers.CheckRegions(spec, profile); err != nil {
		return err
	}
	for i, r := range spec.Regions {
		pr, ok := profileRegion(ps.Regions, r.CloudRegion)
		if !ok {
			return &providers.FieldError{Field: fmt.Sprintf("regions[%d].cloudRegion", i), Message: fmt.Sprintf("%q is not a region of the cloud profile %q", r.CloudRegion, profile.Metadata.Name)}
		}
		if !slices.Contains(pr.Zones, r.Zone) {
			return &providers.FieldError{Field: fmt.Sprintf("regions[%d].zone", i), Message: fmt.Sprintf("%q is not a zone of the region %q of the cloud profile %q", r.Zone, r.CloudRegion, profile.Metadata.Name)}
		}
		if !hasFlavor(ps.Compute.Flavors, r.ControlPlaneSize, roleControlPlane) {
			return &providers.FieldError{Field: fmt.Sprintf("regions[%d].controlPlaneSize", i), Message: fmt.Sprintf("%q is not a %s flavor of the cloud profile %q", r.ControlPlaneSize, roleControlPlane, profile.Metadata.Name)}
		}
		if r.WorkerCount > 0 && !hasFlavor(ps.Compute.Flavors, r.WorkerSize, roleWorker) {
			return &providers.FieldError{Field: fmt.Sprintf("regions[%d].workerSize", i), Message: fmt.Sprintf("%q is not a %s flavor of the cloud profile %q", r.WorkerSize, roleWorker, profile.Metadata.Name)}
		}
	}
	return checkSocket(context.Background(), runnerSocket(spec.Creds))
}

// AddressFields: the caller names the machine driver that this adapter
// connects to.
func (p *Provider) AddressFields() []string { return []string{credRunnerSocket} }

// profileRegion returns the region of regions whose code is code.
func profileRegion(regions []cloudprofile.Region, code string) (cloudprofile.Region, bool) {
	for _, r := range regions {
		if r.Code == code {
			return r, true
		}
	}
	return cloudprofile.Region{}, false
}

// hasFlavor reports whether flavors holds a flavor named name with role.
func hasFlavor(flavors []cloudprofile.Flavor, name, role string) bool {
	for _, f := range flavors {
		if f.Name == name && slices.Contains(f.Roles, role) {
			return true
		}
	}
	return false
}

// TfVars returns the inputs of the module that belong to this pack (class 3
// of module contract version 1): runner_socket, the address of the machine
// driver, from the credential field of that name when it is set (the module
// default applies otherwise), and storage_driver, the driver of the default
// storage class, from spec.storage.driver of the profile.
//
// A nil profile writes the credential input alone: the wipe handler calls
// TfVars with marked credentials and no profile to learn which input carries
// which credential (handler/wipe.go, workdirCredentials).
func (p *Provider) TfVars(spec providers.ProvisionSpec, profile *cloudprofile.Profile) (map[string]any, error) {
	vars := map[string]any{}
	if s := strings.TrimSpace(spec.Creds.Get(credRunnerSocket)); s != "" {
		vars[varRunnerSocket] = s
	}
	if profile == nil {
		return vars, nil
	}
	driver := strings.TrimSpace(profile.Spec.Storage.Driver)
	if driver == "" {
		return nil, fmt.Errorf("cloud profile %q has no spec.storage.driver", profile.Metadata.Name)
	}
	vars[varStorageDriver] = driver
	return vars, nil
}

// runnerSocket is the address of the machine driver in creds, or the module
// default when the field is empty.
func runnerSocket(creds providers.ProviderCreds) string {
	if s := strings.TrimSpace(creds.Get(credRunnerSocket)); s != "" {
		return s
	}
	return defaultRunnerSocket
}

// namePrefix is local.name_prefix of infra/providers/local/main.tf:
// "catalyst-" + the FQDN with every dot replaced by a dash + "-" + the
// first eight characters of the deployment id. Every machine, the machine
// network and every machine volume of the deployment start with it. It
// refuses an empty FQDN or deployment id: a prefix without them would match
// the objects of other deployments.
func namePrefix(sovereignFQDN, deploymentID string) (string, error) {
	fqdn, id := strings.TrimSpace(sovereignFQDN), strings.TrimSpace(deploymentID)
	if fqdn == "" || id == "" {
		return "", errors.New("local: the Sovereign FQDN and the deployment id are both required to find the machines of a deployment")
	}
	if r := []rune(id); len(r) > 8 {
		id = string(r[:8])
	}
	return "catalyst-" + strings.ReplaceAll(fqdn, ".", "-") + "-" + id, nil
}

// machineName matches the part of a machine name after the prefix and its
// dash: the region code, then cp<n> for a control-plane machine or w<n> for a
// worker (local.control_planes and local.workers of the module).
var machineName = regexp.MustCompile(`^(.+)-(cp|w)[0-9]+$`)

// ValidateCreds checks that the machine driver at the address of creds
// answers its ping.
func (p *Provider) ValidateCreds(ctx context.Context, creds providers.ProviderCreds) error {
	addr := runnerSocket(creds)
	e, err := p.engine(addr)
	if err != nil {
		return err
	}
	if err := e.ping(ctx); err != nil {
		return fmt.Errorf("local: the machine driver at %s does not answer: %w", addr, err)
	}
	return nil
}

// ListServers lists the machines of one deployment: every container whose
// name starts with the deployment's prefix and a dash, sorted by name.
// Region is the region code in the machine name, PrivateIP the address on
// the deployment's machine network, and the label role is control-plane or
// worker. PublicIP stays empty: no machine has an address outside the host.
// An error of the machine driver is returned as it is, never an empty list.
func (p *Provider) ListServers(ctx context.Context, deploymentID, sovereignFQDN string, creds providers.ProviderCreds) ([]providers.ServerInfo, error) {
	prefix, err := namePrefix(sovereignFQDN, deploymentID)
	if err != nil {
		return nil, err
	}
	e, err := p.engine(runnerSocket(creds))
	if err != nil {
		return nil, err
	}
	machines, err := e.containers(ctx, prefix+"-")
	if err != nil {
		return nil, err
	}
	out := make([]providers.ServerInfo, 0, len(machines))
	for _, m := range machines {
		s := providers.ServerInfo{ID: m.ID, Name: m.Name, Status: serverStatus(m.State), PrivateIP: m.Networks[prefix], Labels: map[string]string{}}
		if g := machineName.FindStringSubmatch(strings.TrimPrefix(m.Name, prefix+"-")); g != nil {
			s.Region = g[1]
			s.Labels["role"] = map[string]string{"cp": roleControlPlane, "w": roleWorker}[g[2]]
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// serverStatus maps the state of a container to the states of
// providers.ServerInfo. A state it does not know is "error".
func serverStatus(state string) string {
	switch state {
	case "running":
		return "running"
	case "created", "restarting":
		return "creating"
	case "removing":
		return "deleting"
	case "exited", "paused":
		return "stopped"
	default:
		return "error"
	}
}

// HasLiveInfrastructure implements providers.LivenessProber: true when the
// machine driver holds a machine, the machine network or a machine volume
// of the deployment. An error of the machine driver is returned with true,
// so a caller never reads an answer it could not see as "gone".
func (p *Provider) HasLiveInfrastructure(ctx context.Context, deploymentID, sovereignFQDN string, creds providers.ProviderCreds) (bool, error) {
	prefix, err := namePrefix(sovereignFQDN, deploymentID)
	if err != nil {
		return true, err
	}
	e, err := p.engine(runnerSocket(creds))
	if err != nil {
		return true, err
	}
	left, err := e.leftovers(ctx, prefix)
	if err != nil {
		return true, err
	}
	return left.count() > 0, nil
}

// Wipe removes everything of one deployment from the machine driver:
//  1. `tofu destroy` of the deployment's working directory, through the
//     engine's Destroy;
//  2. the sweep: every machine, the machine network and every machine volume
//     of the deployment's prefix that is still there is removed, so a destroy
//     that could not run (no working directory, a variables file it cannot
//     use) leaves nothing behind;
//  3. the verification: a new listing by the prefix; VerifiedZeroOrphans is
//     true only when it finds nothing.
//
// The pack has no object storage outside its machines, so no bucket is
// purged. Objects of other deployments never carry the prefix, so
// spec.ProtectedIDs needs no further check. An empty FQDN or deployment id
// is refused before anything runs.
func (p *Provider) Wipe(ctx context.Context, spec providers.WipeSpec, progress func(msg string)) (*providers.WipeResult, error) {
	if progress == nil {
		progress = func(string) {}
	}
	prefix, err := namePrefix(spec.SovereignFQDN, spec.DeploymentID)
	if err != nil {
		return nil, err
	}
	addr := runnerSocket(spec.Creds)
	// `tofu destroy` connects before this package does.
	if err := checkSocket(ctx, addr); err != nil {
		return nil, err
	}
	out := &providers.WipeResult{
		DeploymentID:  spec.DeploymentID,
		SovereignFQDN: spec.SovereignFQDN,
		ProviderPurge: map[string][]string{},
	}

	// Step 1: tofu destroy, with all that the wipe was given: no file holds a key.
	events := make(chan provisioner.Event, 32)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range events {
			progress("tofu: " + ev.Message)
		}
	}()
	derr := p.destroy(ctx, provisioner.Request{
		Provider:      Name,
		DeploymentID:  spec.DeploymentID,
		SovereignFQDN: spec.SovereignFQDN,
		Recorded:      &spec.Recorded,
		Credentials:   maps.Clone(spec.Creds.Raw),
	}, events)
	close(events)
	<-done
	if derr != nil {
		out.Errors = append(out.Errors, "tofu destroy: "+derr.Error())
	} else {
		out.TofuDestroyed = true
	}

	e, err := p.engine(addr)
	if err != nil {
		out.Errors = append(out.Errors, "sweep and verification not run: "+err.Error())
		out.NotEmpty = true
		out.KindsNotRead = leftovers{}.kinds()
		out.WipedAt = time.Now().UTC()
		return out, nil
	}

	// Step 2: the sweep.
	left, err := e.leftovers(ctx, prefix)
	if err != nil {
		out.Errors = append(out.Errors, "list the objects of "+prefix+": "+err.Error())
	} else {
		for _, kind := range left.kinds() {
			for _, obj := range left[kind] {
				if rerr := e.remove(ctx, kind, obj.id); rerr != nil {
					out.Errors = append(out.Errors, fmt.Sprintf("remove %s %s: %v", kindSingular[kind], obj.name, rerr))
					continue
				}
				progress(fmt.Sprintf("removed %s %s", kindSingular[kind], obj.name))
				out.ProviderPurge[kind] = append(out.ProviderPurge[kind], obj.name)
			}
		}
	}

	// Step 3: the verification.
	left, err = e.leftovers(ctx, prefix)
	// The node image is no object of a deployment: every Sovereign of the driver
	// uses the same one, and the module keeps it on purpose (keep_locally).
	out.KindsRead = leftovers{}.kinds()
	if err != nil {
		out.KindsRead, out.KindsNotRead = nil, leftovers{}.kinds()
		out.Errors = append(out.Errors, "verify the wipe of "+prefix+": "+err.Error())
	} else if left.count() == 0 {
		out.VerifiedZeroOrphans = true
	} else {
		out.ResidualOrphans = left.names()
		out.Errors = append(out.Errors, fmt.Sprintf("%d object(s) of %s are still on the machine driver at %s after the wipe; see ResidualOrphans", left.count(), prefix, addr))
	}
	out.NotEmpty = !out.VerifiedZeroOrphans
	out.WipedAt = time.Now().UTC()
	return out, nil
}
