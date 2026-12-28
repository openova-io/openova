package productdoor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sync"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/catalog"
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

type backup struct {
	Schedule        string       `json:"schedule,omitempty"`
	RetentionPolicy string       `json:"retentionPolicy,omitempty"`
	ObjectStore     *objectStore `json:"objectStore,omitempty"`
}

type objectStore struct {
	Bucket     string `json:"bucket"`
	Endpoint   string `json:"endpoint"`
	SecretName string `json:"secretName"`
}

var (
	// plainRE is a name without a separator of a path, a list or a template:
	// a role, a database, a Kubernetes name.
	plainRE   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_-]{0,61}[A-Za-z0-9])?$`)
	versionRE = regexp.MustCompile(`^[0-9]{1,2}(\.[0-9]{1,2})?$`)
	pathRE    = regexp.MustCompile(`^mounted/data/([^/]+)/(?:shared/binding-)?([^/]+)((?:/[A-Za-z0-9_-]+)*)$`)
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
	if b := v.Backup; b != nil && b.ObjectStore != nil && !p.owns(b.ObjectStore.SecretName) {
		return fmt.Errorf("backup.objectStore.secretName %q is not a name of %s", b.ObjectStore.SecretName, p.Name)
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
