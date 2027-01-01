package productdoor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/catalog"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/instances"
)

// itemCapability is what an item is: a database of the product's own.
const itemCapability = "postgres"

// itemBlueprint is the one Blueprint an item may be made of: the one the
// catalog of this build names as the default of itemCapability.
var itemBlueprint = sync.OnceValues(func() (string, error) {
	idx, err := capability.LoadIndex(catalog.CapabilitiesJSON())
	if err != nil {
		return "", err
	}
	name := idx.DefaultImplementation(itemCapability)
	if name == "" {
		return "", fmt.Errorf("the catalog names no default for %s", itemCapability)
	}
	return name, nil
})

// itemRequest is the body of an order. The Organization and the Environment
// are the rights file's, so the body cannot name them.
type itemRequest struct {
	Blueprint string `json:"blueprint"`
	Name      string `json:"name"`
	Values    values `json:"values"`
}

// values is every value of the item's Blueprint that an order may set. A value that is
// not here (an image, a placement, a second namespace, the superuser, a gate of
// the platform's own instances) is unknown, and an unknown value is refused.
// The order that goes on is written from this type, never from the caller's
// bytes: what was checked is what is ordered.
type values struct {
	Global              *globalValues  `json:"global,omitempty"`
	Instance            instanceValues `json:"instance"`
	Databases           []database     `json:"databases,omitempty"`
	RolePasswords       *rolePasswords `json:"rolePasswords,omitempty"`
	DatabaseCredentials *dbCredentials `json:"databaseCredentials,omitempty"`
	Backup              *backup        `json:"backup,omitempty"`
}

type globalValues struct {
	OpenBaoListenerStage string `json:"openbaoListenerStage,omitempty"`
}

type instanceValues struct {
	Name         string            `json:"name"`
	Namespace    string            `json:"namespace"`
	PGVersion    string            `json:"pgVersion,omitempty"`
	StorageSize  string            `json:"storageSize,omitempty"`
	StorageClass string            `json:"storageClass,omitempty"`
	Resources    *resources        `json:"resources,omitempty"`
	Parameters   map[string]string `json:"parameters,omitempty"`
}

type resources struct {
	Requests map[string]string `json:"requests,omitempty"`
	Limits   map[string]string `json:"limits,omitempty"`
}

type database struct {
	Name           string    `json:"name"`
	Owner          string    `json:"owner,omitempty"`
	PasswordSecret string    `json:"passwordSecret,omitempty"`
	Capability     string    `json:"capability,omitempty"`
	Contract       string    `json:"contract,omitempty"`
	Alias          string    `json:"alias,omitempty"`
	Consumer       *consumer `json:"consumer,omitempty"`
	Binding        *binding  `json:"binding,omitempty"`
	Reflect        *reflect  `json:"reflect,omitempty"`
}

type consumer struct {
	Blueprint   string `json:"blueprint,omitempty"`
	Application string `json:"application,omitempty"`
	Namespace   string `json:"namespace,omitempty"`
	Mode        string `json:"mode,omitempty"`
}

type binding struct {
	Path string `json:"path"`
}

type reflect struct {
	SecretName      string            `json:"secretName"`
	Namespaces      []string          `json:"namespaces"`
	ExtraData       map[string]string `json:"extraData,omitempty"`
	PasswordAliases []string          `json:"passwordAliases,omitempty"`
}

type rolePasswords struct {
	RegisterID      string `json:"registerId,omitempty"`
	Epoch           int    `json:"epoch,omitempty"`
	NamespaceStores *bool  `json:"namespaceStores,omitempty"`
	Retired         *bool  `json:"retired,omitempty"`
}

type dbCredentials struct {
	Static       []dbLogin `json:"static,omitempty"`
	Dynamic      []dbLogin `json:"dynamic,omitempty"`
	FunctionTest *bool     `json:"functionTest,omitempty"`
}

type dbLogin struct {
	ServiceAccount string `json:"serviceAccount"`
	Namespace      string `json:"namespace,omitempty"`
	Database       string `json:"database"`
	Role           string `json:"role,omitempty"`
	SetRole        string `json:"setRole,omitempty"`
	Mode           string `json:"mode,omitempty"`
	TTL            string `json:"ttl,omitempty"`
}

// backup orders a backup of the item's database. The platform makes the bucket
// and delivers its login to the database operator (Door.order), so an order
// names neither: no login of the backup is taken from a product or given to it.
type backup struct {
	Schedule        string       `json:"schedule,omitempty"`
	RetentionPolicy string       `json:"retentionPolicy,omitempty"`
	ObjectStore     platformsOwn `json:"objectStore,omitzero"`
	Region          platformsOwn `json:"region,omitzero"`
}

// platformsOwn is a value of a backup that the platform sets: an order that
// holds one is refused with what to send instead.
type platformsOwn struct{}

func (*platformsOwn) UnmarshalJSON([]byte) error {
	return errors.New("the platform makes the bucket of a backup and sets its region, so leave out objectStore and region and give schedule and retentionPolicy only")
}

// backupBucket orders the bucket of the item's backup: the entry of its
// Blueprint's requires list that names a backup (platform/postgres/blueprint.yaml).
var backupBucket = instances.BackingSelection{Capability: "object-storage", Alias: "backup"}

var (
	// plainRE is a name without a separator of a path, a list or a template:
	// a role, a database, a Kubernetes name.
	plainRE   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_-]{0,61}[A-Za-z0-9])?$`)
	versionRE = regexp.MustCompile(`^[0-9]{1,2}(\.[0-9]{1,2})?$`)
	aliasRE   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)
	epochRE   = regexp.MustCompile(`^e[1-9][0-9]{0,8}$`)
	// identRE is a database or a role that OpenBao keeps the password of.
	identRE = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
	ttlRE   = regexp.MustCompile(`^[1-9][0-9]{0,5}[smh]$`)
	pathRE  = regexp.MustCompile(`^mounted/data/([^/]+)/(?:shared/binding-)?([^/]+)((?:/[A-Za-z0-9_-]+)*)$`)
)

// parseItem reads an order: one object of known fields and nothing after it.
func parseItem(raw []byte) (itemRequest, error) {
	var out itemRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return itemRequest{}, err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return itemRequest{}, errors.New("data after the object")
	}
	return out, nil
}

// check returns why the order is not one of product p, or nil.
func (it itemRequest) check(p Product) error {
	made, err := itemBlueprint()
	if err != nil {
		return err
	}
	if it.Blueprint != made {
		return fmt.Errorf("blueprint %q: an item is made of %s", it.Blueprint, made)
	}
	if !p.ownsItem(it.Name) {
		return fmt.Errorf("name %q: an item of %s is named %s-<word>", it.Name, p.Name, p.Name)
	}
	v := it.Values
	if v.Instance.Name != it.Name {
		return fmt.Errorf("instance.name %q is not the item %q", v.Instance.Name, it.Name)
	}
	if v.Instance.Namespace != p.Organization {
		return fmt.Errorf("instance.namespace %q is not the namespace of Organization %s", v.Instance.Namespace, p.Organization)
	}
	if v.Instance.PGVersion != "" && !versionRE.MatchString(v.Instance.PGVersion) {
		return fmt.Errorf("instance.pgVersion %q is no version", v.Instance.PGVersion)
	}
	if err := oneLine(v); err != nil {
		return err
	}
	for i, db := range v.Databases {
		if err := db.check(p); err != nil {
			return fmt.Errorf("databases[%d]: %w", i, err)
		}
	}
	if c := v.DatabaseCredentials; c != nil {
		for i, l := range append(append([]dbLogin{}, c.Static...), c.Dynamic...) {
			if err := l.check(p); err != nil {
				return fmt.Errorf("databaseCredentials, entry %d: %w", i, err)
			}
		}
	}
	return v.checkChart()
}

// checkChart refuses what the chart of the item refuses. The product has no
// right to change or remove an item, so an order that is taken and never
// renders would stand for good. render_test.go holds each rule against the
// chart.
func (v values) checkChart() error {
	if g := v.Global; g != nil {
		switch g.OpenBaoListenerStage {
		case "", "tls", "both-clients-plain", "both-clients-tls":
		default:
			return fmt.Errorf("global.openbaoListenerStage %q is no stage", g.OpenBaoListenerStage)
		}
	}
	if r := v.RolePasswords; r != nil && r.Epoch < 0 {
		return fmt.Errorf("rolePasswords.epoch %d is below 1", r.Epoch)
	}
	// Two Contexts of one alias would share a binding path. A login and a copy
	// of it, or two copies, would share a Secret; one login may serve more than
	// one database. A login without a name of its own is <item>-<owner>, which
	// is no name a copy may have.
	aliases, logins, copies := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for i, db := range v.Databases {
		if db.Capability == "" {
			if db.Owner == "" {
				return fmt.Errorf("databases[%d]: owner is missing", i)
			}
			logins[db.PasswordSecret] = true
			continue
		}
		if err := db.checkContext(v.Instance.Namespace); err != nil {
			return fmt.Errorf("databases[%d]: %w", i, err)
		}
		if aliases[db.Alias] {
			return fmt.Errorf("databases[%d]: alias %q is listed twice", i, db.Alias)
		}
		aliases[db.Alias] = true
	}
	for i, db := range v.Databases {
		if db.Capability != "" || db.Reflect == nil {
			continue
		}
		name := db.Reflect.SecretName
		if logins[name] || copies[name] {
			return fmt.Errorf("databases[%d]: reflect.secretName %q is the name of another Secret of the item", i, name)
		}
		copies[name] = true
	}
	return v.checkLogins()
}

// functionTestRole is the role of the function test's own static login.
const functionTestRole = "function_test"

// checkLogins holds databaseCredentials to the rules of the chart's binder
// (openova.dbBinder): the shape of each entry, no login twice, and no role that
// PostgreSQL, the operator, the function test or another entry has.
func (v values) checkLogins() error {
	c := v.DatabaseCredentials
	if c == nil {
		return nil
	}
	seen, roles := map[string]bool{}, map[string]bool{}
	for i, l := range c.Dynamic {
		at := fmt.Sprintf("databaseCredentials.dynamic[%d]", i)
		if !databaseIdent(l.Database) {
			return fmt.Errorf("%s: database %q is no name OpenBao can serve", at, l.Database)
		}
		if l.Mode != "ro" && l.Mode != "rw" {
			return fmt.Errorf("%s: mode %q is neither ro nor rw", at, l.Mode)
		}
		if l.TTL != "" {
			if d, err := time.ParseDuration(l.TTL); err != nil || !ttlRE.MatchString(l.TTL) || d > 24*time.Hour {
				return fmt.Errorf("%s: ttl %q is no time of at most 24h", at, l.TTL)
			}
		}
		key := l.ServiceAccount + "/" + l.Database + "/" + l.Mode
		if seen[key] {
			return fmt.Errorf("%s: %s is listed twice", at, key)
		}
		seen[key] = true
		roles[l.Database+"_ro"], roles[l.Database+"_rw"] = true, true
	}
	if c.FunctionTest != nil && *c.FunctionTest {
		if i := slices.IndexFunc(v.Databases, func(db database) bool { return db.Capability == "" }); i >= 0 {
			if roles[functionTestRole] || !databaseIdent(v.Databases[i].Name) {
				return fmt.Errorf("databaseCredentials.functionTest: no login is possible on database %q", v.Databases[i].Name)
			}
			roles[functionTestRole] = true
		}
	}
	for i, l := range c.Static {
		at := fmt.Sprintf("databaseCredentials.static[%d]", i)
		if !databaseIdent(l.Database) {
			return fmt.Errorf("%s: database %q is no name OpenBao can serve", at, l.Database)
		}
		if !roleIdent(l.Role) || l.SetRole != "" && !roleIdent(l.SetRole) {
			return fmt.Errorf("%s: role %q with setRole %q is no role an entry may name", at, l.Role, l.SetRole)
		}
		key := l.ServiceAccount + "/" + l.Database
		if roles[l.Role] || seen[key] {
			return fmt.Errorf("%s: %s or its role %q is taken by another entry", at, key, l.Role)
		}
		roles[l.Role], seen[key] = true, true
	}
	return nil
}

// databaseIdent leaves room for the ending of a group role in a name.
func databaseIdent(s string) bool { return len(s) <= 50 && identRE.MatchString(s) }

func roleIdent(s string) bool {
	switch s {
	case "postgres", "streaming_replica", "openbao_dbadmin", "cnpg_pooler_pgbouncer":
		return false
	}
	return identRE.MatchString(s) && !strings.HasPrefix(s, "pg_")
}

// checkContext holds an entry with a capability to the rules of a capability
// Context (bp-postgres.capabilityContexts). namespace is the instance's.
func (db database) checkContext(namespace string) error {
	if !labelRE.MatchString(db.Name) {
		return fmt.Errorf("name %q is no name of an Application", db.Name)
	}
	if db.Capability != "postgres" || db.Contract != "v1" {
		return fmt.Errorf("capability %q with contract %q: want postgres with v1", db.Capability, db.Contract)
	}
	if !aliasRE.MatchString(db.Alias) {
		return fmt.Errorf("alias %q is no alias", db.Alias)
	}
	if db.Consumer == nil || db.Consumer.Namespace != namespace {
		return fmt.Errorf("consumer.namespace is not %s, the namespace of the instance", namespace)
	}
	base := "mounted/data/" + namespace + "/shared/binding-" + db.Alias + "/"
	if db.Binding == nil || !strings.HasPrefix(db.Binding.Path, base) || !epochRE.MatchString(db.Binding.Path[len(base):]) {
		return fmt.Errorf("binding.path is not %se<N>", base)
	}
	return nil
}

// oneLine refuses a text that could end the line or the quotes a chart template
// puts it in and so write a field that this type does not have. In the encoded
// values such a text, and only such a text, holds a backslash.
func oneLine(v values) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	if bytes.ContainsRune(buf.Bytes(), '\\') {
		return errors.New("a text of the values holds a line break, a quote, a backslash or another control character")
	}
	return nil
}

func (db database) check(p Product) error {
	if !plainRE.MatchString(db.Name) {
		return fmt.Errorf("name %q is no plain name", db.Name)
	}
	if db.Owner != "" && !plainRE.MatchString(db.Owner) {
		return fmt.Errorf("owner %q is no plain name", db.Owner)
	}
	if db.PasswordSecret != "" && !p.owns(db.PasswordSecret) {
		return fmt.Errorf("passwordSecret %q is not a name of %s", db.PasswordSecret, p.Name)
	}
	// A capability Context is keyed by its alias: without one, or with a word
	// that any product may use, two products would share the binding.
	if (db.Alias != "" || db.Capability != "") && !p.owns(db.Alias) {
		return fmt.Errorf("alias %q is not a name of %s", db.Alias, p.Name)
	}
	if c := db.Consumer; c != nil {
		if c.Application != "" && !p.owns(c.Application) {
			return fmt.Errorf("consumer.application %q is not an Application of %s", c.Application, p.Name)
		}
		if c.Namespace != "" && c.Namespace != p.Organization {
			return fmt.Errorf("consumer.namespace %q is not the namespace of Organization %s", c.Namespace, p.Organization)
		}
	}
	if db.Binding != nil {
		m := pathRE.FindStringSubmatch(db.Binding.Path)
		if m == nil || m[1] != p.Organization || !p.owns(m[2]) {
			return fmt.Errorf("binding.path %q is not a path of %s", db.Binding.Path, p.Name)
		}
	}
	if r := db.Reflect; r != nil {
		if !p.owns(r.SecretName) {
			return fmt.Errorf("reflect.secretName %q is not a name of %s", r.SecretName, p.Name)
		}
		// An empty list would let every namespace take the copy.
		if len(r.Namespaces) == 0 {
			return errors.New("reflect.namespaces is empty")
		}
		for _, ns := range r.Namespaces {
			if ns != p.Organization {
				return fmt.Errorf("reflect.namespaces %q is not the namespace of Organization %s", ns, p.Organization)
			}
		}
	}
	return nil
}

func (l dbLogin) check(p Product) error {
	if !p.owns(l.ServiceAccount) {
		return fmt.Errorf("serviceAccount %q is not a name of %s", l.ServiceAccount, p.Name)
	}
	if l.Namespace != "" && l.Namespace != p.Organization {
		return fmt.Errorf("namespace %q is not the namespace of Organization %s", l.Namespace, p.Organization)
	}
	if !plainRE.MatchString(l.Database) {
		return fmt.Errorf("database %q is no plain name", l.Database)
	}
	return nil
}
