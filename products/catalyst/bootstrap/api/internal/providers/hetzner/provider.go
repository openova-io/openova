// Package hetzner is the providers.CloudProvider adapter for Hetzner
// Cloud.
//
// Architectural role: adapter (Ports + Adapters / hexagonal). The
// catalyst-api handlers speak the providers.CloudProvider interface
// (the "port"); this package translates each interface method into
// calls against the underlying internal/hetzner (orphan purge +
// object-storage bucket lifecycle) and internal/provisioner
// (`tofu apply` + `tofu destroy` against infra/providers/hetzner/)
// packages.
//
// Wave 2 (this PR) — the adapter is registered into providers.registry
// at init() time but the catalyst-api handlers continue to call
// internal/hetzner + internal/provisioner directly. This is intentional:
// the refactor introduces the seam without rewriting the handler
// bodies. Wave 3 switches the handlers to providers.Get(dep.Provider)
// once Huawei has a concrete implementation worth dispatching on.
//
// Per docs/INVIOLABLE-PRINCIPLES.md #3 (OpenTofu owns Phase-0), the
// provisioning engine runs `tofu apply`; the orphan sweep + bucket
// purge are recovery fallbacks invoked by Wipe.

package hetzner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	hcloudpurge "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/hetzner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// Name is the canonical provider identifier ("hetzner"). MUST match
// the enum row in core/controllers/environment/api/v1/types.go.
const Name = "hetzner"

// Provider implements providers.CloudProvider for Hetzner Cloud.
//
// All state-bearing dependencies (the underlying *provisioner.Provisioner
// instance) are created inside each Wipe call so that
// init-time registration does not pay the cost of building a fully
// configured Provisioner that may never be used (e.g. when the catalyst-
// api Pod only handles GETs against persisted records).
type Provider struct {
	// api is the base address of the Hetzner Cloud API that the server
	// list reads (inventory.go); "" is defaultAPI. client is the HTTP
	// client of those reads; nil is defaultClient. Tests set both to a
	// fake server.
	api    string
	client *http.Client
	// destroy runs `tofu destroy` of one deployment. New sets it to the
	// engine's Destroy; a test replaces it.
	destroy func(ctx context.Context, req provisioner.Request, events chan<- provisioner.Event) error
}

// New returns a ready-to-use Hetzner adapter. Cheap; no I/O.
func New() *Provider {
	return &Provider{destroy: func(ctx context.Context, req provisioner.Request, events chan<- provisioner.Event) error {
		return provisioner.New().Destroy(ctx, req, events)
	}}
}

// init registers the adapter so providers.Get("hetzner") returns a
// usable instance. Per registry.go RegisterProvider contract, this
// MUST be called from an init() — never from runtime code.
func init() {
	providers.RegisterProvider(Name, New())
}

// Name returns the canonical provider name.
func (p *Provider) Name() string { return Name }

// Normalize validates spec against profile: the required credential fields,
// the region capabilities, the Object Storage region (the pattern of the
// profile's credential field object_storage_region) and the availability of
// each flavor in its region (sku.go). It changes nothing in spec.
func (p *Provider) Normalize(spec *providers.ProvisionSpec, profile *cloudprofile.Profile) error {
	if err := providers.CheckCredentials(spec, profile); err != nil {
		return err
	}
	if err := providers.CheckRegions(spec, profile); err != nil {
		return err
	}
	if err := checkObjectStorageRegion(spec.ObjectStorage.Region, profile); err != nil {
		return err
	}
	for i, r := range spec.Regions {
		if !skuAvailableInRegion(r.ControlPlaneSize, r.CloudRegion) {
			return &providers.FieldError{Field: fmt.Sprintf("regions[%d].controlPlaneSize", i), Message: skuRegionError("controlPlaneSize", r.ControlPlaneSize, r.CloudRegion)}
		}
		if r.WorkerCount > 0 && !skuAvailableInRegion(r.WorkerSize, r.CloudRegion) {
			return &providers.FieldError{Field: fmt.Sprintf("regions[%d].workerSize", i), Message: skuRegionError("workerSize", r.WorkerSize, r.CloudRegion)}
		}
	}
	return nil
}

// objectStorageRegionKey is the credential field of the profile whose pattern
// lists the Object Storage regions.
const objectStorageRegionKey = "object_storage_region"

// checkObjectStorageRegion refuses an Object Storage region that does not
// match the pattern of the profile's credential field objectStorageRegionKey.
// An empty region is left to the required-field checks.
func checkObjectStorageRegion(region string, profile *cloudprofile.Profile) error {
	if region == "" {
		return nil
	}
	for _, f := range profile.Spec.Credentials.Fields {
		if f.Key != objectStorageRegionKey || f.Pattern == "" {
			continue
		}
		re, err := regexp.Compile(f.Pattern)
		if err != nil {
			return fmt.Errorf("hetzner profile: credential field %s: pattern: %w", f.Key, err)
		}
		if !re.MatchString(region) {
			return &providers.FieldError{Field: "objectStorageRegion", Message: fmt.Sprintf("%q is not a Hetzner Object Storage region (the profile allows %s)", region, f.Pattern)}
		}
	}
	return nil
}

// TfVars returns the variables of this cloud for spec (class 3 of module
// contract version 1): the API token and the project of the credentials map.
// The token gets baked into the state file unless the operator configures a
// remote backend with encryption at rest; the catalyst-api PVC is encrypted,
// and an air-gapped installation must configure a remote backend.
func (p *Provider) TfVars(spec providers.ProvisionSpec, profile *cloudprofile.Profile) (map[string]any, error) {
	return map[string]any{
		"hcloud_token":      spec.Creds.Get("hcloud_token"),
		"hcloud_project_id": spec.Creds.Get("hcloud_project_id"),
	}, nil
}

// Wipe runs the canonical purge sequence — label of the storage driver's
// disks + tofu destroy + Hetzner orphan sweep + S3 bucket purge.
//
// Mirrors handler.WipeDeployment's body but with the call sites
// hidden behind the interface. Wave 2 does NOT migrate the actual
// handler to call this — the handler retains its existing inline
// implementation so the refactor stays byte-equivalent.
func (p *Provider) Wipe(ctx context.Context, spec providers.WipeSpec, progress func(msg string)) (*providers.WipeResult, error) {
	if progress == nil {
		progress = func(string) {}
	}
	if spec.SovereignFQDN == "" {
		return nil, errors.New("hetzner provider: SovereignFQDN required for Wipe")
	}
	token := spec.Creds.Get("hcloud_token")
	if token == "" {
		return nil, errors.New("hetzner provider: hcloud_token required for Wipe")
	}

	out := &providers.WipeResult{
		DeploymentID:  spec.DeploymentID,
		SovereignFQDN: spec.SovereignFQDN,
		ProviderPurge: map[string][]string{},
		WipedAt:       time.Now().UTC(),
	}

	// Step 0 — label the disks of the storage driver while the servers that
	// tell whose they are still stand; the sweep of step 2 finds them by it.
	// The destroy takes that sign away, so it does not run when this step
	// failed: nothing is lost then, and the wipe can be asked again.
	unowned, err := hcloudpurge.LabelAttachedVolumes(ctx, token, spec.SovereignFQDN, progress)
	if err != nil {
		out.Errors = append(out.Errors, "label the storage driver's disks: "+err.Error(),
			"tofu destroy not run: after it nothing would tell whose the disks without a label are; ask for the wipe again")
		return out, nil
	}
	out.Errors = append(out.Errors, unowned...)

	// Step 1 — tofu destroy. The request carries the credentials and the
	// recorded regions; provisioner.Destroy runs with the variables file the
	// create wrote and refreshes only the credentials in it.
	destroyReq := provisioner.Request{
		Provider:      Name,
		DeploymentID:  spec.DeploymentID,
		SovereignFQDN: spec.SovereignFQDN,
		Recorded:      &spec.Recorded,
		Credentials: map[string]string{
			"hcloud_token":      token,
			"hcloud_project_id": spec.Creds.Get("hcloud_project_id"),
		},
	}
	provEvents := make(chan provisioner.Event, 32)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for e := range provEvents {
			progress("tofu: " + e.Message)
		}
	}()
	if err := p.destroy(ctx, destroyReq, provEvents); err != nil {
		out.Errors = append(out.Errors, "tofu destroy: "+err.Error())
	} else {
		out.TofuDestroyed = true
	}
	close(provEvents)
	<-done

	// Step 2 — Hetzner orphan sweep.
	purge, err := hcloudpurge.Purge(ctx, token, spec.SovereignFQDN, progress)
	if err != nil {
		out.Errors = append(out.Errors, "hetzner purge: "+err.Error())
	}
	if len(purge.Servers) > 0 {
		out.ProviderPurge["servers"] = purge.Servers
	}
	if len(purge.LoadBalancers) > 0 {
		out.ProviderPurge["load_balancers"] = purge.LoadBalancers
	}
	if len(purge.Networks) > 0 {
		out.ProviderPurge["networks"] = purge.Networks
	}
	if len(purge.Firewalls) > 0 {
		out.ProviderPurge["firewalls"] = purge.Firewalls
	}
	if len(purge.SSHKeys) > 0 {
		out.ProviderPurge["ssh_keys"] = purge.SSHKeys
	}
	if len(purge.Volumes) > 0 {
		out.ProviderPurge["volumes"] = purge.Volumes
	}
	if len(purge.PrimaryIPs) > 0 {
		out.ProviderPurge["primary_ips"] = purge.PrimaryIPs
	}
	if len(purge.FloatingIPs) > 0 {
		out.ProviderPurge["floating_ips"] = purge.FloatingIPs
	}

	// Step 3 — object-storage bucket purge. Per issue #166 the
	// handler MUST surface a HARD error when S3 creds are missing
	// from BOTH the wipe request body AND the in-memory dep.Request
	// (the on-disk record redacts S3 creds per the credential-
	// hygiene principle, so a Pod restart after provision drops
	// them). The pre-#166 silent-skip leaked 10 buckets on
	// omantel.biz alone; the explicit error message names both
	// sources so future readers immediately see why bucket-purge
	// was skipped.
	accessKey := spec.Creds.Get("object_storage_access_key")
	secretKey := spec.Creds.Get("object_storage_secret_key")
	region := spec.Creds.Get("object_storage_region")
	if accessKey != "" && secretKey != "" && region != "" {
		bucketCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		removed, berr := hcloudpurge.PurgeBuckets(
			bucketCtx,
			hcloudpurge.PurgeBucketsConfig{
				AccessKey: accessKey,
				SecretKey: secretKey,
				Region:    region,
			},
			spec.SovereignFQDN,
			spec.DeploymentID,
			progress,
		)
		cancel()
		if berr != nil {
			out.Errors = append(out.Errors, "object-storage bucket purge: "+berr.Error())
		}
		prefix := hcloudpurge.BucketNamePrefixForSovereign(spec.SovereignFQDN)
		for i := 0; i < removed; i++ {
			out.S3Buckets = append(out.S3Buckets, prefix+"-*")
		}
	} else {
		out.Errors = append(out.Errors,
			"object-storage credentials not supplied on request body AND not retained on in-memory deployment record (Pod likely restarted) — bucket purge SKIPPED; re-issue the wipe with credentials.object_storage_access_key, object_storage_secret_key and object_storage_region in the body, or run the manual sweep from docs/feedback_idempotent_iac_purge.md")
	}

	// G103 (Refs #2670) — Hetzner-side post-wipe zero-orphan
	// verification. Parity with the HCS port (huawei/provider.go
	// verifyZeroOrphans) so the G104 (Refs #2671) 3xZT certification
	// script can certify either provider via the same single signal.
	//
	// Walks every Hetzner Cloud resource kind the cascade purge targets
	// (servers / load_balancers / networks / firewalls / ssh_keys /
	// volumes / primary_ips / floating_ips) ONE MORE TIME and records
	// any catalyst.openova.io/sovereign-labelled survivor — bastion-*
	// hard-excluded. VerifiedZeroOrphans=true only when every kind
	// returns empty.
	verifyReport, verified := hcloudpurge.VerifyZeroOrphans(ctx, token, spec.SovereignFQDN, progress)
	out.VerifiedZeroOrphans = verified
	out.NotEmpty = !verified || len(verifyReport.Errors) > 0
	// The purge above deletes the buckets; no list afterwards tells that they are gone.
	out.KindsRead, out.KindsNotRead = verifyReport.Read, append(verifyReport.Unread, "s3_buckets")
	out.DisksLeft = len(verifyReport.Volumes) > 0 || verifyReport.VolumesUnknown
	if !verified {
		out.ResidualOrphans = verifyReport.AsMap()
		out.Errors = append(out.Errors, fmt.Sprintf(
			"G103 wipe-contract violation: %d catalyst-* Hetzner resource(s) survived wipe (bastion-* excluded) — see ResidualOrphans",
			verifyReport.Total(),
		))
	}
	if len(verifyReport.Errors) > 0 {
		out.Errors = append(out.Errors, verifyReport.Errors...)
	}

	return out, nil
}

// ValidateCreds confirms the Hetzner Cloud API token by issuing a
// GET against /v1/servers (small list, low cost). Delegates to
// internal/hetzner.ValidateToken.
func (p *Provider) ValidateCreds(ctx context.Context, creds providers.ProviderCreds) error {
	token := creds.Get("hcloud_token")
	if token == "" {
		return errors.New("hetzner: hcloud_token is required")
	}
	ok, err := hcloudpurge.ValidateToken(ctx, token)
	if err != nil {
		return fmt.Errorf("hetzner: validate token: %w", err)
	}
	if !ok {
		return errors.New("hetzner: hcloud_token was rejected by Hetzner Cloud API")
	}
	return nil
}

// BucketNameForDeployment returns the deterministic per-deployment
// Hetzner Object Storage bucket name. Pure function; no I/O.
// Implements providers.ObjectStorageNamer.
func (p *Provider) BucketNameForDeployment(sovereignFQDN, deploymentID string) string {
	return hcloudpurge.BucketNameForSovereign(sovereignFQDN, deploymentID)
}

// BucketNamePrefixForSovereign returns the Sovereign-scoped prefix
// every Hetzner bucket for one Sovereign shares. Pure function.
// Implements providers.ObjectStorageNamer.
func (p *Provider) BucketNamePrefixForSovereign(sovereignFQDN string) string {
	return hcloudpurge.BucketNamePrefixForSovereign(sovereignFQDN)
}
