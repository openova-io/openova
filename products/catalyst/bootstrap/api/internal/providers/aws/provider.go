// Package aws is the providers.CloudProvider adapter of the AWS provider
// pack (infra/providers/aws), built as the second cloud's adapter is: the
// same port, the same inventory lister, and the request signing written here
// in Go (sigv4.go, Signature Version 4) with the standard library alone, so
// the API module takes no new dependency.
//
// Architectural role: adapter (Ports + Adapters). The engine and the handlers
// speak the port of package providers; this package answers it for the AWS
// pack. It holds the six required methods and three capabilities,
// providers.InventoryLister (inventory.go), providers.KeyProber (identity.go)
// and providers.OwnKeyManager (own_key.go). The identity mode of the pack is
// "supplied": the sovereign-admin brings the access key, so the adapter mints
// no identity and is no providers.IdentityManager.
//
// Every value of the pack comes from its cloud profile
// (infra/providers/aws/profile.yaml): the regions, zones, flavors and their
// defaults. The adapter writes none of them as a literal.
package aws

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// Name is the pack name: infra/providers/aws and this folder.
const Name = "aws"

// Credential fields of the profile; each is also the module input of the
// same name (infra/providers/aws/variables.tf).
const (
	credAccessKey = "aws_access_key"
	credSecretKey = "aws_secret_key"
)

// Flavor roles of the cloud profile.
const (
	roleControlPlane = "control-plane"
	roleWorker       = "worker"
)

// The one request ValidateCreds and ProbeKey send: GetCallerIdentity of the
// security token service, which every valid access key may call and which
// changes nothing.
const (
	stsRegion  = "us-east-1"
	stsService = "sts"
	stsQuery   = "Action=GetCallerIdentity&Version=2011-06-15"
)

// stsEndpoint is the global endpoint of the security token service.
const stsEndpoint = "https://sts.amazonaws.com"

// Provider implements providers.CloudProvider for the AWS pack.
type Provider struct {
	// destroy runs `tofu destroy` of one deployment. New sets it to the
	// engine's Destroy; a test replaces it.
	destroy func(ctx context.Context, req provisioner.Request, events chan<- provisioner.Event) error
	// client sends the signed requests. A test replaces it.
	client *http.Client
	// sts, iam, ec2 and autoscaling return the base address of the service; a
	// test points them at its own server.
	sts         func() string
	iam         func() string
	ec2         func(region string) string
	autoscaling func(region string) string
	// now is the clock the signatures are dated with.
	now func() time.Time
	// wait is the pause between two reads of the disk sweep (volumes.go) and of
	// the scaling groups (wipe_scaling_groups.go).
	wait func(ctx context.Context, d time.Duration) error
}

// New returns a ready-to-use adapter. Cheap; no I/O.
func New() *Provider {
	return &Provider{
		destroy: func(ctx context.Context, req provisioner.Request, events chan<- provisioner.Event) error {
			return provisioner.New().Destroy(ctx, req, events)
		},
		client:      &http.Client{Timeout: 30 * time.Second},
		sts:         func() string { return stsEndpoint },
		iam:         func() string { return iamEndpoint },
		ec2:         func(region string) string { return "https://ec2." + region + ".amazonaws.com" },
		autoscaling: func(region string) string { return "https://autoscaling." + region + ".amazonaws.com" },
		now:         time.Now,
		wait:        waitFor,
	}
}

// init registers the adapter, so providers.Get("aws") returns it.
func init() {
	providers.RegisterProvider(Name, New())
}

var _ providers.CloudProvider = (*Provider)(nil)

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
// flavor only when the region has workers). It does not call the cloud.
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
	return nil
}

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
// of module contract version 1): aws_access_key and aws_secret_key, the two
// credential fields, written verbatim. Every other input of the module has
// its default or is a common input of the contract.
//
// A nil profile writes the same: the wipe handler calls TfVars with marked
// credentials and no profile to learn which input carries which credential
// (handler/wipe.go, workdirCredentials).
func (p *Provider) TfVars(spec providers.ProvisionSpec, _ *cloudprofile.Profile) (map[string]any, error) {
	return map[string]any{
		credAccessKey: spec.Creds.Get(credAccessKey),
		credSecretKey: spec.Creds.Get(credSecretKey),
	}, nil
}

// credentialsOf returns the access key of creds, or an error naming the field
// that is empty.
func credentialsOf(creds providers.ProviderCreds) (credentials, error) {
	c := credentials{
		accessKey: strings.TrimSpace(creds.Get(credAccessKey)),
		secretKey: strings.TrimSpace(creds.Get(credSecretKey)),
	}
	switch {
	case c.accessKey == "":
		return credentials{}, fmt.Errorf("aws: the credential %s is empty", credAccessKey)
	case c.secretKey == "":
		return credentials{}, fmt.Errorf("aws: the credential %s is empty", credSecretKey)
	}
	return c, nil
}

// unreadKinds are the kinds the module makes and no wipe reads afterwards.
var unreadKinds = []string{"servers", "images", "load_balancers", "networks", "nat_gateways", "firewalls", "floating_ips", "keypairs", "other volumes", "s3_buckets", "users and roles"}

// Wipe removes the scaling groups and launch templates of the deployment's
// node pools (wipe_scaling_groups.go), runs its `tofu destroy`, looks for the
// groups and templates again and, when the destroy ended well, deletes the
// disks its storage driver made. The state of the destroy holds none of the
// three. A verification that nothing of any other kind is left is not written
// yet for this pack, so the result says so in Errors and VerifiedZeroOrphans
// stays false: the wipe handler keeps the workdir. A group, template or disk
// left, or a region that could not be read, sets DisksLeft: the handler then
// keeps the record too, and a retried wipe looks again. An empty FQDN or
// deployment id is refused before anything runs.
func (p *Provider) Wipe(ctx context.Context, spec providers.WipeSpec, progress func(msg string)) (*providers.WipeResult, error) {
	if progress == nil {
		progress = func(string) {}
	}
	if strings.TrimSpace(spec.SovereignFQDN) == "" || strings.TrimSpace(spec.DeploymentID) == "" {
		return nil, errors.New("aws: the Sovereign FQDN and the deployment id are both required to wipe a deployment")
	}
	out := &providers.WipeResult{
		DeploymentID:  spec.DeploymentID,
		SovereignFQDN: spec.SovereignFQDN,
		ProviderPurge: map[string][]string{},
	}
	// What this look leaves or cannot read, the one after the destroy finds.
	p.removeScaling(ctx, spec, out, progress, false)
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
		Credentials: map[string]string{
			credAccessKey: spec.Creds.Get(credAccessKey),
			credSecretKey: spec.Creds.Get(credSecretKey),
		},
	}, events)
	close(events)
	<-done
	if derr != nil {
		out.Errors = append(out.Errors, "tofu destroy: "+derr.Error(), "sweep of the storage driver's disks not run: the destroy did not end well")
	} else {
		out.TofuDestroyed = true
		out.DisksLeft = !p.sweepVolumes(ctx, spec, out, progress)
	}
	if !p.removeScaling(ctx, spec, out, progress, true) {
		out.DisksLeft = true
	}
	out.KindsNotRead = append(out.KindsNotRead, unreadKinds...)
	out.Errors = append(out.Errors, "verification not run: the aws adapter looks for scaling groups, launch templates and the storage driver's disks and reads no other kind, so the workdir is kept for a retried wipe")
	out.WipedAt = time.Now().UTC()
	return out, nil
}

// ListServers is not offered by this pack: the machines of a deployment are
// read by ListMachines (inventory.go) under the scope of its facts.
func (p *Provider) ListServers(context.Context, string, string, providers.ProviderCreds) ([]providers.ServerInfo, error) {
	return nil, providers.ErrNotSupported
}

// ValidateCreds sends one signed GetCallerIdentity to the security token
// service. Status 200 accepts the key; 401 or 403 is the cloud refusing it;
// any other answer, or none, is an error naming what happened.
func (p *Provider) ValidateCreds(ctx context.Context, creds providers.ProviderCreds) error {
	status, body, err := p.callerIdentity(ctx, creds)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("aws: the access key was rejected (status %d): %s", status, snippet(body))
	default:
		return fmt.Errorf("aws: unexpected status %d from the security token service: %s", status, snippet(body))
	}
}

// callerIdentity sends one GetCallerIdentity signed with creds and returns
// the status and the first 4096 bytes of the answer.
func (p *Provider) callerIdentity(ctx context.Context, creds providers.ProviderCreds) (status int, body []byte, err error) {
	c, err := credentialsOf(creds)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.sts()+"/", nil)
	if err != nil {
		return 0, nil, fmt.Errorf("aws: build the identity request: %w", err)
	}
	req.URL.RawQuery = canonicalQuery(stsQuery)
	if _, err := sign(req, nil, c, stsRegion, stsService, p.now()); err != nil {
		return 0, nil, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("aws: the security token service did not answer: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ = io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, body, nil
}

// snippet returns the first 200 bytes of body on one line, for an error.
func snippet(body []byte) string {
	s := strings.Join(strings.Fields(string(body)), " ")
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}
