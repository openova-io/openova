# Contract C4: Git layout and commit library

Part 1 is the Go package `gitwrite`, the one way platform code commits intent to Git.
Part 2 is where intent lives in the platform's Git repositories. The work packages named
in parentheses build what they name. A change to this contract is a pull request of the
control-plane area (CTL), or of the package that a line below names.

## 1. Go package `gitwrite`

Import path `github.com/openova-io/openova/core/controllers/pkg/gitwrite` (CTL-110). It
calls the existing client `core/controllers/pkg/gitea` and nothing else. It is the only
package allowed to author files under an `intent/` path.

```go
package gitwrite

// Repo names one repository. Branch "" means "main".
type Repo struct {
	Owner  string
	Name   string
	Branch string
}

// Identity is a Git author or committer.
type Identity struct {
	Name  string
	Email string
}

type Op string

const (
	OpUpsert Op = "upsert" // create the file or replace its content
	OpDelete Op = "delete" // delete the file; deleting an absent file is not an error
)

// AbsentSHA as IfMatch means "the file must not exist".
const AbsentSHA = "absent"

// FileChange is one file in a commit.
type FileChange struct {
	Path    string // repository-relative, no leading slash, no ".." element
	Op      Op
	Content []byte // ignored for OpDelete
	IfMatch string // "" no precondition; AbsentSHA; or the blob SHA the file must have
}

type Via string

const (
	ViaConsole    Via = "console"
	ViaAPI        Via = "api"
	ViaMCP        Via = "mcp"
	ViaEvent      Via = "event"      // a projected database decision
	ViaController Via = "controller" // adoption commits and rendered files
)

// Mode is how Commit delivers a Change (CTL-700).
type Mode string

const (
	ModeDirect      Mode = "direct"       // commit to the branch of Repo; "" means the same
	ModePullRequest Mode = "pull-request" // commit to ChangeBranch(ChangeID), open a pull request into main
	ModeOwnBranch   Mode = "own-branch"   // commit to the branch of Repo, not main; created from main when missing
)

// Change is one atomic commit.
type Change struct {
	Scope    Scope             // selects the robot and the allowed paths; required
	Repo     Repo              // required
	Files    []FileChange      // 1..200; paths unique
	Summary  string            // first line of the message, 1..72 characters, required
	Author   Identity          // the person; zero value means the robot is also the author
	ChangeID string            // required; from NewChangeID
	Via      Via               // required
	Trailers map[string]string // extra trailers; keys match ^[A-Z][A-Za-z-]*$; default nil
	Mode     Mode              // "" or ModeDirect: commit to Repo's branch; ModePullRequest: semantics 11; ModeOwnBranch: semantics 12
}

type FileResult struct {
	Path    string
	BlobSHA string // "" for a deleted file
}

type Result struct {
	Commit         string // commit SHA; the current head when Committed is false
	Committed      bool   // false when every file already had the wanted content
	Files          []FileResult
	PullRequestURL string // the pull request of a ModePullRequest change; "" otherwise
}

type Entry struct {
	Path    string
	BlobSHA string
	IsDir   bool
}

// Writer is what handlers, controllers and consumers depend on.
type Writer interface {
	// Commit applies all files in one commit or none.
	Commit(ctx context.Context, c Change) (Result, error)
	// Read returns a file and its blob SHA. A missing file returns ErrNotFound.
	Read(ctx context.Context, s Scope, r Repo, path string) (content []byte, blobSHA string, err error)
	// List returns the entries directly under dir. A missing dir returns an empty slice.
	List(ctx context.Context, s Scope, r Repo, dir string) ([]Entry, error)
}

// Scope binds a robot identity to the path prefixes it may write.
type Scope struct {
	Name     string   // "fleet-intent", "fleet-evidence", "org-intent", "catalog", "fleet-rendered", "org-rendered", "cluster-rendered", "region-platform", "continuum-fleet", "continuum-org"
	Robot    string   // Gitea user whose token is used and who is the committer
	Prefixes []string // a Change may only touch paths under one of these; "" allows every path
}

func FleetIntent(sovereignFQDN string) Scope   // robot "catalyst-fleet-bot", prefix "clusters/<fqdn>/intent/"
func FleetEvidence(sovereignFQDN string) Scope // robot "catalyst-fleet-bot", prefix "clusters/<fqdn>/evidence/"  (CMP-071)
func OrgIntent(slug string) Scope              // robot "<slug>-iac-bot",     prefix "intent/"
func Catalog() Scope                           // robot "catalyst-fleet-bot", prefix ""
func FleetRendered(sovereignFQDN string) Scope // robot SharedRobot, prefixes "clusters/<fqdn>/regions/", "clusters/<fqdn>/continuum/"  (CTL-260)
func OrgRendered() Scope                       // robot SharedRobot, prefixes "regions/", "vcluster/", "continuum/"  (CTL-260)
func ClusterRendered(folder, name string, clusters []string) Scope // robot SharedRobot, prefix "clusters/<cluster>/<folder>/<name>/" per cluster  (CTL-260)
func ContinuumFleet(sovereignFQDN string) Scope // robot ContinuumRobot, the prefixes of FleetRendered  (CTL-638)
func ContinuumOrg() Scope                       // robot ContinuumRobot, prefixes "regions/", "continuum/"  (CTL-638)
func Summary(text string) string               // the first line of text, cut to 72 characters
func Check(c Change) error                     // what Commit refuses before any network call (items 4 to 6); for test doubles

// SharedRobot names the identity behind the token the controllers use today (CATALYST_GITEA_TOKEN).
const SharedRobot = "catalyst-shared"

// ContinuumRobot is the robot of Continuum on the writer region's Git server.  (CTL-638)
const ContinuumRobot = "catalyst-continuum-bot"

// TokenSource returns the access token of a robot.
type TokenSource interface {
	Token(ctx context.Context, robot string) (string, error)
}

// SharedTokenSource returns the same token for every robot. With it, the committer
// of every commit is SharedRobot whatever Scope.Robot says. Used until CTL-126.
func SharedTokenSource(token string) TokenSource

// RobotTokenFile returns the token of one robot from a mounted file, read for each
// request, and an error for every other robot.  (CTL-638)
func RobotTokenFile(robot, path string) TokenSource

type Config struct {
	BaseURL     string        // Gitea base URL, in-cluster; required
	Tokens      TokenSource   // required
	RobotDomain string        // e-mail domain of robot identities; required; "robots.<sovereign-fqdn>"
	HTTPTimeout time.Duration // default 15s
	MaxRetries  int           // default 3; used only when no FileChange has IfMatch set
}

func New(cfg Config) (*Client, error) // *Client implements Writer
func NewChangeID() string             // 26-character ULID
func ChangeBranch(changeID string) string // "change/" + changeID: the branch of a ModePullRequest change

var (
	ErrNotFound      = errors.New("gitwrite: not found")
	ErrForbiddenPath = errors.New("gitwrite: path outside the scope")
	ErrSecretContent = errors.New("gitwrite: content holds a Secret object")
	ErrInvalid       = errors.New("gitwrite: invalid change")
	ErrUnavailable   = errors.New("gitwrite: git server unavailable")
)

// ConflictError is returned when an IfMatch precondition fails.
type ConflictError struct {
	Path    string
	Want    string // the IfMatch value
	Current string // current blob SHA, "" if the file is absent
}

func (e *ConflictError) Error() string
func IsConflict(err error) bool
```

Package `gitwrite/fake` provides `fake.New() *fake.Writer`, an in-memory `Writer` with the
same semantics, for tests.

Region scopes (CTL-112): `RegionPlatform(fqdn, modules, regionIDs)` has robot
`catalyst-fleet-bot` and allows only `clusters/<fqdn>/regions/<listed region>/platform/<listed module>/**`;
an empty list refuses every commit. `Regions` lists the region folders. `WriteAllRegions`
writes the same files into every listed region folder in one commit, with compare-and-swap
on the file of the first region in sorted order.

Record scope (CMP-071): `FleetEvidence(fqdn)` has robot `catalyst-fleet-bot` and allows only
`clusters/<fqdn>/evidence/**`. A Sovereign FQDN that is empty, `.`, `..` or holds a `/` gives no
prefix, so the scope refuses every commit.

Rendered scopes (CTL-260): the controllers commit the files they render through these, `Via:
controller`, one commit per repository where a loop of single-file writes stood before.
`FleetRendered(fqdn)` covers the region folders and the transition leases of the fleet
repository (an FQDN that is not a valid name gives no prefix); `OrgRendered()` the same places
of an Organization repository and its `vcluster/` tree. `ClusterRendered("environments", env,
hosts)` covers the per-Environment repository `<org><suffix>` of the environment-controller,
`ClusterRendered("applications", app, regions)` the pre-ADR-0015 per-Application repository
`<org>/<app>`, whose files the application-controller only deletes. The organization-controller
commits the placeholder `intent/.keep.yaml` with `OrgIntent(slug)`.

Continuum's scopes (CTL-638): Continuum of every region commits as its own robot
`catalyst-continuum-bot`, through `ContinuumFleet(fqdn)` in the fleet repository and
`ContinuumOrg()` in an Organization repository, with `RobotTokenFile`. The robot is a
restricted user of the writer region's Git server, without administrator rights. The hook of
the platform chart creates it and mints its token (scope `write:repository`) into the key
`continuum-token` of `catalyst-system/catalyst-gitea-token`. Before the token it gives the
robot write access to the fleet repository and to each `<slug>/catalyst-tenant` that is there;
the organization-controller gives it for those made later. The Sovereign's API copies that key
alone to each region that is not the writer.

Semantics:

1. **Atomic.** One call to `POST /api/v1/repos/{owner}/{repo}/contents` with a `files` array (`operation` `create`, `update` or `delete`; `path`; base64 `content`; `sha`). The library reads each file's current blob SHA first to choose `create` or `update`. If the spike CTL-050 shows that this call is not all-or-nothing, the library uses the Git data sequence of `commitOnceGitData` in `core/services/provisioning/github/client.go` behind the same interface.
2. **No-op.** If every upsert equals the current content byte for byte and every delete targets an absent file, no commit is made and `Committed` is false.
3. **Compare-and-swap.** A non-empty `IfMatch` is checked against the blob SHA read in item 1 and is also sent as `sha`. A mismatch at either point returns `*ConflictError`. With no `IfMatch` on any file, a server-side mismatch is retried up to `MaxRetries` times from item 1.
4. **Path policy.** A path outside `Scope.Prefixes`, or with a `..` element, returns `ErrForbiddenPath` before any network call.
5. **No secrets.** Each upsert whose path ends in `.yaml`, `.yml` or `.json` is parsed as a stream of documents. A document with `apiVersion: v1`, `kind: Secret` and a value (a `data` or `stringData` that is present and not an empty map) returns `ErrSecretContent`, whatever else it has. A Secret with neither holds no value and is committed: it is a shell another writer fills, such as the kubeconfig shells of the organization-controller (`vcluster/kubeconfig-mirror.yaml`, CTL-260; the rule is the one of guard G1, no Secret value in Git). A file that does not parse is committed as it is (the caller validated it).
6. **Field checks.** A missing required field, an empty `Files`, more than 200 files, a duplicate path, or a summary outside 1 to 72 characters returns `ErrInvalid`.
7. **Message.** Exactly the lines below; the extra trailers are sorted by key, one per line.
8. **Identity.** `author` is `Change.Author` when set, otherwise the committer. `committer` is `{Name: <robot>, Email: <robot> + "@" + RobotDomain}`, where `<robot>` is `Scope.Robot`, or `SharedRobot` when the token source is `SharedTokenSource`.
9. **No index files.** No caller writes a `kustomization.yaml` into an `intent/` directory. Flux generates one from the directory content.
10. **Errors from Gitea.** HTTP 5xx, a time-out or a connection error returns `ErrUnavailable` (wrapped). HTTP 401 or 403 returns the Gitea error wrapped, not `ErrUnavailable`.
11. **Pull-request mode** (CTL-700). `Mode` is `""`, `ModeDirect`, `ModePullRequest` or `ModeOwnBranch` (item 12); any other value returns `ErrInvalid`. `ModePullRequest` needs the base branch `main` (`Repo.Branch` `""` or `"main"`), or returns `ErrInvalid`. Items 4 to 8 and 10 hold unchanged. The library reads the files on `main`: when every file has the wanted state it returns the head of `main` with `Committed` false and makes no branch and no pull request; an `IfMatch` mismatch returns `*ConflictError` and creates nothing. Otherwise it creates the branch `ChangeBranch(ChangeID)`, that is `change/<ChangeID>`, from `main` (`POST /api/v1/repos/{owner}/{repo}/branches`; an existing branch is kept), commits the files there in one call as in item 1, and opens a pull request from that branch into `main` (`POST /api/v1/repos/{owner}/{repo}/pulls`) whose title is `Summary` and whose body is the commit message of item 7. `Result.Commit` is the commit on the branch and `Result.PullRequestURL` the pull request's address. `main` is never written, and the library does not wait for the merge or read the pull request's state again. A person merges the pull request in Gitea, and the merge reaches the cluster like any commit to `main`. The same `Change` again makes no second commit and returns the open pull request, so a call that failed after its commit can be repeated. In package `intent` of catalyst-api, `Submit` takes the mode as an optional last argument; in this mode it does not wait for the cache and returns `State` `awaiting-approval`, `PullRequestURL`, and `Status` 202.
12. **Own-branch mode.** `ModeOwnBranch` needs a `Repo.Branch` other than `""` and `"main"`, or returns `ErrInvalid`. Before the read of item 1 the library creates that branch from `main` when it does not exist; a branch another writer creates at the same time is kept. Everything else is as in `ModeDirect`. It is for state that is not intent and that no Flux source follows: the leases of the topology transitions.

```
<Summary>

Change-Id: <ChangeID>
Requested-By: <Author.Email, or the robot name if Author is zero>
Requested-Via: <Via>
<extra trailers>
```

Writers that move onto `gitwrite`: `commitApplicationCRToGit` in `application_iac_git.go` (CTL-162); the `git` command-line writer in `marketplace_settings.go` (CTL-220); `internal/giteapr` (CTL-250); the legacy overlay writer in `organization_gitops.go` and `core/services/provisioning/github/client.go` (CTL-207); direct `PutFile` and `DeleteFile` calls in the API's catalogue handlers (CTL-240) and in the controllers (CTL-260).

## 2. Repository layout

The layout of ADR-0015 is unchanged. Paths marked "new" are added. Nothing is moved or renamed.

### 2.1 Fleet repository `openova/sovereign-regions`, branch `main`

```
clusters/<sovereign-fqdn>/
├── intent/                               new. Authored. Only writer: catalyst-api, scope fleet-intent.
│   │                                     Applied in the writer region only. Writer-only intent.
│   │                                     One exception: firewalls/ (section 2.2, ADR-0050).
│   ├── intent-root.yaml                  placeholder ConfigMap, never deleted (CTL-120)
│   ├── organizations/<slug>.yaml         one Organization (orgs.openova.io/v1, cluster-scoped)   (CTL-180)
│   ├── access/<name>.yaml                one UserAccess (access.openova.io/v1alpha1)              (CTL-210)
│   ├── access/<plural>/<namespace>/<name>.yaml  one AccessTarget or AccessGrant (accesstargets, accessgrants)  (ACC-121)
│   ├── environments/<name>.yaml          one Environment (catalyst.openova.io/v1, cluster-scoped)    (CTL-182)
│   ├── settings/platform-values.yaml     ConfigMap catalyst-platform-settings, namespace flux-system  (CTL-220)
│   ├── settings/console-sidebar.yaml     the ConfigMap the sidebar route writes today                  (CTL-222)
│   ├── platform/placement.yaml           ConfigMap platform-placement, namespace flux-system           (CTL-174)
│   ├── platform/applications/<name>.yaml one spine Application (apps.openova.io/v1), namespace catalyst (CTL-650)
│   ├── schedules/<namespace>/<name>.yaml one CronJob per ad-hoc schedule                               (CTL-224)
│   ├── catalog/                          reserved: catalogue choices (spec.catalog of the Sovereign)
│   ├── commerce/                         reserved: the billing module
│   └── migration/                        reserved: the migration module
├── sovereign/                            reserved for the Sovereign-lifecycle area; empty
├── evidence/                             record folder of the compliance area; no Kustomization applies it.
│                                         Only writer: catalyst-api, scope fleet-evidence (CMP-071)
├── continuum/transitions/<group>.yaml    on the branch continuum-leases: the lease of a topology transition (ADR-0015).
│                                         No Flux source follows that branch, so a renewal is no revision to apply.
│                                         On main: the mark that handed the lease over, one commit per group.
└── regions/<region-id>/                  exists today. Applied by that region's sovereign-region Kustomization.
    ├── orgs/<slug>.yaml                  per-Organization Flux objects, rendered by controllers
    ├── platform/<app>.yaml               platform delivery, rendered by controllers
    ├── platform/<module>/**              every-region intent (section 2.2); modules root, policy, machine-ops
    ├── platform/root/sovereign-wiring.yaml  ConfigMap sovereign-wiring, namespace flux-system: the values between two regions (SOV-650).
    │                                     Before the seed the parent writes the ConfigMap; seed-repo commits it once; after the seed the
    │                                     only writer is the Sovereign's own catalyst-api, by commit. Absent where a region has no wiring.
    ├── platform/policy/policy-values.yaml   ConfigMap compliance-policy-values, namespace flux-system (CMP-071)
    └── platform/infrastructure/<plural>/<name>.yaml   this region's infrastructure intent (section 2.2)
```

Rules: one object per file, except the two settings files and the placement file. File name equals `metadata.name`. Every object carries the label `app.kubernetes.io/managed-by: flux` and the annotation `catalyst.openova.io/change-id`. A delete is a file delete; the Kustomization prunes. A directory is created by the package named beside it, with its first file; no package creates an empty directory. A module writes `intent/<module>/<plural>/<name>.yaml` through `gitwrite` with scope fleet-intent. The folders `intent/policy/` and `intent/infra/` are released: nothing is written there.

### 2.2 The three places of intent

| Place | Path | Scope | Applied by |
|---|---|---|---|
| Writer-only intent (Organization, Application, catalogue choices) | `clusters/<fqdn>/intent/**` in the fleet repository; `intent/**` in an Organization repository | `FleetIntent(fqdn)`; `OrgIntent(slug)` | `sovereign-intent` in the writer region; `catalyst-tenant-<slug>-intent` in the Organization's home region |
| Every-region intent (policy mode, the compliance model, machine policies) | the same file in every region folder: `clusters/<fqdn>/regions/<region-id>/platform/<module>/**`, modules `root`, `policy`, `machine-ops` | `RegionPlatform(fqdn, modules, every region)` and `WriteAllRegions` | each region's `sovereign-region` Kustomization |
| One region's infrastructure (node pool, virtual machine, network extension) | `clusters/<fqdn>/regions/<region-id>/platform/infrastructure/<plural>/<name>.yaml`; the file carries no region field | `RegionPlatform(fqdn, ["infrastructure"], [region-id])` | that region's `sovereign-region` Kustomization |

Other names map onto the one function: `sovereign-root` is modules `root` and `infrastructure`; `FleetPolicy` is module `policy`; `FleetMachineOps` is module `machine-ops`. The variables document of a Sovereign lives in each region folder under `platform/root/`. The record folder `evidence/` has the scope `FleetEvidence(fqdn)`.

Policy files (CMP-071). Package `compliance` of catalyst-api is the one writer of `platform/policy/**` in every region folder, through `RegionPlatform(fqdn, ["policy"], every region)`. `Regions` lists the region folders and refuses a Sovereign with none. `WriteAll` writes one relative path below `platform/policy/` into every region in one commit through `WriteAllRegions` (a nil content deletes it in every region), and refuses a `kustomization.yaml`. `Serialize` adds the label `app.kubernetes.io/managed-by: flux` and the annotations `catalyst.openova.io/change-id` and `kustomize.toolkit.fluxcd.io/substitute: disabled`: the region Kustomization substitutes variables, and no text of a policy file is read as one. It removes `kustomize.toolkit.fluxcd.io/ssa`, so a file it gives replaces the object in the cluster. `EnsurePolicyFiles` aligns the regions in one commit, `Via: controller`, summary `Align policy files across regions`: the reference region is the first region by name whose folder holds `policy-values.yaml` (the first region when none does, and then the empty document, `values.yaml: "{}\n"`, is written to every region with `kustomize.toolkit.fluxcd.io/ssa: IfNotPresent`: Flux creates it where the cluster has no `compliance-policy-values` and never replaces one, such as the local provider pack's document `clusters/_template/providers/local/kit/policy-values.yaml`, which the kit applies at boot and renders once the same way); each file of the reference that another region lacks or holds with other content is written there from the reference, with compare-and-swap on that region's copy. It deletes nothing, and no difference makes no commit. catalyst-api runs it once at start-up; a failure is logged and never stops the API.

Platform placement (CTL-174). The placement of every Application a platform chart seeds (label `apps.openova.io/bootstrap-owned: "true"`) lives in one file of the writer-only intent, `clusters/<fqdn>/intent/platform/placement.yaml`, written by package `intent` of catalyst-api with `FleetIntent(fqdn)`: ConfigMap `platform-placement` in `flux-system`, labelled `reconcile.fluxcd.io/watch: Enabled`, with one key per bootstrap-kit slot whose chart seeds an Application, `<HelmRelease name>.yaml`, holding `bootstrapOwned: {intent: {placement, regions}}`. Each of those slots reads its key through `valuesFrom` with `optional: true` (a follower region has no such ConfigMap: spike CTL-170 found no reader of a follower's chart-seeded Application, so one file in the writer region is enough and no per-region scope exists), and helm-controller re-renders a slot when the ConfigMap changes. Flux fails a release whose `valuesKey` is missing from an existing ConfigMap, so every key is always present and none is ever deleted: `ExportPlacement` runs at start-up, after the adoption of the Organizations, `Via: controller`, summary `Export platform placement`. It takes the slots and their keys from the HelmReleases of the cache whose `valuesFrom` names the ConfigMap (no list of slots is kept in code), and adds each missing key from the live Application that HelmRelease renders (`spec.helmRelease`; the empty intent when none runs); it never changes a present key. The update route commits a new placement to the key that the Application's HelmRelease reads, alone (`UpdatePlacement`, summary `Place <HelmRelease name>`), and never writes the Application in the cluster; a field the chart renders, or a placement of an Application whose HelmRelease reads no key, is refused with `409 managed-by-git`.

Platform Applications (CTL-650). The disaster-recovery-capable spine of a Sovereign (OpenBao, Keycloak, Harbor and Gitea; label `catalyst.openova.io/spine: "true"`, `spec.bootstrap: true`, no `apps.openova.io/bootstrap-owned` label) has one file per Application, `clusters/<fqdn>/intent/platform/applications/<name>.yaml`, written by package `intent` of catalyst-api with `FleetIntent(fqdn)` and applied by the Kustomization `sovereign-intent` of the writer region; the directory has no `kustomization.yaml` (rule 9). A file holds apiVersion, kind, name, namespace, labels, annotations and spec, and never an owner reference: Git does not know the UID of the Environment, the labels tie the entry to it, and Flux's prune removes the object with its file. The Sovereign's own API registers the entries (`CommitPlatformApplications`) once its informer caches are synced and its control plane is committed, and again on each event of a HelmRelease: for each member whose HelmRelease is in the cache it records the live Application as it runs, or the rendered entry when none runs. The registration is create-if-absent (`Via: controller`, `IfMatch: absent`): it never overwrites a file, and a conflict commits nothing and is no error. Each name is registered once per process, so an entry the DELETE route removed stays removed until the API restarts; then it is registered again when its HelmRelease still runs. The Application routes commit the same file; an entry without a file is adopted first, and a chart-seeded Application never is. Values that an older version of the API wrote straight into the live entry belong to the field manager `catalyst-api` and would stay when they leave the file: once Flux has applied the file, the registration, and an update before its commit, move the ownership of these fields of `spec` to `kustomize-controller` (`takeOverOldValues`, a patch of `metadata.managedFields` alone, bound to the `resourceVersion` it read). It changes no value and, done once, finds nothing more to do (CTL-845).

Environment files (CTL-182, ADR-0039). Environment objects have one writer: Flux applies them from `clusters/<fqdn>/intent/environments/<name>.yaml`, and only package `intent` of catalyst-api writes those files, with `FleetIntent(fqdn)`; no controller, no other API and no parent Sovereign writes an Environment object. A file carries no owner reference. catalyst-api commits the Environment `<slug>-<envType>` of an Organization (`CommitOrganizationEnvironment`, summary `Create Environment <name>`) when its informer shows the Organization's vCluster ready (condition `Ready` `True`, or `False` with reason `ProvisioningIncomplete`), only when neither the file nor the object exists, and never rewrites it. These commits are `Via: controller` with `IfMatch: absent`. At start-up it commits the Sovereign's own control-plane Organization and Environment (`CommitControlPlane`, summary `Commit the control-plane Organization and Environment`), each only when its file is absent, and then adopts every live Environment without a file (`AdoptEnvironments`, summary `Adopt existing Environments`), the file holding the live spec. The commit that deletes the file of an Organization deletes the files of its Environments (named `<slug>-…`, with `spec.organizationRef` the Organization) in the same commit.

Firewall files (NET-626, ADR-0050). Every region has its own firewall in front of its shared Gateway, and one file of the writer-only intent, `clusters/<fqdn>/intent/firewalls/kube-system/cilium-gateway.yaml`, sets them all. The Kustomization `sovereign-firewall-intent` applies it, the same one in the writer region and in every other region: it reads the intent folder and drops every object without the label `catalyst.openova.io/gateway-front: "true"`. `sovereign-intent` drops the objects with that label, so the object has one owner in every region. `sovereign-firewall-intent` exists while the shared Gateway is not on port 443. When the Gateway's ports go back to 443 and 80, the Kustomization `sovereign-firewall-off` waits until every shared Gateway has both ports again, and the empty forms that follow it remove the firewall object in that region. The file may stay in Git: nothing applies it then, and the console may delete it. The shared Gateway gives up its ports only by the port values; no installation does so by default. The console Gateway has the same set of its own (NET-634): the file `clusters/<fqdn>/intent/firewalls/kube-system/cilium-gateway-console.yaml` with the object `cilium-gate-bee0b646` and the label value `cilium-gateway-console`, applied by `sovereign-console-firewall-intent` while that Gateway is on neither 443 nor 8443, and removed after `sovereign-console-firewall-off`. Each `-intent` Kustomization drops every object whose label does not name its own Gateway. The file never holds `spec.organizationHosts`: the organization controller of each region writes that field on the object.

### 2.3 Organization repository `<slug>/catalyst-tenant`, branch `main`

```
intent/                                   new. Authored. Only writer: catalyst-api, scope org-intent.
└── applications/<name>.yaml              one Application (apps.openova.io/v1), namespace <slug>   (CTL-160)
regions/<region-id>/apps/<app>.yaml       exists today; rendered by the application-controller
vcluster/                                 exists today; rendered by the organization-controller
continuum/transitions/<group>.yaml        on the branch continuum-leases, its hand-over mark on main (as in 2.1); written by the Continuum controller
```

`vcluster/apps/` and `vcluster/host-apps/` are written today by the legacy pipelines. They stay until CTL-207 and are then empty.

Serialisation of every intent file: the object without `status`, `metadata.managedFields`, `metadata.resourceVersion`, `metadata.uid`, `metadata.creationTimestamp`, `metadata.generation` and `metadata.selfLink`; keys sorted; two-space YAML; one trailing newline. Two calls with the same object give the same bytes.

### 2.4 Flux objects that read intent

Fleet intent (CTL-120), writer region only, file `clusters/_template/sovereign-region/base/intent-kustomization.yaml`: a Kustomization `sovereign-intent` in `flux-system` with `interval: 10m`, `retryInterval: 1m`, `timeout: 3m`, `path: ./clusters/${SOVEREIGN_FQDN}/intent`, `prune: true`, `wait: false` and source `GitRepository/sovereign-region`. That source gains the ignore line `!/clusters/${SOVEREIGN_FQDN}/intent`. The follower overlay removes the Kustomization with a delete patch. One patch of its own drops the objects that have the label `catalyst.openova.io/gateway-front`, whatever its value: the firewalls of the shared Gateway and of the console Gateway belong to `sovereign-firewall-intent` and `sovereign-console-firewall-intent` (section 2.2). Flux fails on a missing path, so `intent-root.yaml` (a ConfigMap `intent-root` in `flux-system`, no data) is committed with it.

Organization intent (CTL-122), appended by the organization-controller to the file it renders for the Organization's home region, `regions/<home-region-id>/orgs/<slug>.yaml`: a ServiceAccount `org-intent-<slug>` in `flux-system`, and a Kustomization `catalyst-tenant-<slug>-intent` in `flux-system` with `interval: 10m`, `retryInterval: 1m`, `path: ./intent`, `prune: true`, `serviceAccountName: org-intent-<slug>`, `targetNamespace: <slug>`, `dependsOn: catalyst-tenant-<slug>-vcluster` and source `GitRepository/catalyst-tenant-<slug>` (the names `perOrgFluxNames` in `core/controllers/organization/internal/controller/per_org_flux.go` returns). A suspended Organization gets `suspend: true` through `parkIfSuspended`. The controller commits `intent/.keep.yaml` (a ConfigMap `org-intent-root` in `<slug>`, no data) when it first renders the Kustomization. In the `vcluster/` tree a Role and RoleBinding `org-intent` in `<slug>` give the account every verb on `applications.apps.openova.io`, `create` on `configmaps`, and the other verbs on the ConfigMap `org-intent-root` only. A file of any other kind in an Organization's `intent/` fails to apply.

### 2.5 Retired

| Retired | Removed by |
|---|---|
| Repository `<org>/iac`, its bootstrap tree, branch protection and workflow | CTL-162 (writes stop), CTL-250 (creation stops) |
| Repository `sovereign/cluster-config` and the invented pull-request URL | CTL-230 |
| Branch `org-tenants` of `openova/openova` and its Flux source | CTL-208 |
| Endpoint pull-request pipeline | CTL-030 |
| ADR-0009 (pull request per change into `iac`) | CTL-060 |

Catalogue repositories (`catalog-sovereign/<blueprint>`, `<org>/shared-blueprints`, branch `catalog-sovereign`) are owned by the service-model area. Their writers in the API move onto `gitwrite` (CTL-240).
