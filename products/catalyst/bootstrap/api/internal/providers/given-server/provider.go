// Package givenserver is the providers.CloudProvider adapter of the pack
// given-server (infra/providers/given-server): a whole Sovereign on one server
// that its owner has already. No cloud is asked for anything.
//
// Architectural role: adapter (Ports + Adapters), and the anti-corruption
// layer between the engine, which thinks in clouds, and one machine. The
// module makes no resource; it plans the first-boot document. This package
// does the rest over SSH, and lets the first-boot program of the node content
// do every change (core/cmd/sovereign-ops/internal/firstboot):
//
//	Preflight   machine-check: a look that changes nothing. A machine that
//	            does not fit is refused before the plan, with the repair.
//	PostApply   machine-prepare, machine-content, then the first boot.
//	Wipe        machine-remove, then tofu destroy. The owner's data stays.
//
// Each act may be run again: the program keeps a record on the machine and
// goes on where a broken run stopped.
//
// The owner's key is written nowhere: TfVars leaves it out, so it is in no
// variables file and in no state, and no error text holds it. It stays in the
// memory of the engine, in the request of the deployment, because a retry
// needs it: until the installation is handed over or the engine restarts.
package givenserver

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers/outbound"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// Name is the pack name: infra/providers/given-server and this folder.
const Name = "given-server"

// outputDocument is the module output that holds the first-boot document of
// each region.
const outputDocument = "first_boot_document"

// The room the machine needs beside what the flavor of the profile says: on
// the disk of the system and, together, on the disks for the data.
const (
	minimumRootGiB  = 60
	minimumDisksGiB = 500
)

// tfInputs are the module inputs that carry one credential field each. The
// region and the two keys of the object store are not here: the engine reads
// them from the same fields and writes them itself.
var tfInputs = map[string]string{
	"object_storage_endpoint": fieldEndpoint,
	"object_storage_bucket":   fieldBucket,
}

// Provider implements providers.CloudProvider for this pack.
type Provider struct {
	// A test replaces these: the engine's Destroy, the pinned node
	// content and the effective cloud profile of an installation.
	destroy func(ctx context.Context, req provisioner.Request, events chan<- provisioner.Event) error
	content func() (*content, error)
	profile func(installation string) (*cloudprofile.Profile, error)
	// storeTLS is the trust of the owner's object store; nil is the system's.
	storeTLS *tls.Config
	// lookup finds the addresses of a name; nil is the system's.
	lookup func(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// New returns a ready-to-use adapter. Cheap; no I/O.
func New() *Provider {
	return &Provider{
		destroy: func(ctx context.Context, req provisioner.Request, events chan<- provisioner.Event) error {
			return provisioner.New().Destroy(ctx, req, events)
		},
		content: pinnedContent,
		profile: func(installation string) (*cloudprofile.Profile, error) {
			return provisioner.EffectiveProfile(Name, installation)
		},
	}
}

// init registers the adapter, so providers.Get("given-server") returns it.
func init() {
	providers.RegisterProvider(Name, New())
}

var (
	_ providers.CloudProvider  = (*Provider)(nil)
	_ providers.Preflighter    = (*Provider)(nil)
	_ providers.PostApplier    = (*Provider)(nil)
	_ providers.LivenessProber = (*Provider)(nil)
	_ providers.KeyProber      = (*Provider)(nil)
	_ providers.KeptVolumes    = (*Provider)(nil)
	_ providers.MachineNamer   = (*Provider)(nil)
	_ providers.AddressNamer   = (*Provider)(nil)

	_ providers.ObjectStorageNamer = (*Provider)(nil)
)

// Name returns the pack name.
func (p *Provider) Name() string { return Name }

// Normalize fills the defaults of the profile and refuses, on its field, what
// one server can not be: more than one region, a worker, an address that is
// none, a disk without a lasting name, a key that can not be read. It does not
// call the server.
func (p *Provider) Normalize(spec *providers.ProvisionSpec, profile *cloudprofile.Profile) error {
	if profile == nil {
		return &providers.FieldError{Field: "provider", Message: "no cloud profile"}
	}
	if len(spec.Regions) != 1 {
		return &providers.FieldError{Field: "regions", Message: "one server is one region: give exactly one"}
	}
	ps, r := profile.Spec, &spec.Regions[0]
	if r.CloudRegion == "" && len(ps.Regions) > 0 {
		r.CloudRegion = ps.Regions[0].Code
	}
	if r.Code == "" {
		r.Code = r.CloudRegion
	}
	at := slices.IndexFunc(ps.Regions, func(x cloudprofile.Region) bool { return x.Code == r.CloudRegion })
	if at >= 0 && r.Zone == "" {
		r.Zone = ps.Regions[at].DefaultZone
	}
	if d := ps.Compute.Defaults; d != nil {
		if r.ControlPlaneSize == "" {
			r.ControlPlaneSize = d.ControlPlaneFlavor
		}
		if r.WorkerSize == "" {
			r.WorkerSize = d.WorkerFlavor
		}
	}
	if err := providers.CheckCredentials(spec, profile); err != nil {
		return err
	}
	if err := providers.CheckRegions(spec, profile); err != nil {
		return err
	}
	switch {
	case at < 0:
		return &providers.FieldError{Field: "regions[0].cloudRegion", Message: fmt.Sprintf("%q is not a region of the cloud profile %q", r.CloudRegion, profile.Metadata.Name)}
	case !slices.Contains(ps.Regions[at].Zones, r.Zone):
		return &providers.FieldError{Field: "regions[0].zone", Message: fmt.Sprintf("%q is not a zone of the region %q", r.Zone, r.CloudRegion)}
	case flavor(profile, r.ControlPlaneSize) == nil:
		return &providers.FieldError{Field: "regions[0].controlPlaneSize", Message: fmt.Sprintf("%q is not a control-plane flavor of the cloud profile %q", r.ControlPlaneSize, profile.Metadata.Name)}
	case r.WorkerCount != 0:
		return &providers.FieldError{Field: "regions[0].workerCount", Message: "the one server is control plane and worker: give no workers"}
	}
	s, err := parseServer(spec.Creds)
	if err != nil {
		return err
	}
	// dial checks again; here the owner reads it on the field.
	if err := outbound.Check(context.Background(), s.address); errors.Is(err, outbound.ErrRefused) {
		return bad(fieldAddress, "is not the address of another machine")
	} else if err != nil {
		return err
	}
	if s.nodeIP.IsLoopback() || s.nodeIP.IsUnspecified() || s.nodeIP.IsMulticast() || s.nodeIP.IsLinkLocalUnicast() {
		return bad(fieldNodeIP, "is not an address of the server in its network")
	}
	// The record of a deployment holds the marker in place of the key.
	if spec.Creds.Get(fieldKey) != provisioner.RedactedMarker {
		if _, err := parseKey(spec.Creds.Get(fieldKey)); err != nil {
			return err
		}
	}
	return s.checkStore(spec.Creds, ps.ObjectStorage.Inside, spec.SovereignFQDN)
}

// flavor is the control-plane flavor of that name; nil when there is none.
func flavor(profile *cloudprofile.Profile, name string) *cloudprofile.Flavor {
	for i, f := range profile.Spec.Compute.Flavors {
		if f.Name == name && slices.Contains(f.Roles, "control-plane") {
			return &profile.Spec.Compute.Flavors[i]
		}
	}
	return nil
}

// TfVars returns the inputs of the module that belong to this pack: the
// object store for the backups, the machine per region and the driver of the
// storage class. server_key is not among them, here or anywhere.
//
// A nil profile writes the credential inputs alone: the engine calls TfVars
// with marked credentials and no profile to learn which input carries which
// credential.
func (p *Provider) TfVars(spec providers.ProvisionSpec, profile *cloudprofile.Profile) (map[string]any, error) {
	vars := map[string]any{}
	for input, field := range tfInputs {
		if v := strings.TrimSpace(spec.Creds.Get(field)); v != "" {
			vars[input] = v
		}
	}
	if profile == nil {
		return vars, nil
	}
	driver := strings.TrimSpace(profile.Spec.Storage.Driver)
	if driver == "" {
		return nil, fmt.Errorf("cloud profile %q has no spec.storage.driver", profile.Metadata.Name)
	}
	vars["storage_driver"] = driver
	s, err := parseServer(spec.Creds)
	if err != nil {
		return nil, err
	}
	servers := map[string]any{}
	for _, r := range spec.Regions {
		servers[r.Code] = map[string]any{
			"address":      s.address.String(),
			"node_ip":      s.nodeIP.String(),
			"pod_cidr":     s.podCIDR,
			"service_cidr": s.serviceCIDR,
		}
	}
	vars["servers"] = servers
	return vars, nil
}

// BucketNameForDeployment names the bucket in the store of the kit; a store
// outside the server has the bucket its owner named. The engine wants a name
// for every deployment.
func (p *Provider) BucketNameForDeployment(sovereignFQDN, deploymentID string) string {
	name, id := p.BucketNamePrefixForSovereign(sovereignFQDN), deploymentID
	if len(id) > 8 {
		id = id[:8]
	}
	if most := 63 - len(id) - 1; len(name) > most {
		name = name[:most]
	}
	return strings.TrimRight(name, "-") + "-" + id
}

// BucketNamePrefixForSovereign is the part of the name every deployment of
// the Sovereign shares.
func (p *Provider) BucketNamePrefixForSovereign(sovereignFQDN string) string {
	return "catalyst-" + strings.ReplaceAll(strings.ToLower(strings.TrimSpace(sovereignFQDN)), ".", "-")
}

// plan is the machine plan of the first-boot program
// (core/cmd/sovereign-ops/internal/firstboot/given-machine.schema.json).
type plan struct {
	Installation      string   `json:"installation"`
	Architecture      string   `json:"architecture"`
	NodeIP            string   `json:"nodeIP"`
	ClusterCIDR       string   `json:"clusterCIDR"`
	ServiceCIDR       string   `json:"serviceCIDR"`
	Disks             []string `json:"disks"`
	NameServers       []string `json:"nameServers,omitempty"`
	SELinuxPermissive bool     `json:"selinuxPermissive,omitempty"`
	Minimum           struct {
		CPUs      int `json:"cpus"`
		MemoryMiB int `json:"memoryMiB"`
		RootGiB   int `json:"rootGiB"`
		DisksGiB  int `json:"disksGiB"`
	} `json:"minimum"`
}

// site is one machine with the first-boot program brought onto it.
type site struct {
	*machine
	program string
	content *content
	layer   string
	plan    []byte
	drop    func()
}

func (s *site) close() {
	s.drop()
	s.machine.close()
}

// enter opens the connection and brings the pinned first-boot program onto
// the machine, into a folder that goes with the connection.
func (p *Provider) enter(ctx context.Context, spec providers.ProvisionSpec, progress func(string)) (*site, error) {
	if len(spec.Regions) != 1 {
		return nil, errors.New("one server is one region")
	}
	given, err := parseServer(spec.Creds)
	if err != nil {
		return nil, err
	}
	profile, err := p.profile(spec.Installation)
	if err != nil {
		return nil, err
	}
	size := flavor(profile, spec.Regions[0].ControlPlaneSize)
	if size == nil {
		return nil, fmt.Errorf("%q is not a control-plane flavor of the cloud profile %q", spec.Regions[0].ControlPlaneSize, profile.Metadata.Name)
	}
	c, err := p.content()
	if err != nil {
		return nil, err
	}
	l, err := given.login(spec.Creds)
	if err != nil {
		return nil, err
	}
	m, err := dial(ctx, l)
	if err != nil {
		return nil, err
	}
	s := &site{machine: m, content: c, drop: func() {}}
	arch, err := m.architecture(ctx)
	if err == nil {
		err = m.mayBeRoot(ctx)
	}
	if err == nil {
		s.layer, err = c.layer(ctx, arch)
	}
	if err != nil {
		s.close()
		return nil, err
	}
	w := plan{
		Installation: spec.DeploymentID, Architecture: arch, NodeIP: given.nodeIP.String(),
		ClusterCIDR: given.podCIDR, ServiceCIDR: given.serviceCIDR,
		Disks: given.disks, NameServers: given.nameServers, SELinuxPermissive: given.permissive,
	}
	w.Minimum.CPUs, w.Minimum.MemoryMiB = size.VCPU, int(size.MemoryGiB*1024)
	w.Minimum.RootGiB, w.Minimum.DisksGiB = minimumRootGiB, minimumDisksGiB
	if s.plan, err = json.Marshal(w); err != nil {
		s.close()
		return nil, err
	}
	progress("the server answers; bringing the first-boot program of the node content " + c.version + " onto it")
	program, drop, err := m.bring(ctx, func(w io.Writer) error { return c.program(ctx, s.layer, w) })
	if err != nil {
		s.close()
		return nil, err
	}
	s.program, s.drop = program, drop
	return s, nil
}

// withPlan runs an action that reads the machine plan.
func (s *site) withPlan(ctx context.Context, action string) (answer, error) {
	return s.act(ctx, s.program, []string{action, "--plan=-"}, strings.NewReader(string(s.plan)))
}

// Preflight looks at the server before anything is planned. It changes nothing:
// a server that does not fit is refused with every reason and its repair.
func (p *Provider) Preflight(ctx context.Context, in providers.PreflightInput) (providers.PreflightResult, error) {
	progress := said(in.Progress)
	if err := p.checkStoreName(ctx, in.Spec.Creds); err != nil {
		return providers.PreflightResult{}, err
	}
	s, err := p.enter(ctx, in.Spec, progress)
	if err != nil {
		return providers.PreflightResult{}, err
	}
	defer s.close()
	a, err := s.withPlan(ctx, "machine-check")
	a.tell(progress)
	if err != nil {
		return providers.PreflightResult{}, err
	}
	progress("the server fits; nothing was changed on it")
	return providers.PreflightResult{}, nil
}

// PostApply makes the server fit, lays the node content onto it and boots it
// with the document the module planned. A run that broke off is finished by
// the next one. When the server needs its one restart, the run ends with that
// word; its owner restarts his server, not this program.
func (p *Provider) PostApply(ctx context.Context, in providers.PostApplyInput) (providers.PostApplyResult, error) {
	done := providers.PostApplyResult{}
	progress := said(in.Progress)
	document, err := bootDocument(in)
	if err != nil {
		return done, err
	}
	s, err := p.enter(ctx, in.Spec, progress)
	if err != nil {
		return done, err
	}
	defer s.close()
	a, err := s.withPlan(ctx, "machine-prepare")
	a.tell(progress)
	if err != nil {
		return done, err
	}
	switch end := a.ended(); {
	case strings.HasPrefix(end, "restart-needed"):
		return done, errors.New("the server is prepared and needs one restart: restart it, wait until it answers, and retry this installation; it goes on where it stopped")
	case !strings.HasPrefix(end, "ready"):
		return done, fmt.Errorf("machine-prepare ended with %q and not with ready", end)
	}
	progress("the server is ready; laying the node content " + s.content.version + " onto it")
	layer, err := s.content.open(ctx, s.layer)
	if err != nil {
		return done, err
	}
	defer func() { _ = layer.Close() }()
	if a, err = s.act(ctx, s.program, []string{"machine-content", "--want=" + s.content.version, "--layer-sha256=" + strings.TrimPrefix(s.layer, "sha256:")}, layer); err != nil {
		return done, err
	}
	if !strings.HasPrefix(a.ended(), "content-ready") {
		return done, fmt.Errorf("machine-content ended with %q and not with content-ready", a.ended())
	}
	progress("the first boot of the Sovereign begins")
	if _, err = s.act(ctx, programOnMachine, []string{"run", "--document-file=-"}, strings.NewReader(document)); err != nil {
		return done, err
	}
	progress("the first boot of the Sovereign ended well")
	return done, nil
}

// bootDocument is the document of the one region. It holds the
// installation's secrets, so no error repeats a part of it.
func bootDocument(in providers.PostApplyInput) (string, error) {
	if len(in.Spec.Regions) != 1 {
		return "", errors.New("one server is one region")
	}
	docs, _ := in.Outputs[outputDocument].(map[string]any)
	doc, _ := docs[in.Spec.Regions[0].Code].(string)
	if doc == "" {
		return "", fmt.Errorf("the engine handed over no output %s for the region %q, so the server can not be booted; nothing was changed on it", outputDocument, in.Spec.Regions[0].Code)
	}
	return doc, nil
}

func said(progress func(string)) func(string) {
	if progress == nil {
		return func(string) {}
	}
	return progress
}

// connect opens a connection with creds alone.
func connect(ctx context.Context, creds providers.ProviderCreds) (*machine, server, error) {
	s, err := parseServer(creds)
	if err != nil {
		return nil, s, err
	}
	l, err := s.login(creds)
	if err != nil {
		return nil, s, err
	}
	m, err := dial(ctx, l)
	return m, s, err
}

// ValidateCreds logs in to the server and asks whether the user may act as root.
func (p *Provider) ValidateCreds(ctx context.Context, creds providers.ProviderCreds) error {
	m, _, err := connect(ctx, creds)
	if err != nil {
		return err
	}
	defer m.close()
	return m.mayBeRoot(ctx)
}

// ProbeKey implements providers.KeyProber: false only when the server itself
// answered that the key is not let in.
func (p *Provider) ProbeKey(ctx context.Context, creds providers.ProviderCreds) (bool, error) {
	m, _, err := connect(ctx, creds)
	if errors.Is(err, errRefusedKey) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	m.close()
	return true, nil
}

// installed reads whether the deployment is on the server: its cluster, and
// not data that was kept.
func installed(ctx context.Context, m *machine, deploymentID string) (*record, error) {
	if strings.TrimSpace(deploymentID) == "" {
		return nil, errors.New("the deployment id is needed to find a deployment on the server")
	}
	r, err := m.record(ctx)
	if err != nil || r == nil || r.Kept || r.Installation != deploymentID {
		return nil, err
	}
	return r, nil
}

// HasLiveInfrastructure implements providers.LivenessProber. An error comes
// with true, so nobody reads "not seen" as "gone".
func (p *Provider) HasLiveInfrastructure(ctx context.Context, deploymentID, _ string, creds providers.ProviderCreds) (bool, error) {
	m, _, err := connect(ctx, creds)
	if err != nil {
		return true, err
	}
	defer m.close()
	r, err := installed(ctx, m, deploymentID)
	return r != nil || err != nil, err
}

// ListServers names the one server while the deployment is on it.
func (p *Provider) ListServers(ctx context.Context, deploymentID, sovereignFQDN string, creds providers.ProviderCreds) ([]providers.ServerInfo, error) {
	m, s, err := connect(ctx, creds)
	if err != nil {
		return nil, err
	}
	defer m.close()
	r, err := installed(ctx, m, deploymentID)
	if err != nil || r == nil {
		return []providers.ServerInfo{}, err
	}
	return []providers.ServerInfo{{
		ID: s.address.String(), Name: sovereignFQDN, Status: "running",
		PublicIP: s.address.String(), PrivateIP: r.NodeIP, Labels: map[string]string{"role": "control-plane"},
	}}, nil
}

// VolumesStay: the disks are the owner's, so the engine deletes no volume
// claim before Wipe, and machine-remove without --erase-data keeps the data.
func (p *Provider) VolumesStay() {}

// AddressFields: the owner names the server that this adapter connects to.
func (p *Provider) AddressFields() []string { return []string{fieldAddress} }

// MachineFields: the address and the host key are the server. A wipe that
// names another one would find nothing there and call this one removed.
func (p *Provider) MachineFields() []string { return []string{fieldAddress, fieldHostKey} }

// Wipe takes the cluster off the server and, only when that ended well, ends
// the deployment's OpenTofu state. The engine forgets a deployment whose state
// is destroyed, so a server that does not answer, a missing key or anything
// left there destroys nothing and the wipe can be asked again. The data of
// the volumes and the key that opens the secret store stay: they are the
// owner's, and the last words of the progress say how he erases them. Another
// installation on the server is not touched.
func (p *Provider) Wipe(ctx context.Context, spec providers.WipeSpec, progress func(msg string)) (*providers.WipeResult, error) {
	progress = said(progress)
	if strings.TrimSpace(spec.DeploymentID) == "" || strings.TrimSpace(spec.SovereignFQDN) == "" {
		return nil, errors.New("given-server: the Sovereign FQDN and the deployment id are both required for a wipe")
	}
	out := &providers.WipeResult{DeploymentID: spec.DeploymentID, SovereignFQDN: spec.SovereignFQDN, ProviderPurge: map[string][]string{}}

	removed, err := p.removeCluster(ctx, spec, progress)
	if err != nil {
		out.Errors = append(out.Errors, "take the cluster off the server: "+err.Error())
		out.ResidualOrphans = map[string][]string{"servers": {spec.Creds.Get(fieldAddress)}}
		out.KindsNotRead, out.NotEmpty = []string{clusterKind}, true
		out.WipedAt = time.Now().UTC()
		return out, nil
	}
	// machine-remove looked for what is left, or the server's record says that
	// nothing of the deployment is on it. The cluster is all a server can hold.
	out.VerifiedZeroOrphans, out.KindsRead = true, []string{clusterKind}
	if removed {
		out.ProviderPurge[clusterKind] = []string{spec.SovereignFQDN}
	}

	// The engine's request can be written down; the key is not in it.
	creds := maps.Clone(spec.Creds.Raw)
	delete(creds, fieldKey)
	events, done := make(chan provisioner.Event, 32), make(chan struct{})
	go func() {
		defer close(done)
		for ev := range events {
			progress("tofu: " + ev.Message)
		}
	}()
	err = p.destroy(ctx, provisioner.Request{
		Provider: Name, DeploymentID: spec.DeploymentID, SovereignFQDN: spec.SovereignFQDN,
		Recorded: &spec.Recorded, Credentials: creds,
	}, events)
	close(events)
	<-done
	if err != nil {
		out.Errors = append(out.Errors, "tofu destroy: "+err.Error())
	} else {
		out.TofuDestroyed = true
	}
	out.WipedAt = time.Now().UTC()
	return out, nil
}

// clusterKind is the one kind that can be left on a given server.
const clusterKind = "clusters"

// removeCluster runs machine-remove, which looks for itself what is left and
// fails when anything is. false: the deployment was not on the server.
func (p *Provider) removeCluster(ctx context.Context, spec providers.WipeSpec, progress func(string)) (bool, error) {
	m, _, err := connect(ctx, spec.Creds)
	if err != nil {
		return false, err
	}
	defer m.close()
	r, err := installed(ctx, m, spec.DeploymentID)
	if err != nil {
		return false, err
	}
	if r == nil {
		progress("nothing of this deployment is on the server")
		return false, nil
	}
	program := programOnMachine
	if _, _, err := m.run(ctx, m.sudo+"test -x "+programOnMachine, nil); err != nil {
		// The run broke off before the node content was laid down.
		c, err := p.content()
		if err != nil {
			return false, err
		}
		arch, err := m.architecture(ctx)
		if err != nil {
			return false, err
		}
		layer, err := c.layer(ctx, arch)
		if err != nil {
			return false, err
		}
		brought, drop, err := m.bring(ctx, func(w io.Writer) error { return c.program(ctx, layer, w) })
		if err != nil {
			return false, err
		}
		defer drop()
		program = brought
	}
	a, err := m.act(ctx, program, []string{"machine-remove", "--installation=" + spec.DeploymentID}, nil)
	a.tell(progress)
	if err != nil {
		return false, err
	}
	if !strings.HasPrefix(a.ended(), "removed") {
		return false, fmt.Errorf("machine-remove ended with %q and not with removed", a.ended())
	}
	progress(a.ended())
	return true, nil
}
