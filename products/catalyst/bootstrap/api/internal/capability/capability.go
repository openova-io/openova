// Package capability is the capability model of the install API (docs/adr/0020, S4, S6 and S7).
//
// A capability is a named contract (platform/_capabilities/<name>.yaml, schema
// platform/_schemas/capability.schema.json). A Blueprint offers it with spec.provides and needs it with
// spec.requires. The index is the static part: every contract file and, per capability, the Blueprints of
// the tree that provide it, written by write.sh beside this file into
// internal/catalog/capabilities.json. The registry is the live part: the Blueprint objects of the cluster
// grouped by the capabilities they provide, with the Sovereign's catalogue choices applied. The package
// binding beside it is the install route's use of both.
package capability

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/orgruntime"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/instances"
)

// Contract is one version of one capability.
type Contract struct {
	Capability    string         `json:"-"`
	Version       string         `json:"version"`
	Status        string         `json:"status"` // "current" | "deprecated"
	Keys          []Key          `json:"keys"`
	ContextFields []ContextField `json:"contextFields"`
	Probe         string         `json:"probe"`
}

// Key is one key of the binding: one file in the consumer pod.
type Key struct {
	Name        string `json:"name"`
	Required    bool   `json:"required"`
	Secret      bool   `json:"secret"`
	Description string `json:"description"`
}

// ContextField is one field of a Context entry beyond the canonical ones.
type ContextField struct {
	Name        string        `json:"name"`
	Type        string        `json:"type"` // "string" | "integer" | "boolean" | "array"
	Required    bool          `json:"required"`
	Default     interface{}   `json:"default,omitempty"`
	Enum        []interface{} `json:"enum,omitempty"`
	Description string        `json:"description"`
}

// Provider is one Blueprint of the tree that provides a capability, as the index records it.
type Provider struct {
	Blueprint      string `json:"blueprint"`
	Contract       string `json:"contract"`
	Implementation string `json:"implementation"`
}

// Requirement is one entry of a consumer Blueprint's spec.requires.
type Requirement struct {
	Capability string `json:"capability" yaml:"capability"`
	Contract   string `json:"contract" yaml:"contract"`
	Alias      string `json:"alias" yaml:"alias"`
	Optional   bool   `json:"optional,omitempty" yaml:"optional,omitempty"`
	// ServiceAccount is the one service account of the consumer that reads the binding; empty: every service
	// account of the consumer's namespace reads it. CheckServiceAccount says which kinds offer it.
	ServiceAccount string `json:"serviceAccount,omitempty" yaml:"serviceAccount,omitempty"`
	// BackupOf is the name of the database (the CNPG Cluster the consumer's chart brings) whose backup the bucket
	// of this entry holds; empty: the bucket is the Application's own. The binding of a backup lies in the backup
	// tier of the store, which no Pod's role reads (docs/adr/0053). CheckBackupOf says which kinds offer it.
	BackupOf string `json:"backupOf,omitempty" yaml:"backupOf,omitempty"`
	// Replicated asks for the Application's own part, <namespace>/<Application>/, of the bucket the store copies
	// between the regions, instead of a bucket of its own (docs/adr/0083). CheckReplicated says what offers it.
	Replicated bool `json:"replicated,omitempty" yaml:"replicated,omitempty"`
}

// accountCapability is the one kind whose binding can belong to one service account, and bp-postgres
// (instances.IsPostgres), PostgreSQL in the cluster, the one implementation of it that keeps such a binding.
const accountCapability = "postgres"

// lastWithoutAccounts is the last released chart of bp-postgres that refuses a binding for one service
// account: every release after it keeps one. An installed Application stays on its version until its own update.
var lastWithoutAccounts = []int{0, 2, 55}

// lastWithoutBackups is the last released chart of bp-object-bucket-managed that refuses the binding of a
// database's backup. Its shared instance is written once and stays on its version until somebody updates it.
var lastWithoutBackups = []int{0, 1, 1}

// lastWithoutParts is the last released chart of bp-object-bucket that does not know replicated: it reads such an
// entry as a bucket of the consumer's own.
var lastWithoutParts = []int{0, 1, 4}

// KeepsAccountBindings reports whether bp-postgres at this version keeps a binding for one service
// account. A version it cannot read does not.
func KeepsAccountBindings(version string) bool { return releasedAfter(version, lastWithoutAccounts) }

// KeepsBackupBindings reports whether bp-object-bucket-managed at this version writes the binding of a
// database's backup. A version it cannot read does not.
func KeepsBackupBindings(version string) bool { return releasedAfter(version, lastWithoutBackups) }

// KeepsReplicatedParts reports whether bp-object-bucket at this version gives a consumer the key of its own part of
// the replicated bucket. A version it cannot read does not.
func KeepsReplicatedParts(version string) bool { return releasedAfter(version, lastWithoutParts) }

// releasedAfter reports whether version, a chart's x.y.z, is later than last; one it cannot read is not.
func releasedAfter(version string, last []int) bool {
	core, _, _ := strings.Cut(version, "-")
	parts := strings.Split(core, ".")
	if len(parts) != len(last) {
		return false
	}
	numbers := make([]int, len(parts))
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return false
		}
		numbers[i] = n
	}
	return slices.Compare(numbers, last) > 0
}

var serviceAccountName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// CheckServiceAccount refuses a serviceAccount of a requires entry whose kind cannot keep a binding for one
// service account, and one that is not a service account's name. implementation is the Blueprint that serves
// the entry, or empty where it is not chosen yet (the check of the tree). An entry without a serviceAccount
// always passes.
func (r Requirement) CheckServiceAccount(implementation string) error {
	switch {
	case r.ServiceAccount == "":
		return nil
	case !serviceAccountName.MatchString(r.ServiceAccount):
		return fmt.Errorf("serviceAccount %q of %q is not the name of a service account (lower-case letters, digits and '-', at most 63)", r.ServiceAccount, r.Alias)
	case r.Capability != accountCapability:
		return fmt.Errorf("%q names the service account %s, and a binding of the capability %s cannot belong to one service account; only %s in the cluster (bp-postgres) offers it",
			r.Alias, r.ServiceAccount, r.Capability, accountCapability)
	case implementation != "" && !instances.IsPostgres(implementation):
		return fmt.Errorf("%q names the service account %s, and %s cannot keep a binding for one service account; choose bp-postgres",
			r.Alias, r.ServiceAccount, implementation)
	}
	return nil
}

// backupCapability is the one kind that holds the backup of a database: a bucket.
const backupCapability = "object-storage"

// databaseName is the name of a CNPG Cluster: a DNS label of at most 50 characters, the most CNPG admits.
var databaseName = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,48}[a-z0-9])?$`)

// CheckBackupOf refuses a backupOf of a requires entry whose kind holds no backup, and one that is not the name
// of a database. An entry without a backupOf always passes.
func (r Requirement) CheckBackupOf() error {
	switch {
	case r.BackupOf == "":
		return nil
	case !databaseName.MatchString(r.BackupOf):
		return fmt.Errorf("backupOf %q of %q is not the name of a database (a lower-case letter, then lower-case letters, digits and '-', at most 50)", r.BackupOf, r.Alias)
	case r.Capability != backupCapability:
		return fmt.Errorf("%q holds the backup of the database %s, and the capability %s holds no backup; only %s does", r.Alias, r.BackupOf, r.Capability, backupCapability)
	}
	return nil
}

// ReplicatedImplementation is the one implementation that gives a part of the replicated bucket: the store in the
// cluster is what copies it between the regions.
const ReplicatedImplementation = orgruntime.ObjectStore

// CheckReplicated refuses a requires entry for a part of the replicated bucket whose kind is no bucket, or that
// also orders the backup of a database. implementation is the one resolved ("" before it is).
func (r Requirement) CheckReplicated(implementation string) error {
	switch {
	case !r.Replicated:
		return nil
	case r.Capability != backupCapability:
		return fmt.Errorf("%q asks for a part of the replicated bucket, and the capability %s has none; only %s does", r.Alias, r.Capability, backupCapability)
	case r.BackupOf != "":
		return fmt.Errorf("%q asks for a part of the replicated bucket, and the backup of the database %s has a bucket of its own", r.Alias, r.BackupOf)
	case implementation != "" && implementation != ReplicatedImplementation:
		return fmt.Errorf("%q asks for a part of the replicated bucket, and %s has none; choose %s", r.Alias, implementation, ReplicatedImplementation)
	}
	return nil
}

// ConsumerNamespace is the Placement namespace of an implementation whose instance lives in the consumer's
// own namespace (bp-postgres).
const ConsumerNamespace = "consumer"

// Placement is where the instance of one implementation lives (spec.implementations of the contract file).
// A fixed Namespace is the namespace the chart requires of a release with Contexts: the implementation has ONE
// shared instance per region, the flux-system HelmRelease SharedInstance, and the Organizations' Contexts reach
// it through the region-platform module Module. ConsumerNamespace: one instance per consumer namespace.
// InstanceInModule: no bootstrap-kit slot installs the shared instance; the install route writes its HelmRelease
// once into Module, installing the chart from the flux-system HelmRepository ChartRepository. Contexts: the
// rules the chart applies to every Context of the shared section; nil when the chart has none.
type Placement struct {
	Blueprint        string       `json:"blueprint"`
	Namespace        string       `json:"namespace"`
	SharedInstance   string       `json:"sharedInstance,omitempty"`
	Module           string       `json:"module,omitempty"`
	InstanceInModule bool         `json:"instanceInModule,omitempty"`
	ChartRepository  string       `json:"chartRepository,omitempty"`
	Contexts         *ContextRule `json:"contexts,omitempty"`
}

// ContextRule is one chart's rules for a Context: the pattern of the epoch its binding path rule accepts, the
// end of its message for a retention above 255 days (empty: the chart reads no versioning and no retention)
// and whether versioning excludes a retention; and its rules over the whole document: the values key of its own
// list of Contexts and of its namespace, the most Contexts one release holds (0: no maximum) with the end of
// its message, whether two Contexts of one consumer namespace and alias (one binding path) are refused, and
// whether a Context can be a second key of the bucket of another one (bucketOf, writePrefix) or the key of the
// consumer's own part of the bucket that is copied between the regions (replicated).
type ContextRule struct {
	Epoch             string `json:"epoch"`
	RetentionLimit    string `json:"retentionLimit,omitempty"`
	Exclusive         bool   `json:"exclusive,omitempty"`
	List              string `json:"list"`
	NamespaceValue    string `json:"namespaceValue"`
	MaxContexts       int    `json:"maxContexts,omitempty"`
	MaxReason         string `json:"maxReason,omitempty"`
	OneBindingPerStem bool   `json:"oneBindingPerStem,omitempty"`
	SecondKey         bool   `json:"secondKey,omitempty"`
	ReplicatedPart    bool   `json:"replicatedPart,omitempty"`
}

// Shared reports whether the implementation has one shared instance in a fixed namespace.
func (p Placement) Shared() bool { return p.Namespace != "" && p.Namespace != ConsumerNamespace }

// entry is one capability of capabilities.json.
type entry struct {
	Name                  string      `json:"name"`
	Title                 string      `json:"title"`
	DefaultImplementation string      `json:"defaultImplementation"`
	CompositeKind         string      `json:"compositeKind,omitempty"`
	Contracts             []Contract  `json:"contracts"`
	Providers             []Provider  `json:"providers"`
	Implementations       []Placement `json:"implementations"`
}

// file is the whole of capabilities.json.
type file struct {
	Comment      string  `json:"comment"`
	Capabilities []entry `json:"capabilities"`
}

// Index is the static capability index loaded from capabilities.json.
type Index interface {
	// Contract returns one version of a capability.
	Contract(capability, version string) (Contract, bool)
	// Current returns the newest version whose status is current.
	Current(capability string) (Contract, bool)
	// Capabilities returns every capability name, sorted.
	Capabilities() []string
	// DefaultImplementation returns the contract file's defaultImplementation; empty for an unknown capability.
	DefaultImplementation(capability string) string
	// Title returns the screen label of a capability; empty for an unknown capability.
	Title(capability string) string
	// CompositeKind returns the kind of the capability's composite resource (ObjectBucket); empty for an
	// unknown capability or one without a composite.
	CompositeKind(capability string) string
	// Placement returns where the instance of one implementation of a capability lives; false when the
	// contract file declares none for that Blueprint.
	Placement(capability, blueprint string) (Placement, bool)
	// Placements returns the placement of every implementation of a capability, in the contract file's order.
	Placements(capability string) []Placement
}

type index struct {
	byName map[string]entry
}

// LoadIndex parses the generated capabilities.json. A file without the capabilities list is an error: an
// empty index is written as an empty list, never as a missing one.
func LoadIndex(raw []byte) (Index, error) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, fmt.Errorf("capability index: %w", err)
	}
	if _, ok := probe["capabilities"]; !ok {
		return nil, errors.New("capability index: no capabilities list")
	}
	var f file
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("capability index: %w", err)
	}
	idx := &index{byName: map[string]entry{}}
	for _, e := range f.Capabilities {
		if e.Name == "" {
			return nil, errors.New("capability index: a capability has no name")
		}
		if _, dup := idx.byName[e.Name]; dup {
			return nil, fmt.Errorf("capability index: capability %s is listed twice", e.Name)
		}
		for i := range e.Contracts {
			e.Contracts[i].Capability = e.Name
		}
		idx.byName[e.Name] = e
	}
	return idx, nil
}

func (x *index) Contract(capability, version string) (Contract, bool) {
	for _, c := range x.byName[capability].Contracts {
		if c.Version == version {
			return c, true
		}
	}
	return Contract{}, false
}

func (x *index) Current(capability string) (Contract, bool) {
	var best Contract
	found := false
	for _, c := range x.byName[capability].Contracts {
		if c.Status == "current" && (!found || versionNumber(c.Version) > versionNumber(best.Version)) {
			best, found = c, true
		}
	}
	return best, found
}

func (x *index) Capabilities() []string {
	out := make([]string, 0, len(x.byName))
	for n := range x.byName {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (x *index) DefaultImplementation(capability string) string {
	return x.byName[capability].DefaultImplementation
}

func (x *index) Title(capability string) string { return x.byName[capability].Title }

func (x *index) CompositeKind(capability string) string { return x.byName[capability].CompositeKind }

func (x *index) Placement(capability, blueprint string) (Placement, bool) {
	for _, p := range x.byName[capability].Implementations {
		if p.Blueprint == blueprint {
			return p, true
		}
	}
	return Placement{}, false
}

func (x *index) Placements(capability string) []Placement {
	return append([]Placement(nil), x.byName[capability].Implementations...)
}

// versionNumber is N of a contract version vN; 0 when it is not of that form.
func versionNumber(v string) int {
	n := 0
	if len(v) < 2 || v[0] != 'v' {
		return 0
	}
	for _, r := range v[1:] {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}
