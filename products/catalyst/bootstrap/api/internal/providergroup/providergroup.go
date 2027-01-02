// Package providergroup holds what the handlers do per provider group of a
// deployment (provisioner.ProviderGroups): the request, the working directory
// and the credentials of each group, the wipe and the janitor's destroy of
// every group in the reverse order of the apply, the probe of every group by
// its own provider, the state the hand-over delivers, the export of every
// group's directory and the region reached across providers.
//
// A deployment whose regions all use one provider has one group, and every
// function here then does exactly what the handlers did before groups
// existed: one request (unchanged), one directory (root/<id>), one set of
// credentials, one state file read as it is.
package providergroup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// Call is what the cloud calls of one provider group of a deployment need:
// the group, the request of the group (RequestOf), the working directory of
// the group (Dir), and the credentials of the group's provider, or the error
// that says why they are not complete.
type Call struct {
	Group   provisioner.ProviderGroup
	Request provisioner.Request
	Dir     string
	Creds   map[string]string
	Err     *providers.FieldError

	// Total is the number of regions of the whole deployment when it has more
	// than one group, 0 otherwise.
	Total int
}

// Provider is the name of the provider of the group.
func (c Call) Provider() string { return c.Group.Provider }

// recorded is the place the deployment's record gives the group: the regions
// of the group's request and its own directory. An adapter's destroy runs
// there and nowhere else.
func (c Call) recorded() providers.RecordedPlace {
	regions := c.Request.Regions
	if len(regions) == 0 && c.Request.Region != "" {
		regions = []provisioner.RegionSpec{{
			CloudRegion:      c.Request.Region,
			ControlPlaneSize: c.Request.ControlPlaneSize,
			WorkerSize:       c.Request.WorkerSize,
			WorkerCount:      c.Request.WorkerCount,
		}}
	}
	place := providers.RecordedPlace{Total: c.Total}
	if c.Dir != "" {
		place.Workdir = filepath.Base(c.Dir)
	}
	if c.Total > 0 {
		place.Positions = c.Group.RegionIdx
	}
	for _, r := range regions {
		place.Regions = append(place.Regions, providers.RegionSpec{
			Code:             r.Code,
			CloudRegion:      r.CloudRegion,
			Zone:             r.Zone,
			Role:             r.Role,
			ControlPlaneSize: r.ControlPlaneSize,
			WorkerSize:       r.WorkerSize,
			WorkerCount:      r.WorkerCount,
		})
	}
	return place
}

// Resolve resolves the credentials of provider for the adapter cp (nil when
// none is registered) from body, the request req and the variables file of
// the working directory dir. The handlers pass their own resolution
// (CallCredentials, OwnCallCredentials).
type Resolve func(cp providers.CloudProvider, provider string, body map[string]string, req provisioner.Request, dir string) (map[string]string, *providers.FieldError)

// RequestOf is the request group k of groups builds, as the engine builds it:
// a copy of req with the regions, the provider and the credentials of the
// group (Request.CredentialsFor); the installation stays with group 0's
// provider only, and an explicit storage class applies only to a request of
// one group. With one group it is req unchanged. A provider without
// credentials of its own gets an empty map, never another provider's, so its
// directory's variables file and the server's own configuration can still
// fill it.
func RequestOf(req provisioner.Request, groups []provisioner.ProviderGroup, k int) provisioner.Request {
	if len(groups) <= 1 {
		return req
	}
	g := groups[k]
	sub := req
	creds, err := req.CredentialsFor(g.Provider)
	if err != nil {
		creds = map[string]string{}
	}
	sub.Credentials = creds
	sub.CredentialsByProvider = nil
	sub.Provider = g.Provider
	sub.Regions = nil
	for _, i := range g.RegionIdx {
		sub.Regions = append(sub.Regions, req.Regions[i])
	}
	if g.Provider != groups[0].Provider {
		sub.Installation = ""
	}
	sub.StorageClass = ""
	return sub
}

// Dir is the working directory of group g of deployment id under root:
// root/<id> for group 0, root/<id>~r<i> for any other group
// (Request.GroupWorkdirKey).
func Dir(root, id string, req provisioner.Request, g provisioner.ProviderGroup) string {
	req.DeploymentID = id
	return filepath.Join(root, req.GroupWorkdirKey(g))
}

// CallFor resolves group k of the groups of req, deployment id, for the
// adapter cp: the group's request, its directory under root and the
// credentials of its provider (resolve). body is what the request brought for
// this group's provider and for no other (Bodies).
func CallFor(id string, req provisioner.Request, groups []provisioner.ProviderGroup, k int, root string, body map[string]string, cp providers.CloudProvider, resolve Resolve) Call {
	g := groups[k]
	c := Call{Group: g, Request: RequestOf(req, groups, k), Dir: Dir(root, id, req, g)}
	if len(groups) > 1 {
		c.Total = len(req.Regions)
	}
	c.Creds, c.Err = resolve(cp, g.Provider, body, c.Request, c.Dir)
	return c
}

// Calls resolves every provider group of req, deployment id, in the order of
// provisioner.ProviderGroups, each with its own provider's adapter (nil when
// none is registered) and its own entry of bodies (Bodies; nil when the caller
// brings no credentials).
func Calls(id string, req provisioner.Request, root string, bodies []map[string]string, resolve Resolve) []Call {
	groups := provisioner.ProviderGroups(&req)
	calls := make([]Call, 0, len(groups))
	for k, g := range groups {
		cp, err := providers.Get(g.Provider)
		if err != nil {
			cp = nil
		}
		var body map[string]string
		if k < len(bodies) {
			body = bodies[k]
		}
		calls = append(calls, CallFor(id, req, groups, k, root, body, cp, resolve))
	}
	return calls
}

// CredentialField is the request field that carries credential key of the
// provider of group k: credentials.<key> for group 0, whose provider the body
// and Request.Credentials serve, credentialsByProvider.<provider>.<key> for
// any other group.
func CredentialField(k int, provider, key string) string {
	if k == 0 {
		return "credentials." + key
	}
	return "credentialsByProvider." + provider + "." + key
}

// IndexOf returns the index of the provider group of req whose provider is
// name, or -1 when no group is of that provider.
func IndexOf(req *provisioner.Request, name string) int {
	for k, g := range provisioner.ProviderGroups(req) {
		if g.Provider == name {
			return k
		}
	}
	return -1
}

// DeploymentIDOfWorkdir returns the deployment id a working directory name
// belongs to: the name itself, or for the directory of a further provider
// group (Request.GroupWorkdirKey, "<id>~r<n>") the part before "~r".
func DeploymentIDOfWorkdir(name string) string {
	id, n, found := strings.Cut(name, "~r")
	if !found || id == "" || n == "" || strings.Trim(n, "0123456789") != "" {
		return name
	}
	return id
}

// AcrossProviders reports whether the region regionKey
// ("<cloudRegion>-<index>") of req belongs to a provider group other than the
// first, i.e. runs on another provider than the deployment's first region.
// With one group it is false.
func AcrossProviders(req *provisioner.Request, regionKey string) bool {
	groups := provisioner.ProviderGroups(req)
	for k := 1; k < len(groups); k++ {
		for _, i := range groups[k].RegionIdx {
			if i >= 0 && i < len(req.Regions) && regionKey == req.Regions[i].CloudRegion+"-"+strconv.Itoa(i) {
				return true
			}
		}
	}
	return false
}

// AddArchives adds to archive the working directory of every further
// provider group of req, deployment id (the first group's directory is
// root/<id>, already in archive), each file under "<directory name>/<relative
// path>", so the archive holds the state of every group. build reads one
// directory into its files (the handler's buildTofuArchive). With one group
// it adds nothing.
func AddArchives(archive map[string]string, root, id string, req provisioner.Request, build func(dir string) (map[string]string, error)) error {
	groups := provisioner.ProviderGroups(&req)
	for k := 1; k < len(groups); k++ {
		dir := Dir(root, id, req, groups[k])
		files, err := build(dir)
		if err != nil {
			return fmt.Errorf("provider group %s: %w", filepath.Base(dir), err)
		}
		for rel, data := range files {
			archive[filepath.Base(dir)+"/"+filepath.ToSlash(rel)] = data
		}
	}
	return nil
}

// InfraAlive probes every provider group by its own provider with its own
// credentials (Call.Creds): the server inventory scoped to the deployment
// (ListServers), then, when that is empty, the adapter's
// providers.LivenessProber. The first group found alive, or whose probe
// failed, decides; a missing adapter, a failed probe or an access that is not
// the installation's (CheckAccounts) reports alive=true (fail-closed). An
// installation that was made (installed) and whose account nothing tells any more
// is not asked for at all: it is ErrAccountUnknown, with what a person does.
func InfraAlive(ctx context.Context, id, fqdn string, installed bool, calls []Call) (bool, error) {
	if installed && Unrecorded(calls) {
		return true, fmt.Errorf("the record is skipped: %w. %s", ErrAccountUnknown, CloseByHand(id))
	}
	for _, c := range calls {
		if alive, err := groupAlive(ctx, id, fqdn, c); alive || err != nil {
			return alive, err
		}
	}
	if fe := CheckAccounts(ctx, calls); fe != nil {
		return true, fe // empty, but another account
	}
	return false, nil
}

func groupAlive(ctx context.Context, id, fqdn string, c Call) (bool, error) {
	name := c.Provider()
	cp, err := providers.Get(name)
	if err != nil {
		return true, fmt.Errorf("providers.Get(%s): %w", name, err)
	}
	creds := providers.ProviderCreds{Raw: c.Creds}
	servers, err := cp.ListServers(ctx, id, fqdn, creds)
	if err != nil {
		return true, fmt.Errorf("%s ListServers: %w", name, err)
	}
	if len(servers) > 0 {
		return true, nil
	}
	prober, ok, err := providers.As[providers.LivenessProber](name)
	if err != nil || !ok {
		return false, err
	}
	return prober.HasLiveInfrastructure(ctx, id, fqdn, creds)
}

// ErrDisksLeft is in the error of a Destroy whose adapter left a disk or could
// not look for one (providers.WipeResult.DisksLeft).
var ErrDisksLeft = errors.New("a disk is left or could not be looked for")

// Destroy destroys every provider group with its own provider's adapter
// (CloudProvider.Wipe) and its own credentials, in the reverse order of the
// apply. The first error, including a Wipe that reports per-resource errors,
// stops there, so the groups before it keep their infrastructure and their
// state. An access that is not the installation's (CheckAccounts) stops all of
// them before the first, and so does an installed one whose account nothing
// tells (ErrAccountUnknown). An adapter that did not read every kind after its
// destroy ends in an error too. Without an error Destroy returns what was read.
// protected is the ProtectedIDs of every Wipe; log receives the adapter's
// progress prefixed with its provider.
func Destroy(ctx context.Context, id, fqdn string, installed bool, calls []Call, protected map[string]struct{}, log func(string)) (*store.LastReading, error) {
	if installed && Unrecorded(calls) {
		return nil, fmt.Errorf("the record is skipped: %w. %s", ErrAccountUnknown, CloseByHand(id))
	}
	if fe := CheckAccounts(ctx, calls); fe != nil {
		return nil, fe
	}
	read := &store.LastReading{}
	for k := len(calls) - 1; k >= 0; k-- {
		name := calls[k].Provider()
		cp, err := providers.Get(name)
		if err != nil {
			return nil, fmt.Errorf("providers.Get(%s): %w", name, err)
		}
		res, werr := cp.Wipe(ctx, providers.WipeSpec{
			DeploymentID:  id,
			SovereignFQDN: fqdn,
			Creds:         providers.ProviderCreds{Raw: calls[k].Creds},
			ProtectedIDs:  reclaimable(calls[k], protected),
			Recorded:      calls[k].recorded(),
		}, func(msg string) { log(name + ": " + msg) })
		if res != nil && res.DisksLeft {
			return nil, errors.Join(fmt.Errorf("%s: %w: %s", name, ErrDisksLeft, strings.Join(res.Errors, "; ")), werr)
		}
		if werr != nil {
			return nil, werr
		}
		if res != nil && (res.NotEmpty || len(res.Errors) > 0) {
			return nil, fmt.Errorf("%s wipe reported %d error(s), the account not found empty: %v: %s", name, len(res.Errors), res.NotEmpty, strings.Join(res.Errors, "; "))
		}
		if res == nil || len(res.KindsRead) == 0 {
			return nil, fmt.Errorf("%s: %s", name, nothingRead)
		}
		read.Clouds = append(read.Clouds, Report{Provider: name, KindsRead: res.KindsRead, KindsNotRead: res.KindsNotRead, KindsNotOffered: res.KindsNotOffered}.AccountRead())
		log(read.Clouds[len(read.Clouds)-1])
		if len(res.KindsNotRead) > 0 {
			return nil, fmt.Errorf("%s: the destroy completed, but not every kind was read after it: %s", name, strings.Join(res.KindsNotRead, ", "))
		}
	}
	read.At = time.Now().UTC().Format(time.RFC3339)
	return read, nil
}

// nothingRead says why a destroy that ended well closes no record.
const nothingRead = "the destroy completed, but nothing of the account was read after it"

// Report is the outcome of the wipe of one provider group: its provider, its
// regions, its working directory and what its adapter reported. The wipe
// report lists it per group only when the deployment has more than one group.
type Report struct {
	Provider            string   `json:"provider"`
	Regions             []string `json:"regions,omitempty"`
	Workdir             string   `json:"workdir"`
	Wiped               bool     `json:"wiped"`
	TofuDestroyed       bool     `json:"tofuDestroyed"`
	VerifiedZeroOrphans bool     `json:"verifiedZeroOrphans"`
	DisksLeft           bool     `json:"disksLeft,omitempty"` // providers.WipeResult.DisksLeft
	NotEmpty            bool     `json:"notEmpty,omitempty"`  // providers.WipeResult.NotEmpty
	// NothingRead: the destroy ended well and no kind of resource was read after it.
	NothingRead bool `json:"nothingRead,omitempty"`
	// KindsRead and KindsNotRead: what was read after the destroy (providers.WipeResult).
	KindsRead       []string            `json:"kindsRead,omitempty"`
	KindsNotRead    []string            `json:"kindsNotRead,omitempty"`
	KindsNotOffered []string            `json:"kindsNotOffered,omitempty"` // providers.WipeResult.KindsNotOffered
	WorkdirRetained bool                `json:"workdirRetained"`
	ProviderPurge   map[string][]string `json:"providerPurge,omitempty"`
	ResidualOrphans map[string][]string `json:"residualOrphans,omitempty"`
	S3Buckets       []string            `json:"s3Buckets,omitempty"`
	Errors          []string            `json:"errors,omitempty"`
}

// AccountRead says which kinds of resources of the group were read in its
// account after the destroy, and which were not.
func (g Report) AccountRead() string {
	read, not := "nothing", "every kind"
	if len(g.KindsRead) > 0 {
		read, not = strings.Join(g.KindsRead, ", "), "none that the adapter knows of"
	}
	if len(g.KindsNotRead) > 0 {
		not = strings.Join(g.KindsNotRead, ", ")
	}
	if len(g.KindsNotOffered) > 0 {
		not += "; taken as empty, the cloud says that it does not offer them: " + strings.Join(g.KindsNotOffered, ", ")
	}
	return g.Provider + ": read after the destroy: " + read + "; not read: " + not
}

// Emit sends one line of the wipe's event stream.
type Emit func(phase, level, msg string)

// WipeInput is what the wipe of a deployment's provider groups needs besides
// the groups.
type WipeInput struct {
	DeploymentID string
	FQDN         string
	// Protected is the ProtectedIDs of every Wipe: every other live
	// deployment. The Wipe of a group whose account is unknown gets none and so
	// reclaims no volume of the storage driver (reclaimable).
	Protected map[string]struct{}
	// Drain releases the primary cluster's cloud resources before group 0's
	// destroy; nil drains nothing. Not called for providers.KeptVolumes.
	Drain func(ctx context.Context)
	// Summary receives the report of each group the wipe ran; nil is none.
	Summary func(Report)
}

// WipeAll wipes every provider group in the reverse order of the apply: the
// last group first, group 0 (the group of the primary cluster) last. A group
// whose wipe fails stops the wipe there: the groups before it keep their
// infrastructure and their state, and their report says so (NotWiped). It
// returns the reports in group order.
func WipeAll(ctx context.Context, in WipeInput, calls []Call, emit Emit) []Report {
	groups := make([]Report, len(calls))
	stoppedAt := -1
	for k := len(calls) - 1; k >= 0; k-- {
		if stoppedAt >= 0 {
			groups[k] = NotWiped(calls[k], calls[stoppedAt])
			emit("wipe", "error", groups[k].Errors[0])
			continue
		}
		var ok bool
		groups[k], ok = Wipe(ctx, in, calls[k], k == 0, emit)
		if in.Summary != nil {
			in.Summary(groups[k])
		}
		if !ok && k > 0 {
			stoppedAt = k
		}
	}
	return groups
}

// Wipe wipes the provider group of c with its own provider's adapter and its
// own credentials, and says whether the wipe converged: no error and the tofu
// destroy done. home marks group 0: it alone drains the primary cluster
// before the destroy (never one whose volumes stay with the owner of its
// machine, providers.KeptVolumes). A group without a registered adapter is not
// destroyed: nothing could tell afterwards what is left.
func Wipe(ctx context.Context, in WipeInput, c Call, home bool, emit Emit) (Report, bool) {
	name := c.Provider()
	g := Report{Provider: name, Workdir: filepath.Base(c.Dir), Wiped: true, ProviderPurge: map[string][]string{}}
	for _, r := range c.Request.Regions {
		g.Regions = append(g.Regions, r.CloudRegion)
	}
	cp, perr := providers.Get(name)
	if perr != nil {
		g.Errors = append(g.Errors, "providers.Get("+name+"): "+perr.Error())
		emit("wipe", "error", "no adapter registered for provider "+name+" — its regions "+strings.Join(g.Regions, ", ")+" are NOT destroyed")
		return g, false
	}
	if home && in.Drain != nil {
		if _, kept := cp.(providers.KeptVolumes); kept {
			emit("wipe", "info", "no drain: the volumes are those of the machine's owner and stay, nothing inside the cluster is deleted before "+name+" takes it off")
		} else {
			in.Drain(ctx)
		}
	}
	spec := providers.WipeSpec{
		DeploymentID:  in.DeploymentID,
		SovereignFQDN: in.FQDN,
		Creds:         providers.ProviderCreds{Raw: maps.Clone(c.Creds)},
		ProtectedIDs:  reclaimable(c, in.Protected),
		Recorded:      c.recorded(),
	}
	progress := func(msg string) { emit("wipe", "info", name+": "+msg) }
	res, werr := cp.Wipe(ctx, spec, progress)
	if werr != nil {
		g.Errors = append(g.Errors, name+" wipe: "+werr.Error())
	}
	if res != nil {
		g.TofuDestroyed = res.TofuDestroyed
		g.ProviderPurge = res.ProviderPurge
		g.S3Buckets = res.S3Buckets
		// A kind that the adapter makes and did not read may still stand.
		g.DisksLeft, g.NotEmpty = res.DisksLeft, res.NotEmpty || res.TofuDestroyed && len(res.KindsNotRead) > 0
		g.KindsRead, g.KindsNotRead, g.KindsNotOffered = res.KindsRead, res.KindsNotRead, res.KindsNotOffered
		g.NothingRead = res.TofuDestroyed && len(res.KindsRead) == 0
		// A repeated wipe needs the working directory, which a verified wipe removes.
		g.VerifiedZeroOrphans = res.VerifiedZeroOrphans && !res.DisksLeft && !res.NotEmpty && !g.NothingRead
		g.ResidualOrphans = res.ResidualOrphans
		g.Errors = append(g.Errors, res.Errors...)
		if g.TofuDestroyed {
			emit("wipe", "info", g.AccountRead())
		}
	}
	return g, werr == nil && g.TofuDestroyed
}

// NotWiped is the report of the provider group of c, left unwiped because the
// wipe of the group of failed, which runs before it, failed: its
// infrastructure and its state are untouched, so a retried wipe finds them.
func NotWiped(c, failed Call) Report {
	g := Report{Provider: c.Provider(), Workdir: filepath.Base(c.Dir)}
	for _, r := range c.Request.Regions {
		g.Regions = append(g.Regions, r.CloudRegion)
	}
	g.Errors = []string{"provider " + c.Provider() + " (" + g.Workdir + "): not wiped: the wipe of provider " + failed.Provider() + " (" + filepath.Base(failed.Dir) + ") failed first; its infrastructure and its state are untouched"}
	return g
}

// Fold folds the groups' reports into one: one group's report as it is; for
// several, the tofu destroy and the zero-orphan verification hold only when
// they hold for every group and there is one, what one group left or did not
// read is left by the wipe, the purged and residual resources are merged per
// kind, and the buckets and errors follow the order of the wipe. The kinds read
// stay with each group: they are said per cloud (AccountRead).
func Fold(groups []Report) Report {
	if len(groups) == 1 {
		return groups[0]
	}
	f := Report{TofuDestroyed: len(groups) > 0, VerifiedZeroOrphans: len(groups) > 0, ProviderPurge: map[string][]string{}}
	for k := len(groups) - 1; k >= 0; k-- {
		g := groups[k]
		f.TofuDestroyed = f.TofuDestroyed && g.TofuDestroyed
		f.VerifiedZeroOrphans = f.VerifiedZeroOrphans && g.VerifiedZeroOrphans
		f.DisksLeft = f.DisksLeft || g.DisksLeft
		f.NotEmpty = f.NotEmpty || g.NotEmpty
		f.NothingRead = f.NothingRead || g.NothingRead
		for kind, ids := range g.ProviderPurge {
			f.ProviderPurge[kind] = append(f.ProviderPurge[kind], ids...)
		}
		for kind, ids := range g.ResidualOrphans {
			if f.ResidualOrphans == nil {
				f.ResidualOrphans = map[string][]string{}
			}
			f.ResidualOrphans[kind] = append(f.ResidualOrphans[kind], ids...)
		}
		f.S3Buckets = append(f.S3Buckets, g.S3Buckets...)
		f.Errors = append(f.Errors, g.Errors...)
	}
	return f
}

// StandingState returns the path of the first group's state under root that
// still names a managed resource, or "" when none does: a destroy that ended
// well empties the state, so a named resource may still stand in the cloud. A
// state that cannot be read counts as one that names a resource.
func StandingState(root, id string, req provisioner.Request) string {
	for _, g := range provisioner.ProviderGroups(&req) {
		path := filepath.Join(Dir(root, id, req, g), "terraform.tfstate")
		raw, err := provisioner.ReadWorkFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		var state struct {
			Resources []struct {
				Mode string `json:"mode"`
			} `json:"resources"`
		}
		if err != nil || json.Unmarshal(raw, &state) != nil {
			return path
		}
		for _, r := range state.Resources {
			if r.Mode == "managed" {
				return path
			}
		}
	}
	return ""
}

// DeliveredState returns the OpenTofu state the hand-over delivers for req,
// deployment id, and the path of the state file read (on an error, the one
// that failed): the terraform.tfstate of the deployment's working directory
// under root, unchanged, or, when its regions are split over several provider
// groups, the merge of every group's state (MergeStates).
func DeliveredState(root, id string, req provisioner.Request) ([]byte, string, error) {
	groups := provisioner.ProviderGroups(&req)
	states := make([][]byte, 0, len(groups))
	first := ""
	for _, g := range groups {
		path := filepath.Join(Dir(root, id, req, g), "terraform.tfstate")
		if first == "" {
			first = path
		}
		raw, err := provisioner.ReadWorkFile(path)
		if err != nil {
			return nil, path, err
		}
		states = append(states, raw)
	}
	if len(states) == 1 {
		return states[0], first, nil
	}
	merged, err := MergeStates(states)
	return merged, first, err
}
