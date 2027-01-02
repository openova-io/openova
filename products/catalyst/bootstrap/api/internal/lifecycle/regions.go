// regions.go — POST /api/v1/sovereign/infrastructure/regions: the owner adds
// a region to a running Sovereign by ONE commit to the fleet repository, at
// the paths of contract C4. The commit holds:
//
//   - the maintenance window on the base Workspace of every region that holds
//     one (managementPolicies Observe, Create, Update, LateInitialize until now
//     plus MaxWindow), with the new region appended to the variable regions of
//     its inputs file sovereign-base-inputs.yaml;
//   - the inputs file <unit>-inputs.yaml of every unit Workspace listed next to
//     the base Workspace whose inputs carry the variable regions, the new region
//     appended the same way (the unit Workspaces themselves are not changed);
//   - the new region in SOVEREIGN_REGIONS_JSON and
//     SOVEREIGN_CONFIGURED_REGIONS_YAML of every region's sovereign-variables;
//   - the new region's folder clusters/<fqdn>/regions/<id>/platform/root/: its
//     sovereign-variables document, made key by key by the table
//     variableClasses: a key the same for every region is copied from a
//     running secondary region's document, or of the one region a Sovereign
//     has; a key that is the region's own and
//     computable now is computed (its names, role, ClusterMesh name, id and
//     peers, SOVEREIGN_CONSUME local, its registry its own and filled from the
//     writer region's (ADR-0086), and every origin
//     key empty), and a key known only once the region exists is left out; a
//     key the table does not know refuses the request. The document is merged
//     into the one the region's first boot wrote: a key it leaves out stays.
//     The folder also holds the root Kustomizations that region's folder holds
//     and a kustomization.yaml listing them.
//
// The body is {"code","role","workerCount"}. There is no controlPlaneCount:
// contract version 1 gives each region one control-plane node. role is
// secondary: a Sovereign has one primary region, the one it was made with.
//
// Existing regions see only additions: a value is appended to a list, never
// changed or removed. The route refuses a region the Sovereign's cloud profile
// does not list. The compliance policy files reach the new folder through
// EnsurePolicyFiles at the next start of the API; the route does not write
// them.
package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
)

const (
	// maxRegions is the most regions the provisioning module accepts.
	maxRegions = 6
	// maxWorkers is the most worker nodes one request gives a region.
	maxWorkers = 50
	// maxMeshID is the highest Cilium ClusterMesh cluster id.
	maxMeshID = 255

	regionsVar           = "regions"
	regionsJSONKey       = "SOVEREIGN_REGIONS_JSON"
	configuredRegionsKey = "SOVEREIGN_CONFIGURED_REGIONS_YAML"
	regionRoleKey        = "SOVEREIGN_REGION_ROLE"
	meshNameKey          = "CLUSTER_MESH_NAME"
	meshIDKey            = "CLUSTER_MESH_ID"
	localRegistryKey     = "LOCAL_REGISTRY_HOST"
	changeIDAnnotation   = "catalyst.openova.io/change-id"
	substituteAnnotation = "kustomize.toolkit.fluxcd.io/substitute"
	// ssaAnnotation with the value Merge keeps the keys of the live object that
	// the committed one does not hold.
	ssaAnnotation = "kustomize.toolkit.fluxcd.io/ssa"
	rootDir       = "platform/root/"
)

var (
	regionCodeRe    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)
	unitWorkspaceRe = regexp.MustCompile(`^workspace-([a-z0-9][a-z0-9-]*)\.yaml$`)
	digitRun        = regexp.MustCompile(`[0-9]+`)
	dashRun         = regexp.MustCompile(`-+`)
)

// copiedRootFiles are the root Kustomizations the new region's folder takes
// from the template region's, in the order seed-repo writes them. The
// providers Kustomization is the primary region's alone and is not copied.
var copiedRootFiles = []string{"source-catalog.yaml", "bootstrap-kit.yaml", "bootstrap-kit-crs.yaml", "sovereign-tls.yaml"}

// ownRegionKeys name the region the document belongs to by its folder.
// SOVEREIGN_REGION_ID is set only when the template's document holds it.
var ownRegionKeys = []string{"SOVEREIGN_REGION_KEY", "SOVEREIGN_REGION_CANONICAL_LABEL", "SOVEREIGN_REGION_ID"}

// crossRegionKeys name another region by its folder. SOVEREIGN_PRIMARY_REGION
// and SOVEREIGN_REPLICA_REGION are computed (countKeys); the new region keeps
// the template's value of the others.
var crossRegionKeys = map[string]bool{
	"SOVEREIGN_PRIMARY_REGION": true, "SOVEREIGN_REPLICA_REGION": true,
	"SOVEREIGN_WRITER_REGION_ID": true, "QA_PRIMARY_REGION": true,
}

// varClass is how the new region's document takes one key.
type varClass int

const (
	// classCopied: the same for every region of the Sovereign and
	// independent of the number and the index of the regions; copied from
	// the template region's document.
	classCopied varClass = iota + 1
	// classComputed: the region's own, computed by the route from the
	// request, the cloud profile and the existing regions' documents.
	classComputed
	// classLeftOut: the region's own, known only once the region exists;
	// left out of the new document. Each entry names its later writer.
	classLeftOut
)

const (
	peersKey         = "CILIUM_MESH_PEERS_JSON"
	lbLocationSuffix = "_LB_LOCATION"
)

// providerKeyClasses classes the keys a cloud plug-in owns. Such a key is the
// plug-in's one-word prefix and one of these suffixes (c5-kit-keys.txt:27-30);
// this code names no cloud, so it classes them by suffix. classOf reads it
// only for a key variableClasses does not hold.
var providerKeyClasses = map[string]varClass{
	// The same for every region: one release suspension and one VPC route
	// switch for the Sovereign.
	"_HR_SUSPEND": classCopied, "_VPC_ROUTES_ENABLED": classCopied,
	// The load balancer's location: the new region's cloud region.
	lbLocationSuffix: classComputed,
}

// classOf is the class of key k: variableClasses, else providerKeyClasses for
// a key of a one-word prefix; 0 for a key neither knows.
func classOf(k string) varClass {
	if c := variableClasses[k]; c != 0 {
		return c
	}
	prefix, rest, ok := strings.Cut(k, "_")
	if !ok || prefix == "" {
		return 0
	}
	return providerKeyClasses["_"+rest]
}

// variableClasses is every key of the document sovereign-variables: the keys
// of contract C5 (docs/contracts/c5-upstream-variables.schema.json) and the
// kit keys (docs/contracts/c5-kit-keys.txt). A key it does not hold refuses
// the request, so a key added to the contract later is never copied by
// default. The writers named below are in infra/providers/; none of them
// writes Git: seed-repo copies the live ConfigMap into Git only for a folder
// with no kustomization.yaml (core/cmd/sovereign-ops/internal/seedrepo/
// seedrepo.go:92-93), and the route writes that file. The left-out keys stay
// live as the first boot wrote them, because the document is merged
// (ssaAnnotation).
var variableClasses = map[string]varClass{
	// Contract C5: one map var.variables for every region (huawei/main.tf:1385).
	"SOVEREIGN_MODE": classCopied, "HANDOVER_AUTO": classCopied, "HANDOVER_HOLD_SECONDS": classCopied,
	"PARENT_RELEASE_AFTER_HOURS": classCopied, "LOCAL_REGISTRY_HOST": classCopied, "REGISTRY_PULL_SECRET": classCopied,
	// Of the base inputs (loginReady); a running region reads its Secret.
	pullUserKey:            classLeftOut,
	"REGISTRY_PATH_CHARTS": classCopied, "REGISTRY_PATH_RELEASE": classCopied,
	"REGISTRY_PATH_PROVIDER_PACKS": classCopied, "REGISTRY_PATH_XPKG": classCopied,
	"REGISTRY_PATH_TOFU_PROVIDERS": classCopied, "REGISTRY_PATH_NODE_ARTIFACTS": classCopied,
	"REGISTRY_PATH_VULN_DB": classCopied, "REGISTRY_PROXY_PROJECTS_JSON": classCopied,
	"RELEASE_PUBLIC_KEY_B64": classCopied, "RELEASE_CHANNEL": classCopied, "RELEASE_VERSION": classCopied,
	"RELEASE_AUTO": classCopied,
	"DNS_MODE":     classCopied, "DNS_UPSTREAM_API_URL": classCopied,
	"MAIL_MODE": classCopied, "MAIL_RELAY_HOST": classCopied, "MAIL_RELAY_PORT": classCopied,
	"MAIL_FROM": classCopied, "MAIL_RELAY_SECRET": classCopied,
	"K3S_VERSION": classCopied, "K3S_UPGRADE_CONCURRENCY": classCopied,
	"CLOUD_CREDENTIAL_MODE": classCopied, "CLOUD_CREDENTIAL_ROTATION_SCHEDULE": classCopied,
	"CLOUD_CREDENTIAL_ROTATION_NONCE": classCopied, "GITOPS_REPO_URL": classCopied,
	"CLOUD_CREDENTIAL_SHARED": classCopied, "CLOUD_CREDENTIAL_FINGERPRINT": classCopied,
	"SOVEREIGN_TIME_ZONE": classCopied, "KURED_START_TIME": classCopied, "KURED_END_TIME": classCopied,
	"KURED_TIME_ZONE": classCopied, "RINGS_DISABLED_JSON": classCopied,
	"CLOUD_KEY_QUIET_HOURS": classCopied, "CLOUD_KEY_DISABLED_DAYS": classCopied,
	"CLOUD_ACCESS_KEYS_URL": classCopied, "CLOUD_CONSOLE_SIGN_IN_URL": classCopied,
	// The region consumes its own registry with no origin: localConsume and
	// REGISTRY_HOST.
	"SOVEREIGN_CONSUME": classComputed, "REGISTRY_HOST": classComputed, "REGISTRY_SCHEME": classComputed,
	"ORIGIN_REGISTRY_HOST": classComputed, "ORIGIN_REGISTRY_SCHEME": classComputed,
	"ORIGIN_REGISTRY_CA_B64": classComputed, "ORIGIN_PROXY_ENDPOINTS_JSON": classComputed,
	"ORIGIN_PARENT_FQDN": classComputed, "ORIGIN_PARENT_API_URL": classComputed,
	"ORIGIN_PARENT_MODEL_URL": classComputed, "ORIGIN_PARENT_MODEL_UPSTREAM": classComputed,
	"ORIGIN_PARENT_NOTIFY_URL": classComputed,

	// Kit keys, the same for every region (_shared/cloudinit-control-plane.tftpl
	// :573-826, each cloud's provider-substitutes and the one var.dns_edge_only).
	"CATALOG_URL": classCopied, "CILIUM_CLUSTERMESH_PROXY_ENABLED": classCopied,
	"CILIUM_CLUSTERMESH_PROXY_PORT": classCopied, "CILIUM_GATEWAY_HOSTNETWORK_ENABLED": classCopied,
	"CILIUM_AGENT_MEMORY_LIMIT": classCopied, "CILIUM_LB_IPAM_ENABLED": classCopied, "CILIUM_MTU": classCopied,
	"CLOUD_API_DOMAIN": classCopied, "CLOUD_API_INSECURE_TLS": classCopied, "CLOUD_AUTH_URL": classCopied,
	"CLOUD_INSTALLATION": classCopied, "CLOUD_OBJECT_CHECKSUM_ALGORITHM": classCopied,
	"CLOUD_STORAGE_DRIVER":       classCopied,
	"CONSOLE_GATEWAY_HTTPS_PORT": classCopied, "CONSOLE_GATEWAY_HTTP_PORT": classCopied,
	"FIRE_CUTOVER_ON_HANDOVER":     classCopied,
	"HARBOR_PROXY_MIRROR_ENDPOINT": classCopied,
	"KEYCLOAK_OPEN_BANKING":        classCopied, "MARKETPLACE_ENABLED": classCopied,
	"MODEL_PLANE_CHAT": classCopied, "MODEL_PLANE_EMBEDDINGS": classCopied, "MODEL_PLANE_OFFER": classCopied, "MODEL_PLANE_TRANSCRIPTION": classCopied,
	"NODE_PACKAGES_VERSION": classCopied,
	"NOTIFY_OFFER_DOMAIN":   classCopied,
	"OBJECT_STORAGE_BUCKET": classCopied, "ORG_DNS": classCopied, "ORG_EMAIL": classCopied,
	"ORG_NAME": classCopied, "ORG_POOL_DOMAINS": classCopied, "PARENT_DOMAINS_FILTER": classCopied,
	"PARENT_DOMAINS_YAML": classCopied, "POWERDNS_DNSDIST_EDGE_ONLY": classCopied, "POWERDNS_DNSDIST_HOSTPORT": classCopied,
	"PROVIDER": classCopied, "PROVIDER_API_CIDRS_YAML": classCopied, "PROVIDER_OVERLAY_PATH": classCopied,
	"PROVIDER_API_ENDPOINTS_YAML": classCopied,
	"QA_FIXTURES_ENABLED":         classCopied, "SOVEREIGN_BCP_TOPOLOGY": classCopied,
	"SOVEREIGN_CNPG_STORAGE_CLASS": classCopied, "STORAGE_DRIVER_RELEASE": classCopied,
	"SOVEREIGN_CONSOLE_GATEWAY": classCopied,
	// One console load balancer for the Sovereign, in each cloud's main.tf.
	"SOVEREIGN_CONSOLE_LB_IP": classCopied,
	"SOVEREIGN_DEPLOYMENT_ID": classCopied, "SOVEREIGN_ENABLE_HOT_STANDBY": classCopied,
	"SOVEREIGN_ENABLE_SHARED_PG": classCopied, "SOVEREIGN_FQDN": classCopied,
	"SOVEREIGN_FQDN_DASHED": classCopied, "SOVEREIGN_FQDN_SLUG": classCopied,
	"SOVEREIGN_GATEWAY_HTTPS_PORT": classCopied, "SOVEREIGN_GATEWAY_HTTP_PORT": classCopied,
	// The two GITEA_PG keys here, the GRAFANA_DB and the three SME_PG keys: no
	// kit file reads them and first boot no longer writes them; a Sovereign
	// installed before still carries them.
	"SOVEREIGN_GITEA_PG_OWN_CLUSTER":       classCopied,
	"SOVEREIGN_GITEA_PG_SECRET":            classCopied,
	"SOVEREIGN_GRAFANA_DB_SECRET_OPTIONAL": classCopied,
	"SOVEREIGN_KEYCLOAK_PG_OWN_CLUSTER":    classCopied,
	"SOVEREIGN_OWNER_EMAIL":                classCopied, "SOVEREIGN_PDA_PG_OWN_CLUSTER": classCopied,
	"SOVEREIGN_PDA_PG_SECRET": classCopied, "SOVEREIGN_SME_PG_HOST": classCopied,
	"SOVEREIGN_SME_PG_OWN_CLUSTER": classCopied, "SOVEREIGN_SME_PG_SECRET": classCopied,
	"TENANT_PARENT_DOMAIN": classCopied, "WILDCARD_CERT_ISSUER": classCopied,
	// The store's listener stage (SEC-330): no module line writes it and no
	// region computes it; the sovereign-admin sets one stage for the Sovereign
	// (docs/RUNBOOKS.md, the OpenBao listener walk). A region that left it out
	// would come up at the kit's both-clients-plain while its Sovereign runs tls.
	"OPENBAO_LISTENER_STAGE": classCopied,
	// One word for the Sovereign: two regions with different words would each
	// find a password change due when they own a database login.
	"DB_PASSWORD_CHANGE": classCopied,
	// The API's processor request (SVC-620): no module line writes it; the
	// sovereign-admin sets one for the Sovereign, whose API may move to a new region.
	"CATALYST_API_CPU_REQUEST": classCopied,
	// The size of the event bus: the pack's own constants, the same in every
	// region; no module line writes them.
	"NACK_CPU_REQUEST": classCopied, "NATS_CLUSTER_ENABLED": classCopied, "NATS_CPU_REQUEST": classCopied,
	// Whether the API stays off the control-plane node: the pack's own constant,
	// the same in every region; no module line writes it.
	"CATALYST_API_AVOID_CONTROL_PLANE": classCopied,
	// The number of volume servers of the object store and the places on each:
	// the pack's own constants, the same in every region; no module line writes them.
	"SEAWEEDFS_VOLUME_SERVERS": classCopied, "SEAWEEDFS_VOLUMES_PER_SERVER": classCopied,
	// The names of the buckets and keys per purpose: one word each for the
	// Sovereign, whose object store is the kit's own or is not.
	"OBJECT_STORAGE_PURPOSES_MAP": classCopied, "STATE_BACKEND_BUCKET": classCopied, "STATE_BACKEND_SECRET": classCopied,
	// Whether the backup is left out: one word for the Sovereign, which has a
	// store outside its machines or has none.
	"BACKUP_HR_SUSPEND": classCopied,
	// Whether nothing fills the repository of the provider packs: the pack's own
	// constant, the same in every region; no module line writes it.
	"PACK_PUSH_SUSPEND": classCopied,
	// Another region's name, the same in every region and in no module line
	// that counts or indexes the regions (crossRegionKeys).
	"SOVEREIGN_WRITER_REGION_ID": classCopied, "QA_PRIMARY_REGION": classCopied,

	// Fed by the number of regions or a region's position in their list:
	// computed for the count after the addition by countKeys, as the line of
	// infra/providers/<cloud>/main.tf named, the first cloud's before the
	// second's, or of _shared/cloudinit-control-plane.tftpl (tftpl).
	"CILIUM_NATIVE_ROUTING_CIDR": classComputed, // pod_supernet :209 / :102
	"SOVEREIGN_CNPG_INSTANCES":   classComputed, // :1379 / :916
	"CONTINUUM_ENABLED":          classComputed, // :1380 / :917
	"CNPG_OPERATORS":             classComputed, // provider_substitutes_yaml, from the region's workers
	"SOVEREIGN_PRIMARY_REGION":   classComputed, // :1350 / :888
	"SOVEREIGN_REPLICA_REGION":   classComputed, // :1351 / :889-891
	"SOVEREIGN_GITEA_PG_HOST":    classComputed, // tftpl:750, on the replica
	"SOVEREIGN_HARBOR_PG_HOST":   classComputed, // tftpl:752, on the replica
	// The registry of a region other than the first (ADR-0048), and how an added
	// region fills it (ADR-0086).
	"SOVEREIGN_REGISTRY_PER_REGION": classComputed, "SOVEREIGN_REGISTRY_FILL": classComputed,
	"RELEASE_SYNC_SCHEDULE": classComputed, "RELEASE_SYNC_DNS_POLICY": classComputed,
	"SOVEREIGN_HARBOR_PG_OWN_CLUSTER": classComputed,
	"SOVEREIGN_HARBOR_PG_SECRET":      classComputed,
	"SOVEREIGN_REGISTRY_STORAGE_PATH": classComputed,
	"SOVEREIGN_KEYCLOAK_PG_HOST":      classComputed, // tftpl:756, on the replica
	"CILIUM_MESH_ENABLED":             classComputed, // tftpl:686-687, on the replica
	"CILIUM_MESH_AUTH_MODE":           classComputed, // tftpl:686-689, on the replica
	// The lists of every region in order, the new one appended by
	// appendRegionLists: :1363-1372 / :922-925.
	regionsJSONKey: classComputed, configuredRegionsKey: classComputed,
	// The first region's, var.regions[0], taken from the primary's document:
	// local.cloud_region :41, :1405-1406.
	"CLOUD_REGION": classComputed, "OBJECT_STORAGE_ENDPOINT": classComputed,
	"OBJECT_STORAGE_REGION": classComputed,

	// The region's own, computed by newVariables.
	"SOVEREIGN_REGION_KEY": classComputed, "SOVEREIGN_REGION_CANONICAL_LABEL": classComputed,
	"SOVEREIGN_REGION_ID": classComputed, regionRoleKey: classComputed,
	"SECONDARY_HR_SUSPEND": classComputed, "SECONDARY_EDGE_SUSPEND": classComputed, // tftpl:811-812
	meshNameKey: classComputed, meshIDKey: classComputed,
	// Every other region's entry, as the cloud's main.tf writes it (meshPeers).
	peersKey: classComputed,

	// The region's own, known only once it exists: left out.
	// Written live by the region's first boot: NODE_IP_PLACEHOLDER at
	// _shared/cloudinit-control-plane.tftpl:692, replaced by the sed at :987.
	"CILIUM_K8S_SERVICE_HOST": classLeftOut,
	// Written live by the first boot from the region's own Elastic IP:
	// huawei/provider-substitutes.yaml.tftpl:71.
	"CILIUM_LB_IPAM_CIDRS": classLeftOut,
	// Written live by the first boot from the region's load balancer:
	// _shared/cloudinit-control-plane.tftpl:601.
	"SOVEREIGN_LB_IP": classLeftOut,
	// No writer: removed at _shared/cloudinit-control-plane.tftpl:599-600 in
	// favour of SOVEREIGN_LB_IP (found file of SOV-970).
	"SOVEREIGN_CONTROL_PLANE_IP": classLeftOut,
	// Written live by the first boot, both together: the region's own pod range
	// and the switch of its route controller (aws/main.tf,
	// provider_substitutes_yaml). The switch is left out with the range, so no
	// document turns the controller on without a range; the kit's default is off.
	"REGION_POD_CIDR": classLeftOut, "REGION_CLOUD_ROUTES": classLeftOut,
	// Written into the primary region's document by the commit that adds a node
	// pool with bounds (pools.go): a new region has no pool, and only the
	// primary region can have one.
	"REGION_NODE_AUTOSCALER": classLeftOut, "REGION_CLOUD_CONTROLLERS": classLeftOut,
}

// localConsume are the values that make a region consume its own registry
// with no origin; REGISTRY_HOST is set to LOCAL_REGISTRY_HOST besides.
var localConsume = map[string]string{
	"SOVEREIGN_CONSUME":            "local",
	"REGISTRY_SCHEME":              "https",
	"ORIGIN_REGISTRY_HOST":         "",
	"ORIGIN_REGISTRY_SCHEME":       "https",
	"ORIGIN_REGISTRY_CA_B64":       "",
	"ORIGIN_PROXY_ENDPOINTS_JSON":  "{}",
	"ORIGIN_PARENT_FQDN":           "",
	"ORIGIN_PARENT_API_URL":        "",
	"ORIGIN_PARENT_MODEL_URL":      "",
	"ORIGIN_PARENT_MODEL_UPSTREAM": "false",
	"ORIGIN_PARENT_NOTIFY_URL":     "",
}

// RegionsRoute serves POST /api/v1/sovereign/infrastructure/regions.
type RegionsRoute struct {
	Log  *slog.Logger
	Git  gitwrite.Writer
	FQDN string           // this Sovereign's FQDN, the folder clusters/<fqdn>/
	Now  func() time.Time // the clock the window's end is set from
	// Profile is this Sovereign's effective cloud profile.
	Profile func(ctx context.Context) (*cloudprofile.Profile, error)
	K3s     *OwnK3s // whether the own registry holds the k3s of a new machine
}

// refusal is one answer that refuses the request.
type refusal struct {
	status              int
	code, field, detail string
}

func (f *refusal) send(w http.ResponseWriter) { kitKeyRefuse(w, f.status, f.code, f.field, f.detail) }

func refuseWith(status int, code, field, detail string) *refusal {
	return &refusal{status: status, code: code, field: field, detail: detail}
}

// addRegionBody is the request body.
type addRegionBody struct {
	Code        string `json:"code"`
	Role        string `json:"role"`
	WorkerCount *int   `json:"workerCount"`
}

// regionEntry is the part of an entry of the variable regions the route reads.
type regionEntry struct {
	Code        string `json:"code"`
	CloudRegion string `json:"cloud_region"`
	Zone        string `json:"availability_zone"`
}

// varsDoc is one region's document sovereign-variables as read.
type varsDoc struct {
	region, path, sha string
	doc               map[string]interface{}
	data              map[string]interface{}
}

func (d *varsDoc) str(key string) string { s, _ := d.data[key].(string); return s }

// unitInputs is the inputs file of a unit Workspace whose regions change.
type unitInputs struct {
	path, sha string
	doc       map[string]interface{}
	vars      map[string]json.RawMessage
}

// newFile is a file of the new region's folder.
type newFile struct {
	name    string
	content []byte
}

// Add adds the region of the body by one commit and answers 202 with the
// commit, the paths it wrote and the new region's folder name.
func (rr *RegionsRoute) Add(w http.ResponseWriter, r *http.Request) {
	claims := auth.ClaimsFromContext(r.Context())
	if !SovereignOwner(claims) {
		kitKeyRefuse(w, http.StatusForbidden, "forbidden", "", "only the Sovereign's owner adds a region")
		return
	}
	req, f := readAddRegion(w, r)
	if f != nil {
		f.send(w)
		return
	}
	ctx := r.Context()
	wr := &WindowRoute{Git: rr.Git, FQDN: rr.FQDN}
	bases, scope, ok := wr.bases(ctx, w)
	if !ok || !wr.withInputs(ctx, w, scope, bases, nil, nil) {
		return
	}
	oldRaw, entries, f := baseRegions(bases)
	if f != nil {
		f.send(w)
		return
	}
	if rr.Profile == nil {
		kitKeyRefuse(w, http.StatusServiceUnavailable, "no-profile", "", "the route has no cloud profile reader")
		return
	}
	profile, err := rr.Profile(ctx)
	if err == nil && profile == nil {
		err = errors.New("no profile")
	}
	if err != nil {
		kitKeyRefuse(w, http.StatusServiceUnavailable, "no-profile", "", "read this Sovereign's cloud profile: "+err.Error())
		return
	}
	f = loginReady(bases)
	if f == nil && profile.Spec.Bootstrap.ControlPlaneNeedsNodeContent {
		f = contentBootsAlone(bases)
	}
	if f != nil {
		f.send(w)
		return
	}
	cloudRegion, zone, f := placeRegion(profile, entries, req.Code)
	if f != nil {
		f.send(w)
		return
	}
	for _, e := range entries {
		if e.Code == req.Code {
			kitKeyRefuse(w, http.StatusConflict, "region-exists", "code", "the Sovereign has a region "+req.Code+" already")
			return
		}
	}
	if len(entries) >= maxRegions {
		kitKeyRefuse(w, http.StatusConflict, "too-many-regions", "", fmt.Sprintf("the Sovereign has %d regions, the most it takes", len(entries)))
		return
	}
	newRaw, err := appendEntry(oldRaw, req, cloudRegion, zone)
	if err != nil {
		kitKeyRefuse(w, http.StatusConflict, "bad-document", "", BaseInputsFile+": "+err.Error())
		return
	}
	regions, err := gitwrite.Regions(ctx, rr.Git, FleetRepo, rr.FQDN)
	if err != nil {
		gitRefuse(w, "list the regions", err)
		return
	}
	docs, ok := rr.readDocs(ctx, w, scope, regions)
	if !ok {
		return
	}
	units, ok := rr.readUnits(ctx, w, scope, bases, oldRaw)
	if !ok {
		return
	}
	changeID := gitwrite.NewChangeID()
	newID, folder, f := rr.newFolder(ctx, w, scope, docs, regions, entries, req, cloudRegion, changeID)
	if f != nil {
		f.send(w)
		return
	}
	if folder == nil {
		return
	}
	if f := rr.K3s.refuseMissing(ctx, ""); f != nil {
		f.send(w)
		return
	}
	rr.commit(ctx, w, claims, changeID, regions, bases, newRaw, units, docs, newID, folder)
}

// readAddRegion decodes the body strictly and checks its fields.
func readAddRegion(w http.ResponseWriter, r *http.Request) (addRegionBody, *refusal) {
	var req addRegionBody
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWindowBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		if strings.Contains(err.Error(), `"controlPlaneCount"`) {
			return req, refuseWith(http.StatusBadRequest, "bad-body", "controlPlaneCount", "a region has one control-plane node (contract version 1); controlPlaneCount is not a field")
		}
		return req, refuseWith(http.StatusBadRequest, "bad-body", "", err.Error())
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return req, refuseWith(http.StatusBadRequest, "bad-body", "", "the body is one JSON object and nothing after it")
	}
	switch {
	case !regionCodeRe.MatchString(req.Code):
		return req, refuseWith(http.StatusBadRequest, "bad-code", "code", "code is 1 to 32 lower-case letters, digits and inner hyphens")
	case req.Role != "secondary":
		return req, refuseWith(http.StatusBadRequest, "bad-role", "role", "role is secondary: the primary region is the one the Sovereign was made with")
	case req.WorkerCount == nil || *req.WorkerCount < 0 || *req.WorkerCount > maxWorkers:
		return req, refuseWith(http.StatusBadRequest, "bad-worker-count", "workerCount", fmt.Sprintf("workerCount is a whole number from 0 to %d", maxWorkers))
	}
	return req, nil
}

// baseRegions is the variable regions every base inputs file holds, the same
// in each, with its entries.
func baseRegions(bases []baseFile) (json.RawMessage, []regionEntry, *refusal) {
	var old json.RawMessage
	for i, b := range bases {
		v, held := b.inputs.vars[regionsVar]
		if !held {
			return nil, nil, refuseWith(http.StatusConflict, "no-regions", "", b.inputs.path+" has no variable "+regionsVar)
		}
		if i > 0 && !sameValue(v, old) {
			return nil, nil, refuseWith(http.StatusConflict, "per-region-input", "", regionsVar+" differs between "+bases[0].region+" and "+b.region)
		}
		old = v
	}
	var entries []regionEntry
	if err := json.Unmarshal(old, &entries); err != nil || len(entries) == 0 {
		return nil, nil, refuseWith(http.StatusConflict, "bad-document", "", bases[0].inputs.path+": "+regionsVar+" is not a list of regions")
	}
	return old, entries, nil
}

// pullUserKey is the user of the own registry's login in the base inputs. The
// run that replaces the cloud key (every ten minutes) writes it, and only
// while the secret inputs hold that registry's password.
const pullUserKey = "REGISTRY_PULL_USER"

// loginReady refuses a region while the first machine of one would have no
// login its registry accepts: the Sovereign consumes its own registry and a
// base's inputs do not name the login's user yet, as after an upgrade or while
// the registry's account is made anew. Inputs without a variables document
// are not judged.
func loginReady(bases []baseFile) *refusal {
	for _, b := range bases {
		var vars map[string]json.RawMessage
		if json.Unmarshal(b.inputs.vars["variables"], &vars) != nil || vars["SOVEREIGN_CONSUME"] == nil {
			continue
		}
		var user string
		_ = json.Unmarshal(vars[pullUserKey], &user)
		if user == "" {
			return refuseWith(http.StatusConflict, "login-not-ready", "", b.inputs.path+" does not hold the login of this Sovereign's own registry yet, so a new region could not pull its first image; "+
				"the Sovereign writes it by itself, within two hours after an upgrade or a change of that login")
		}
	}
	return nil
}

// ownBootContent is the first node content whose first-boot program takes
// everything from the Sovereign's own registry: program.bootsFromOwnRegistrySince
// of infra/node-content/manifest.yaml.
const ownBootContent = "v1.35.10-k3s1-9"

var contentVersionRe = regexp.MustCompile(`^v([0-9]{1,9})\.([0-9]{1,9})\.([0-9]{1,9})-k3s([0-9]{1,9})-([0-9]{1,9})$`)

// contentOlder tells whether node content v is older than w. A version of
// another form counts as older.
func contentOlder(v, w string) bool {
	a, b := contentVersionRe.FindStringSubmatch(v), contentVersionRe.FindStringSubmatch(w)
	if a == nil || b == nil {
		return true
	}
	for i := 1; i < len(a); i++ {
		x, _ := strconv.Atoi(a[i])
		y, _ := strconv.Atoi(b[i])
		if x != y {
			return x < y
		}
	}
	return false
}

// contentBootsAlone refuses a region on a cloud whose control plane boots from
// a machine image, while the image the base inputs pin holds a first-boot
// program that asks addresses outside the Sovereign.
func contentBootsAlone(bases []baseFile) *refusal {
	for _, b := range bases {
		var v string
		_ = json.Unmarshal(b.inputs.vars["node_content_version"], &v)
		if contentOlder(v, ownBootContent) {
			return refuseWith(http.StatusConflict, "node-content-too-old", "", fmt.Sprintf("%s pins node content %q, whose first boot asks addresses outside this Sovereign; "+
				"build the machine image of node content %s or newer in this Sovereign's account (the node-image module) and write its digest and version into node_content_digest and node_content_version there", b.inputs.path, v, ownBootContent))
		}
	}
	return nil
}

// placeRegion is the cloud region and zone of the new region by the profile.
// A profile whose regions are separate cloud regions takes the code as the
// cloud region; a profile whose regions share one cloud region takes the
// cloud region the existing regions share. Either way the profile must list
// that cloud region. The zone is the cloud region's default zone, else the
// last region's zone.
func placeRegion(p *cloudprofile.Profile, entries []regionEntry, code string) (string, string, *refusal) {
	caps := p.Spec.Capabilities
	if !caps.MultiRegion && !caps.MultiCloudRegion {
		return "", "", refuseWith(http.StatusConflict, "single-region-profile", "", "the cloud profile "+p.Metadata.Name+" takes one region")
	}
	cloudRegion := code
	if !caps.MultiCloudRegion {
		cloudRegion = entries[0].CloudRegion
		for _, e := range entries[1:] {
			if e.CloudRegion != cloudRegion {
				return "", "", refuseWith(http.StatusConflict, "mixed-cloud-regions", "", "the regions sit in the cloud regions "+cloudRegion+" and "+e.CloudRegion+"; the profile "+p.Metadata.Name+" keeps every region in one")
			}
		}
	}
	for _, pr := range p.Spec.Regions {
		if pr.Code != cloudRegion {
			continue
		}
		zone := pr.DefaultZone
		if zone == "" {
			zone = entries[len(entries)-1].Zone
		}
		return cloudRegion, zone, nil
	}
	if caps.MultiCloudRegion {
		return "", "", refuseWith(http.StatusBadRequest, "region-not-in-profile", "code", "the cloud profile "+p.Metadata.Name+" does not list the region "+code)
	}
	return "", "", refuseWith(http.StatusConflict, "region-not-in-profile", "", "the cloud profile "+p.Metadata.Name+" does not list the cloud region "+cloudRegion+" the regions sit in")
}

// appendEntry appends to the list old a copy of its last entry made the new
// region's; the existing entries keep their bytes.
func appendEntry(old json.RawMessage, req addRegionBody, cloudRegion, zone string) (json.RawMessage, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(old, &items); err != nil || len(items) == 0 {
		return nil, errors.New(regionsVar + " is not a list of regions")
	}
	var last map[string]json.RawMessage
	if err := json.Unmarshal(items[len(items)-1], &last); err != nil || last == nil {
		return nil, errors.New("the last entry of " + regionsVar + " is not an object")
	}
	set := map[string]interface{}{"code": req.Code, "cloud_region": cloudRegion, "availability_zone": zone, "role": req.Role, "worker_count": *req.WorkerCount}
	for k, v := range set {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		last[k] = b
	}
	entry, err := json.Marshal(last)
	if err != nil {
		return nil, err
	}
	return json.Marshal(append(items, entry))
}

// readDocs reads every region's document sovereign-variables.
func (rr *RegionsRoute) readDocs(ctx context.Context, w http.ResponseWriter, scope gitwrite.Scope, regions []string) ([]*varsDoc, bool) {
	docs := []*varsDoc{}
	for _, region := range regions {
		path := "clusters/" + rr.FQDN + "/regions/" + region + "/" + VariablesFile
		content, sha, err := rr.Git.Read(ctx, scope, FleetRepo, path)
		if errors.Is(err, gitwrite.ErrNotFound) {
			kitKeyRefuse(w, http.StatusConflict, "no-variables", "", "region "+region+" has no "+VariablesFile)
			return nil, false
		} else if err != nil {
			gitRefuse(w, "read "+path, err)
			return nil, false
		}
		doc, data, err := readVariablesDoc(content)
		if err != nil {
			kitKeyRefuse(w, http.StatusConflict, "bad-document", "", path+": "+err.Error())
			return nil, false
		}
		docs = append(docs, &varsDoc{region: region, path: path, sha: sha, doc: doc, data: data})
	}
	return docs, true
}

// readVariablesDoc parses a document that must be the ConfigMap
// sovereign-variables with string values.
func readVariablesDoc(content []byte) (map[string]interface{}, map[string]interface{}, error) {
	var doc map[string]interface{}
	if err := yaml.Unmarshal(content, &doc); err != nil || doc == nil {
		return nil, nil, errors.New("not one YAML object")
	}
	meta, _ := doc["metadata"].(map[string]interface{})
	if doc["apiVersion"] != "v1" || doc["kind"] != "ConfigMap" || meta["name"] != "sovereign-variables" {
		return nil, nil, errors.New("not the ConfigMap sovereign-variables")
	}
	data, _ := doc["data"].(map[string]interface{})
	for k, v := range data {
		if _, ok := v.(string); !ok {
			return nil, nil, errors.New("data." + k + " is not a string")
		}
	}
	if data == nil {
		return nil, nil, errors.New("it has no data")
	}
	return doc, data, nil
}

// readUnits reads the inputs file of every unit Workspace listed next to a
// base Workspace and keeps those whose inputs carry the variable regions,
// which must hold the base's value.
func (rr *RegionsRoute) readUnits(ctx context.Context, w http.ResponseWriter, scope gitwrite.Scope, bases []baseFile, oldRaw json.RawMessage) ([]*unitInputs, bool) {
	units := []*unitInputs{}
	for _, b := range bases {
		dir := "clusters/" + rr.FQDN + "/regions/" + b.region + "/" + rootDir
		content, _, err := rr.Git.Read(ctx, scope, FleetRepo, dir+"kustomization.yaml")
		if errors.Is(err, gitwrite.ErrNotFound) {
			kitKeyRefuse(w, http.StatusConflict, "no-kustomization", "", "region "+b.region+" holds the base Workspace but no "+rootDir+"kustomization.yaml")
			return nil, false
		} else if err != nil {
			gitRefuse(w, "read "+dir+"kustomization.yaml", err)
			return nil, false
		}
		var k struct {
			Resources []string `json:"resources"`
		}
		if err := yaml.Unmarshal(content, &k); err != nil {
			kitKeyRefuse(w, http.StatusConflict, "bad-document", "", dir+"kustomization.yaml: its resources are not a list of names")
			return nil, false
		}
		for _, res := range k.Resources {
			m := unitWorkspaceRe.FindStringSubmatch(res)
			if m == nil || m[1] == "sovereign-base" {
				continue
			}
			u, ok := rr.readUnit(ctx, w, scope, dir, m[1], oldRaw)
			if !ok {
				return nil, false
			}
			if u != nil {
				units = append(units, u)
			}
		}
	}
	return units, true
}

// readUnit reads the inputs file of the unit Workspace u; nil when its
// inputs do not carry the variable regions.
func (rr *RegionsRoute) readUnit(ctx context.Context, w http.ResponseWriter, scope gitwrite.Scope, dir, u string, oldRaw json.RawMessage) (*unitInputs, bool) {
	path := dir + u + "-inputs.yaml"
	content, sha, err := rr.Git.Read(ctx, scope, FleetRepo, path)
	if errors.Is(err, gitwrite.ErrNotFound) {
		kitKeyRefuse(w, http.StatusConflict, "no-unit-inputs", "", "the unit Workspace "+u+" is listed but "+path+" is not there")
		return nil, false
	} else if err != nil {
		gitRefuse(w, "read "+path, err)
		return nil, false
	}
	doc, vars, err := readUnitInputs(content, u+"-inputs")
	if err != nil {
		kitKeyRefuse(w, http.StatusConflict, "bad-document", "", path+": "+err.Error())
		return nil, false
	}
	v, held := vars[regionsVar]
	if !held {
		return nil, true
	}
	if !sameValue(v, oldRaw) {
		kitKeyRefuse(w, http.StatusConflict, "per-unit-input", "", path+": "+regionsVar+" is not the base Workspace's")
		return nil, false
	}
	return &unitInputs{path: path, sha: sha, doc: doc, vars: vars}, true
}

// readUnitInputs parses a document that must be the ConfigMap
// catalyst-infra/<name> whose key inputs.auto.tfvars.json is a JSON object.
func readUnitInputs(content []byte, name string) (map[string]interface{}, map[string]json.RawMessage, error) {
	var o map[string]interface{}
	if err := yaml.Unmarshal(content, &o); err != nil || o == nil {
		return nil, nil, errors.New("not one YAML object")
	}
	meta, _ := o["metadata"].(map[string]interface{})
	if o["apiVersion"] != "v1" || o["kind"] != "ConfigMap" || meta["name"] != name || meta["namespace"] != "catalyst-infra" {
		return nil, nil, errors.New("not the ConfigMap catalyst-infra/" + name)
	}
	data, _ := o["data"].(map[string]interface{})
	raw, _ := data[inputsKey].(string)
	var vars map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &vars); err != nil || vars == nil {
		return nil, nil, errors.New("data." + inputsKey + " is not a JSON object")
	}
	return o, vars, nil
}

// meshTag is the part of a region's ClusterMesh name its code gives: the code
// without digits, runs of hyphens made one, no hyphen at either end.
func meshTag(code string) string {
	return strings.Trim(dashRun.ReplaceAllString(digitRun.ReplaceAllString(code, ""), "-"), "-")
}

// newFolder appends the new region to every document's region lists and
// returns the new region's folder name and files. A nil folder with a nil
// refusal means the answer is written.
func (rr *RegionsRoute) newFolder(ctx context.Context, w http.ResponseWriter, scope gitwrite.Scope, docs []*varsDoc, regions []string, entries []regionEntry, req addRegionBody, cloudRegion, changeID string) (string, []newFile, *refusal) {
	var primary, template *varsDoc
	for _, d := range docs {
		switch d.str(regionRoleKey) {
		case "primary":
			if primary != nil {
				return "", nil, refuseWith(http.StatusConflict, "two-primaries", "", "regions "+primary.region+" and "+d.region+" are both primary")
			}
			primary = d
		case "secondary":
			if template == nil {
				template = d
			}
		}
	}
	if primary == nil {
		return "", nil, refuseWith(http.StatusConflict, "no-primary", "", "no region's "+VariablesFile+" has "+regionRoleKey+" primary")
	}
	if template == nil {
		if len(docs) != 1 || len(entries) != 1 {
			return "", nil, refuseWith(http.StatusConflict, "no-secondary", "", "no region's "+VariablesFile+" has "+regionRoleKey+" secondary to make the new region's from")
		}
		// The Sovereign's one region. What a second one has and the first has
		// not, its ClusterMesh name, its peers and its mesh, is left out.
		template = primary
	}
	code0 := entries[0].Code
	if strings.Count(primary.region, code0) != 1 {
		return "", nil, refuseWith(http.StatusConflict, "unknown-folder-name", "", "the primary region's folder "+primary.region+" does not hold its code "+code0+" once")
	}
	i := strings.Index(primary.region, code0)
	prefix, suffix := primary.region[:i], primary.region[i+len(code0):]
	newID := prefix + req.Code + suffix
	for _, region := range regions {
		if region == newID {
			return "", nil, refuseWith(http.StatusConflict, "region-exists", "code", "the folder of region "+newID+" is there already")
		}
	}
	if !strings.HasPrefix(template.region, prefix) || !strings.HasSuffix(template.region, suffix) || len(template.region) <= len(prefix)+len(suffix) {
		return "", nil, refuseWith(http.StatusConflict, "unknown-folder-name", "", "the folder "+template.region+" is not named like "+primary.region)
	}
	templateCode := strings.TrimSuffix(strings.TrimPrefix(template.region, prefix), suffix)
	meshName, meshID, f := newMesh(docs, primary, template, templateCode, req.Code, entries)
	if f != nil {
		return "", nil, f
	}
	for _, d := range docs {
		if err := appendRegionLists(d, newID, *req.WorkerCount); err != nil {
			return "", nil, refuseWith(http.StatusConflict, "bad-document", "", d.path+": "+err.Error())
		}
	}
	vars, f := newVariables(primary, template, docs, newRegion{id: newID, role: req.Role, cloudRegion: cloudRegion, meshName: meshName, meshID: meshID, count: len(entries) + 1, workers: *req.WorkerCount}, changeID)
	if f != nil {
		return "", nil, f
	}
	folder := []newFile{{name: "sovereign-variables.yaml", content: vars}}
	dir := "clusters/" + rr.FQDN + "/regions/" + template.region + "/" + rootDir
	for _, name := range copiedRootFiles {
		content, _, err := rr.Git.Read(ctx, scope, FleetRepo, dir+name)
		if errors.Is(err, gitwrite.ErrNotFound) {
			continue
		} else if err != nil {
			gitRefuse(w, "read "+dir+name, err)
			return "", nil, nil
		}
		out, err := stampChangeID(content, changeID)
		if err == nil && template == primary {
			err = ownsNoRegion(content, primary.region)
		}
		if err != nil {
			return "", nil, refuseWith(http.StatusConflict, "bad-document", "", dir+name+": "+err.Error())
		}
		folder = append(folder, newFile{name: name, content: out})
	}
	resources := make([]string, len(folder))
	for i, f := range folder {
		resources[i] = f.name
	}
	k, err := yaml.Marshal(map[string]interface{}{"apiVersion": "kustomize.config.k8s.io/v1beta1", "kind": "Kustomization", "resources": resources})
	if err != nil {
		return "", nil, refuseWith(http.StatusInternalServerError, "bad-document", "", "kustomization.yaml: "+err.Error())
	}
	return newID, append(folder, newFile{name: "kustomization.yaml", content: k}), nil
}

// ownsNoRegion refuses a root Kustomization of the primary region that carries
// values of that region: an inline map of substitutes, or the region's name.
func ownsNoRegion(content []byte, region string) error {
	var o struct {
		Spec struct {
			PostBuild struct {
				Substitute map[string]interface{} `json:"substitute"`
			} `json:"postBuild"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(content, &o); err != nil {
		return err
	}
	if len(o.Spec.PostBuild.Substitute) > 0 || strings.Contains(string(content), region) {
		return errors.New("it carries values of the region " + region + " that another region must not take")
	}
	return nil
}

// newMesh is the new region's ClusterMesh name and id: the template's name
// with the template's tag replaced by the new code's, and the primary's id
// plus the new region's index. Both must be free. The name is empty, and only
// the region's first boot writes it, when the template is the primary, whose
// name has another form, or has no name of its own.
func newMesh(docs []*varsDoc, primary, template *varsDoc, templateCode, code string, entries []regionEntry) (string, string, *refusal) {
	tag, oldTag := meshTag(code), meshTag(templateCode)
	if tag == "" {
		return "", "", refuseWith(http.StatusBadRequest, "bad-code", "code", "code "+code+" leaves no letters for the ClusterMesh name")
	}
	name := template.str(meshNameKey)
	if _, held := template.data[meshNameKey]; template == primary || !held {
		if f := meshNameFree(primary.str(meshNameKey), code, entries); f != nil {
			return "", "", f
		}
		name = ""
	} else {
		if oldTag == "" || !strings.HasSuffix(name, oldTag) {
			return "", "", refuseWith(http.StatusConflict, "unknown-mesh-name", "", "the ClusterMesh name "+name+" of region "+template.region+" does not end in "+oldTag)
		}
		name = strings.TrimSuffix(name, oldTag) + tag
	}
	base, err := strconv.Atoi(primary.str(meshIDKey))
	if err != nil || base < 1 {
		return "", "", refuseWith(http.StatusConflict, "bad-document", "", primary.path+": "+meshIDKey+" is not a whole number")
	}
	id := base + len(entries)
	if id > maxMeshID {
		return "", "", refuseWith(http.StatusConflict, "mesh-id-taken", "", fmt.Sprintf("the ClusterMesh id %d is above %d", id, maxMeshID))
	}
	for _, d := range docs {
		if name != "" && d.str(meshNameKey) == name {
			return "", "", refuseWith(http.StatusConflict, "mesh-name-taken", "code", "region "+d.region+" has the ClusterMesh name "+name+" the code "+code+" gives")
		}
		if d.str(meshIDKey) == strconv.Itoa(id) {
			return "", "", refuseWith(http.StatusConflict, "mesh-id-taken", "", "region "+d.region+" has the ClusterMesh id "+strconv.Itoa(id))
		}
	}
	return name, strconv.Itoa(id), nil
}

// meshNameFree refuses a code whose ClusterMesh name, which the first boot
// gives, a region of the Sovereign has: a cloud whose names drop the digits of
// the code gives dxb1 and dxb2 one name. Where the primary's name ends in its
// whole code, digits too, two codes never give one name.
func meshNameFree(primaryName, code string, entries []regionEntry) *refusal {
	if c := entries[0].Code; digitRun.MatchString(c) && strings.HasSuffix(primaryName, c) {
		return nil
	}
	for _, e := range entries {
		if meshTag(e.Code) == meshTag(code) {
			return refuseWith(http.StatusConflict, "mesh-name-taken", "code", "the region "+e.Code+" has the ClusterMesh name the code "+code+" gives: the two differ in digits only")
		}
	}
	return nil
}

// appendRegionLists appends the new region to the document's
// SOVEREIGN_REGIONS_JSON, a copy of its last entry, and to its
// SOVEREIGN_CONFIGURED_REGIONS_YAML.
func appendRegionLists(d *varsDoc, newID string, workers int) error {
	var items []json.RawMessage
	if err := json.Unmarshal([]byte(d.str(regionsJSONKey)), &items); err != nil || len(items) == 0 {
		return errors.New(regionsJSONKey + " is not a list of regions")
	}
	for _, it := range items {
		var e struct {
			CloudRegion string `json:"cloudRegion"`
		}
		if json.Unmarshal(it, &e) == nil && e.CloudRegion == newID {
			return errors.New(regionsJSONKey + " lists " + newID + " already")
		}
	}
	var last map[string]json.RawMessage
	if err := json.Unmarshal(items[len(items)-1], &last); err != nil || last == nil {
		return errors.New("the last entry of " + regionsJSONKey + " is not an object")
	}
	last["cloudRegion"], _ = json.Marshal(newID)
	last["workerCount"], _ = json.Marshal(workers)
	entry, err := json.Marshal(last)
	if err != nil {
		return err
	}
	list, err := json.Marshal(append(items, entry))
	if err != nil {
		return err
	}
	var configured []string
	if err := json.Unmarshal([]byte(d.str(configuredRegionsKey)), &configured); err != nil || len(configured) == 0 {
		return errors.New(configuredRegionsKey + " is not a list of region names")
	}
	for _, c := range configured {
		if c == newID {
			return errors.New(configuredRegionsKey + " lists " + newID + " already")
		}
	}
	names, err := json.Marshal(append(configured, newID))
	if err != nil {
		return err
	}
	d.data[regionsJSONKey], d.data[configuredRegionsKey] = string(list), string(names)
	return nil
}

// newRegion is what the route computes for the new region; count is the
// number of regions with it, workers its number of worker machines.
type newRegion struct {
	id, role, cloudRegion, meshName, meshID string
	count, workers                          int
}

// registryPerRegionKey is "true" in a region with a registry of its own: every
// region of a Sovereign installed since ADR-0048, and every region added.
const registryPerRegionKey = "SOVEREIGN_REGISTRY_PER_REGION"

// Values a module line gives from the number of regions.
const (
	sharedPGHost   = "shared-pg-rw.shared-data.svc.cluster.local"
	sharedPGMesh   = "shared-pg-mesh-rw.shared-data.svc.cluster.local"
	narrowPodRange = "10.42.0.0/15"
	widePodRange   = "10.40.0.0/13"
)

// countKeys are the keys a module line feeds from the number of regions or a
// region's position in their list, computed as that line does for the
// nr.count regions after the addition. A key the template does not hold
// stays out; the two mesh switches are written while the mesh is on, as
// tftpl:686-690 writes them.
func countKeys(primary, template *varsDoc, docs []*varsDoc, nr newRegion, lbKey string) (map[string]string, error) {
	out := map[string]string{}
	put := func(k, v string) {
		if _, ok := template.data[k]; ok {
			out[k] = v
		}
	}
	n := nr.count
	// pod_supernet: infra/providers/<cloud>/main.tf:209 and :102.
	if n <= 2 {
		put("CILIUM_NATIVE_ROUTING_CIDR", narrowPodRange)
	} else {
		put("CILIUM_NATIVE_ROUTING_CIDR", widePodRange)
	}
	// sovereign_cnpg_instances and continuum_enabled: :1379-1380 and :916-917.
	put("SOVEREIGN_CNPG_INSTANCES", map[bool]string{true: "2", false: "1"}[n > 1])
	put("CONTINUUM_ENABLED", strconv.FormatBool(n > 1))
	// The second replica of the database operator needs a second machine that
	// takes workloads. Two workers are that on every cloud; one worker is not
	// where the control plane takes none.
	put("CNPG_OPERATORS", map[bool]string{true: "2", false: "1"}[nr.workers >= 2])
	// The lists, every region in order with the new one appended by
	// appendRegionLists: :1363-1372 and :922-925.
	out[regionsJSONKey], out[configuredRegionsKey] = template.str(regionsJSONKey), template.str(configuredRegionsKey)
	var configured []string
	if err := json.Unmarshal([]byte(template.str(configuredRegionsKey)), &configured); err != nil || len(configured) < 2 {
		return nil, errors.New(template.path + ": " + configuredRegionsKey + " is not a list of region names")
	}
	// primary_region_canonical_label, regions[0]: :1350 and :888.
	put("SOVEREIGN_PRIMARY_REGION", configured[0])
	replica := ""
	if n > 1 {
		r, err := replicaOf(docs, configured, lbKey, nr)
		if err != nil {
			return nil, err
		}
		replica = r
	}
	put("SOVEREIGN_REPLICA_REGION", replica)
	// The database hosts on the replica: tftpl:750, :752 and :756.
	shared := template.str("SOVEREIGN_ENABLE_SHARED_PG") == "true"
	for k, own := range map[string]string{
		"SOVEREIGN_GITEA_PG_HOST":    "gitea-pg-rw.gitea.svc.cluster.local",
		"SOVEREIGN_HARBOR_PG_HOST":   "harbor-pg-rw.harbor.svc.cluster.local",
		"SOVEREIGN_KEYCLOAK_PG_HOST": sharedPGHost,
	} {
		switch {
		case shared && replica == "":
			put(k, sharedPGHost)
		case shared:
			put(k, sharedPGMesh)
		default:
			put(k, own)
		}
	}
	// An added region has a registry of its own, with its own database, its
	// credentials and its own path in the bucket (ADR-0048), filled from the
	// writer region's (ADR-0086), whatever the other regions have: these are the
	// lines its first boot writes.
	for k, v := range map[string]string{
		registryPerRegionKey:              "true",
		"SOVEREIGN_HARBOR_PG_OWN_CLUSTER": "true",
		"SOVEREIGN_HARBOR_PG_HOST":        "harbor-pg-rw.harbor.svc.cluster.local",
		"SOVEREIGN_HARBOR_PG_SECRET":      "harbor-region-database-secret",
		"SOVEREIGN_REGISTRY_STORAGE_PATH": "regions/" + nr.id,
		"SOVEREIGN_REGISTRY_FILL":         "true",
		"RELEASE_SYNC_DNS_POLICY":         "Default",
		"RELEASE_SYNC_SCHEDULE":           "*/10 * * * *",
	} {
		out[k] = v
	}
	// The mesh is on with a replica and a peer list: tftpl:686-690, the
	// list non-empty from the second region on (:2425-2433).
	if template != primary && replica != "" && template.str(peersKey) != "" {
		out["CILIUM_MESH_ENABLED"], out["CILIUM_MESH_AUTH_MODE"] = "true", "cluster"
	}
	// The first region's, taken from the primary: local.cloud_region :41,
	// :1405-1406.
	for _, k := range []string{"CLOUD_REGION", "OBJECT_STORAGE_ENDPOINT", "OBJECT_STORAGE_REGION"} {
		if _, ok := primary.data[k]; ok {
			out[k] = primary.str(k)
		}
	}
	return out, nil
}

// replicaOf is SOVEREIGN_REPLICA_REGION for the list after the addition. A
// module that writes a load balancer location (lbKey) keys every region but
// the first "<location>-<index>" and takes the region of the first key in
// sorted order (:889-891 over :552-556); the other takes the second region
// of the list (:1351).
func replicaOf(docs []*varsDoc, configured []string, lbKey string, nr newRegion) (string, error) {
	if lbKey == "" {
		return configured[1], nil
	}
	best, replica := "", ""
	for i := 1; i < len(configured); i++ {
		loc := nr.cloudRegion
		if configured[i] != nr.id {
			loc = ""
			for _, d := range docs {
				if d.region == configured[i] {
					loc = d.str(lbKey)
				}
			}
		}
		if loc == "" {
			return "", errors.New("no region's " + VariablesFile + " gives the " + lbKey + " of " + configured[i])
		}
		if key := loc + "-" + strconv.Itoa(i); replica == "" || key < best {
			best, replica = key, configured[i]
		}
	}
	return replica, nil
}

// newVariables is the new region's document sovereign-variables, made key by
// key by variableClasses: the template's copied keys; the computed keys,
// those of the region count by countKeys; no left-out key.
func newVariables(primary, template *varsDoc, docs []*varsDoc, nr newRegion, changeID string) ([]byte, *refusal) {
	raw, err := yaml.Marshal(template.doc)
	if err != nil {
		return nil, refuseWith(http.StatusInternalServerError, "bad-document", "", template.path+": "+err.Error())
	}
	doc, data, err := readVariablesDoc(raw)
	if err != nil {
		return nil, refuseWith(http.StatusInternalServerError, "bad-document", "", template.path+": "+err.Error())
	}
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if classOf(k) == 0 {
			return nil, refuseWith(http.StatusConflict, "unknown-variable-key", "", template.path+": the route's table of variables does not know "+k+"; it copies no key it does not know")
		}
	}
	held := map[string]bool{}
	for i, k := range ownRegionKeys {
		v, ok := data[k]
		held[k] = ok
		if !ok && i >= 2 {
			continue
		}
		if v != template.region {
			return nil, refuseWith(http.StatusConflict, "bad-document", "", template.path+": "+k+" does not name the region's folder "+template.region)
		}
	}
	for _, k := range keys {
		if classOf(k) == classCopied && data[k] == template.region && !crossRegionKeys[k] {
			return nil, refuseWith(http.StatusConflict, "unknown-region-key", "", template.path+": "+k+" names the region "+template.region+" and the route copies it to every region")
		}
	}
	local, _ := data[localRegistryKey].(string)
	if local == "" {
		return nil, refuseWith(http.StatusConflict, "no-local-registry", "", template.path+": "+localRegistryKey+" is empty; the new region consumes its own registry")
	}
	peers, peersHeld := data[peersKey].(string)
	parentMail := map[string]string{}
	notifyURL, _ := data["ORIGIN_PARENT_NOTIFY_URL"].(string)
	// ADR-0045: in the mode local the address alone sends the console's codes.
	if data["MAIL_MODE"] == "parent" || (data["MAIL_MODE"] == "local" && notifyURL != "") {
		for _, k := range []string{"ORIGIN_PARENT_FQDN", "ORIGIN_PARENT_NOTIFY_URL"} {
			parentMail[k], _ = data[k].(string)
		}
	}
	var lbKeys []string
	for _, k := range keys {
		if classOf(k) != classCopied {
			delete(data, k)
		}
		if classOf(k) == classComputed && strings.HasSuffix(k, lbLocationSuffix) {
			lbKeys = append(lbKeys, k)
		}
	}
	computed := map[string]string{}
	for i, k := range ownRegionKeys {
		if held[k] || i < 2 {
			computed[k] = nr.id
		}
	}
	computed[regionRoleKey] = nr.role
	computed["SECONDARY_HR_SUSPEND"] = strconv.FormatBool(nr.role != "primary")
	computed["SECONDARY_EDGE_SUSPEND"] = strconv.FormatBool(nr.role == "primary")
	for k, v := range localConsume {
		computed[k] = v
	}
	// ADR-0044: MAIL_MODE parent is copied to every region, and rule 3 of the
	// document wants the parent it sends through beside it.
	for k, v := range parentMail {
		computed[k] = v
	}
	computed["REGISTRY_HOST"] = local
	computed[meshIDKey] = nr.meshID
	if nr.meshName != "" {
		computed[meshNameKey] = nr.meshName
	}
	for _, k := range lbKeys {
		computed[k] = nr.cloudRegion
	}
	if peersHeld && template != primary {
		list, whole, err := meshPeers(docs, peers)
		if err != nil {
			return nil, refuseWith(http.StatusConflict, "bad-document", "", err.Error())
		}
		if whole {
			computed[peersKey] = list
		}
	}
	lbKey := ""
	if len(lbKeys) > 0 {
		lbKey = lbKeys[0]
	}
	counted, err := countKeys(primary, template, docs, nr, lbKey)
	if err != nil {
		return nil, refuseWith(http.StatusConflict, "bad-document", "", err.Error())
	}
	for k, v := range counted {
		computed[k] = v
	}
	// The table decides: a key it does not class computed keeps the
	// template's value (copied) or stays out (left out).
	for k, v := range computed {
		if classOf(k) == classComputed {
			data[k] = v
		}
	}
	meta, _ := doc["metadata"].(map[string]interface{})
	annotations, _ := meta["annotations"].(map[string]interface{})
	if annotations == nil {
		annotations = map[string]interface{}{}
	}
	annotations[changeIDAnnotation] = changeID
	annotations[substituteAnnotation] = "disabled"
	annotations[ssaAnnotation] = "Merge"
	meta["annotations"] = annotations
	out, err := yaml.Marshal(doc)
	if err != nil {
		return nil, refuseWith(http.StatusInternalServerError, "bad-document", "", err.Error())
	}
	return out, nil
}

// meshPeers is the new region's CILIUM_MESH_PEERS_JSON: the entry of every
// existing region, taken from the lists of the other regions, in which each
// region lists every region but itself (huawei/main.tf:2417-2433). An empty
// list of the template, the mesh off, stays empty. whole is false when an
// existing region is in no region's list; the key is then left out, and the
// region's first boot writes it live (_shared/cloudinit-control-plane.tftpl
// :686-690).
func meshPeers(docs []*varsDoc, templatePeers string) (list string, whole bool, err error) {
	if templatePeers == "" {
		return "", true, nil
	}
	byName := map[string]json.RawMessage{}
	for _, d := range docs {
		raw := d.str(peersKey)
		if raw == "" {
			continue
		}
		var items []json.RawMessage
		if err := json.Unmarshal([]byte(raw), &items); err != nil {
			return "", false, errors.New(d.path + ": " + peersKey + " is not a list of peers")
		}
		for _, it := range items {
			var e struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(it, &e) != nil || e.Name == "" {
				return "", false, errors.New(d.path + ": an entry of " + peersKey + " has no name")
			}
			if _, ok := byName[e.Name]; !ok {
				byName[e.Name] = it
			}
		}
	}
	out := make([]json.RawMessage, 0, len(docs))
	for _, d := range docs {
		it, ok := byName[d.str(meshNameKey)]
		if !ok {
			return "", false, nil
		}
		out = append(out, it)
	}
	b, err := json.Marshal(out)
	if err != nil {
		return "", false, err
	}
	return string(b), true, nil
}

// stampChangeID returns the object with the change id annotation set.
func stampChangeID(content []byte, changeID string) ([]byte, error) {
	var o map[string]interface{}
	if err := yaml.Unmarshal(content, &o); err != nil || o == nil {
		return nil, errors.New("not one YAML object")
	}
	meta, _ := o["metadata"].(map[string]interface{})
	if meta == nil {
		return nil, errors.New("it has no metadata")
	}
	annotations, _ := meta["annotations"].(map[string]interface{})
	if annotations == nil {
		annotations = map[string]interface{}{}
	}
	annotations[changeIDAnnotation] = changeID
	meta["annotations"] = annotations
	return yaml.Marshal(o)
}

// setDoc returns the variables document with its changed data and the
// change id.
func (d *varsDoc) setDoc(changeID string) ([]byte, error) {
	meta, _ := d.doc["metadata"].(map[string]interface{})
	annotations, _ := meta["annotations"].(map[string]interface{})
	if annotations == nil {
		annotations = map[string]interface{}{}
	}
	annotations[changeIDAnnotation] = changeID
	meta["annotations"] = annotations
	return yaml.Marshal(d.doc)
}

// commit writes every change as one commit and answers 202.
func (rr *RegionsRoute) commit(ctx context.Context, w http.ResponseWriter, claims *auth.Claims, changeID string, regions []string, bases []baseFile,
	newRaw json.RawMessage, units []*unitInputs, docs []*varsDoc, newID string, folder []newFile) {
	all := append(append([]string{}, regions...), newID)
	change := gitwrite.Change{Scope: gitwrite.RegionPlatform(rr.FQDN, []string{"root"}, all), Repo: FleetRepo,
		Summary: "add-region: " + newID, ChangeID: changeID, Via: gitwrite.ViaAPI}
	if claims.Email != "" {
		change.Author = gitwrite.Identity{Name: claims.Email, Email: claims.Email}
	}
	paths := []string{}
	add := func(path string, content []byte, ifMatch string) {
		change.Files = append(change.Files, gitwrite.FileChange{Path: path, Op: gitwrite.OpUpsert, Content: content, IfMatch: ifMatch})
		paths = append(paths, path)
	}
	end := rr.Now().UTC().Add(MaxWindow).Truncate(time.Second).Format(time.RFC3339)
	for _, b := range bases {
		out, err := setWindow(b.doc, windowPolicies, end, changeID)
		if err != nil {
			kitKeyRefuse(w, http.StatusInternalServerError, "bad-document", "", b.path+": "+err.Error())
			return
		}
		add(b.path, out, b.sha)
		b.inputs.vars[regionsVar] = newRaw
		if out, err = setInputs(b.inputs, changeID); err != nil {
			kitKeyRefuse(w, http.StatusInternalServerError, "bad-document", "", b.inputs.path+": "+err.Error())
			return
		}
		add(b.inputs.path, out, b.inputs.sha)
	}
	for _, u := range units {
		u.vars[regionsVar] = newRaw
		out, err := setInputs(&inputsFile{path: u.path, sha: u.sha, doc: u.doc, vars: u.vars}, changeID)
		if err != nil {
			kitKeyRefuse(w, http.StatusInternalServerError, "bad-document", "", u.path+": "+err.Error())
			return
		}
		add(u.path, out, u.sha)
	}
	for _, d := range docs {
		out, err := d.setDoc(changeID)
		if err != nil {
			kitKeyRefuse(w, http.StatusInternalServerError, "bad-document", "", d.path+": "+err.Error())
			return
		}
		add(d.path, out, d.sha)
	}
	dir := "clusters/" + rr.FQDN + "/regions/" + newID + "/" + rootDir
	for _, f := range folder {
		add(dir+f.name, f.content, gitwrite.AbsentSHA)
	}
	res, err := rr.Git.Commit(ctx, change)
	if err != nil {
		gitRefuse(w, "commit", err)
		return
	}
	if rr.Log != nil {
		rr.Log.Info("region added by commit", "region", newID, "paths", paths, "commit", res.Commit, "committed", res.Committed)
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"commit": res.Commit, "paths": paths, "region": newID})
}
