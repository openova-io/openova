// Package migration serves the routes that create every object and every
// action of a virtual-machine migration (bp-vm-migration, API group
// migration.openova.io). A route never writes the cluster: it validates the
// object against the schema of its CustomResourceDefinition and commits it to
// the fleet repository, at clusters/<fqdn>/intent/migration/<plural>/<name>.yaml,
// which Flux applies into the namespace vm-migration-system. The one value
// that never passes through Git is the password of a source: it goes to
// OpenBao.
//
// Every route answers 401 without a session with an e-mail address and 403
// unless the session is a sovereign-admin of tier admin or owner. A route that
// commits answers 404 migration-not-installed when the primary region serves
// no migration.openova.io/v1alpha1 (bp-vm-migration is not installed): a file
// of a kind the cluster does not know would stop Flux from applying any
// change of the fleet repository.
//
//   - PUT /api/v1/migration/{kind}/{name}, where kind is source-providers,
//     network-maps, storage-maps, plans or waves: the body is the object's spec. It
//     answers 422 schema-invalid when the object fails its schema, the
//     x-kubernetes-validations rules or the list types of its CRD, 422
//     flavor-unknown when a machine of a plan names a flavor the cloud profile
//     does not offer, and 422 credentials-name when a source's
//     spec.credentials.name is set and is not its own name.
//   - DELETE /api/v1/migration/{kind}/{name}: 404 not-found without the file,
//     409 in-use with the objects whose file names it.
//   - PUT /api/v1/migration/source-providers/{name}/credentials
//     {"epoch","username","password"}: credentials.go.
//   - GET /api/v1/migration/source-providers/{name}/machines: machines.go.
//   - POST /api/v1/migration/plans/{name}/migrations and the actions cutover,
//     accept, rollback and cancel of /api/v1/migration/migrations/{name}/:
//     actions.go.
//
// A change answers 202 with the change (convention 4.5 of intent.Answer). A
// request may send If-Match with the blob SHA it read (the ETag); another
// blob answers 409 conflict.
package migration

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"path"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/decisions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/migration/endpoint"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/modelkeys"
)

const (
	// Namespace is the namespace of every migration object.
	Namespace = endpoint.Namespace
	// APIVersion is the API version of every migration object.
	APIVersion = "migration.openova.io/v1alpha1"
	// RequestedBy is the annotation that names the e-mail address of the
	// sovereign-admin whose request wrote the file.
	RequestedBy = "catalyst.openova.io/requested-by"

	// DiscoveryWait bounds the discovery of APIVersion on the primary region.
	DiscoveryWait = 3 * time.Second

	maxBody    = 64 << 10
	maxSummary = 72
)

// ErrNotInstalled is the error of Route.Served when the region serves no
// APIVersion: bp-vm-migration is not installed.
var ErrNotInstalled = errors.New("bp-vm-migration is not installed")

// Kind is one kind the routes write: its name and its plural.
type Kind struct {
	Name, Plural string
}

var (
	sourceProvider = Kind{"SourceProvider", "sourceproviders"}
	networkMap     = Kind{"NetworkMap", "networkmaps"}
	storageMap     = Kind{"StorageMap", "storagemaps"}
	migrationPlan  = Kind{"MigrationPlan", "migrationplans"}
	migrationRun   = Kind{"Migration", "migrations"}
	migrationWave  = Kind{"MigrationWave", "migrationwaves"}
)

// Kinds maps the {kind} of PUT and DELETE /api/v1/migration/{kind}/{name} to
// the kind it writes. A Migration is created by its plan's route; a wave
// groups Migrations that name it in their spec.wave.
var Kinds = map[string]Kind{
	"source-providers": sourceProvider,
	"network-maps":     networkMap,
	"storage-maps":     storageMap,
	"plans":            migrationPlan,
	"waves":            migrationWave,
}

// Dir is the folder of the migration objects of Sovereign fqdn.
func Dir(fqdn string) string {
	return "clusters/" + fqdn + "/intent/migration"
}

// Path is the file of object name of kind k of Sovereign fqdn.
func Path(fqdn string, k Kind, name string) string {
	return Dir(fqdn) + "/" + k.Plural + "/" + name + ".yaml"
}

// Route serves the migration routes.
type Route struct {
	Log *slog.Logger
	// Deps returns the commit library, the informer cache, the Sovereign's
	// FQDN and the flavors of the cloud profile. With Deps nil every route
	// that commits answers 503 git-not-configured.
	Deps func() (intent.Deps, error)
	// Served reports whether region cluster clusterID serves APIVersion: an
	// error that is ErrNotInstalled answers 404 migration-not-installed, any
	// other 503 intent-unavailable. Nil: served.
	Served func(clusterID string) error
	// Vault stores the source credentials; nil answers 503
	// secret-store-not-configured.
	Vault modelkeys.Vault
	// Machines reaches the machine inventory of a source.
	Machines Machines
}

// Register adds the routes to r, a router of signed-in sessions.
func (rt *Route) Register(r chi.Router) {
	r.Put("/api/v1/migration/source-providers/{name}/credentials", rt.Credentials)
	r.Get("/api/v1/migration/source-providers/{name}/machines", rt.SourceMachines)
	r.Post("/api/v1/migration/plans/{name}/migrations", rt.Start)
	r.Post("/api/v1/migration/migrations/{name}/cutover", rt.Cutover)
	r.Post("/api/v1/migration/migrations/{name}/accept", rt.Accept)
	r.Post("/api/v1/migration/migrations/{name}/rollback", rt.Rollback)
	r.Post("/api/v1/migration/migrations/{name}/cancel", rt.Cancel)
	r.Put("/api/v1/migration/{kind}/{name}", rt.Put)
	r.Delete("/api/v1/migration/{kind}/{name}", rt.Delete)
}

// logger is rt.Log, or the default logger.
func (rt *Route) logger() *slog.Logger {
	if rt.Log != nil {
		return rt.Log
	}
	return slog.Default()
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func refuse(w http.ResponseWriter, code int, errCode, detail string) {
	writeJSON(w, code, map[string]string{"error": errCode, "detail": detail})
}

// admin returns the claims of a sovereign-admin session, or answers 401 or 403.
func admin(w http.ResponseWriter, r *http.Request) (*auth.Claims, bool) {
	c := auth.ClaimsFromContext(r.Context())
	if c == nil || strings.TrimSpace(c.Email) == "" {
		refuse(w, http.StatusUnauthorized, "unauthorized", "a session with an e-mail address is required")
		return nil, false
	}
	if !decisions.Approver(c) {
		refuse(w, http.StatusForbidden, "forbidden", "a migration is changed by a sovereign-admin of tier admin or owner")
		return nil, false
	}
	return c, true
}

// objectName returns the {name} of the route, or answers 422 invalid-name
// when it is not a DNS-1123 label (a migration object is named by the
// spec of another, which holds a label).
func objectName(w http.ResponseWriter, r *http.Request) (string, bool) {
	name := chi.URLParam(r, "name")
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		refuse(w, http.StatusUnprocessableEntity, "invalid-name", "the name "+name+" is not a DNS-1123 label: "+strings.Join(errs, "; "))
		return "", false
	}
	return name, true
}

// deps returns the dependencies of a commit, or answers 503.
func (rt *Route) deps(w http.ResponseWriter) (intent.Deps, bool) {
	if rt.Deps == nil {
		refuse(w, http.StatusServiceUnavailable, "git-not-configured", "the commit library is not configured on this API")
		return intent.Deps{}, false
	}
	d, err := rt.Deps()
	switch {
	case errors.Is(err, intent.ErrNotConfigured):
		refuse(w, http.StatusServiceUnavailable, "git-not-configured", err.Error())
		return intent.Deps{}, false
	case errors.Is(err, intent.ErrNotReady):
		w.Header().Set("Retry-After", "5")
		intent.WriteRefusal(w, err)
		return intent.Deps{}, false
	case err != nil:
		w.Header().Set("Retry-After", "5")
		refuse(w, http.StatusServiceUnavailable, "intent-unavailable", "the intent dependencies could not be read: "+err.Error())
		return intent.Deps{}, false
	case d.Git == nil || d.Cache == nil || d.FQDN == "":
		refuse(w, http.StatusServiceUnavailable, "git-not-configured", "the commit library, the informer cache or the Sovereign's FQDN is not configured on this API")
		return intent.Deps{}, false
	}
	if rt.Served == nil {
		return d, true
	}
	switch err := rt.Served(d.ClusterID); {
	case errors.Is(err, ErrNotInstalled):
		refuse(w, http.StatusNotFound, "migration-not-installed", "the primary region serves no "+APIVersion+": "+err.Error())
		return intent.Deps{}, false
	case err != nil:
		w.Header().Set("Retry-After", "5")
		refuse(w, http.StatusServiceUnavailable, "intent-unavailable", "whether the primary region serves "+APIVersion+" could not be read: "+err.Error())
		return intent.Deps{}, false
	}
	return d, true
}

// Discover is Route.Served through the discovery of the region cluster's
// client: ErrNotInstalled when the cluster does not serve the six kinds of
// APIVersion, another error when it has no client, when the discovery fails
// or does not answer within wait.
func Discover(client func(clusterID string) kubernetes.Interface, wait time.Duration) func(clusterID string) error {
	return func(clusterID string) error {
		core := client(clusterID)
		if core == nil {
			return fmt.Errorf("no client of the region cluster %s", clusterID)
		}
		type result struct {
			list *metav1.APIResourceList
			err  error
		}
		// Buffered: the goroutine ends even when the wait is over first.
		ch := make(chan result, 1)
		go func() {
			list, err := core.Discovery().ServerResourcesForGroupVersion(APIVersion)
			ch <- result{list, err}
		}()
		t := time.NewTimer(wait)
		defer t.Stop()
		var res result
		select {
		case res = <-ch:
		case <-t.C:
			return fmt.Errorf("the discovery of %s did not answer within %s", APIVersion, wait)
		}
		switch {
		case apierrors.IsNotFound(res.err):
			return fmt.Errorf("%w (the API server has no %s)", ErrNotInstalled, APIVersion)
		case res.err != nil:
			return fmt.Errorf("discover %s: %w", APIVersion, res.err)
		}
		have := map[string]bool{}
		if res.list != nil {
			for _, ar := range res.list.APIResources {
				have[ar.Name] = true
			}
		}
		var missing []string
		for _, k := range []Kind{sourceProvider, networkMap, storageMap, migrationPlan, migrationRun, migrationWave} {
			if !have[k.Plural] {
				missing = append(missing, k.Plural)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("%w (the API server serves no %s)", ErrNotInstalled, strings.Join(missing, ", "))
		}
		return nil
	}
}

// ifMatch is the request's If-Match header without quotes; "" when not sent.
func ifMatch(r *http.Request) string {
	return strings.Trim(r.Header.Get("If-Match"), `" `)
}

// summary is the subject of a commit, cut to maxSummary characters.
func summary(s string) string {
	if len(s) > maxSummary {
		return s[:maxSummary]
	}
	return s
}

// pathOf returns the file of a migration object of Sovereign fqdn.
func pathOf(fqdn string) func(*unstructured.Unstructured) string {
	return func(o *unstructured.Unstructured) string {
		for _, k := range []Kind{sourceProvider, networkMap, storageMap, migrationPlan, migrationRun, migrationWave} {
			if k.Name == o.GetKind() {
				return Path(fqdn, k, o.GetName())
			}
		}
		return ""
	}
}

// newObject is object name of kind k with spec and the annotation of the
// e-mail address that requested it.
func newObject(k Kind, name, email string, spec map[string]any) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	o.SetAPIVersion(APIVersion)
	o.SetKind(k.Name)
	o.SetNamespace(Namespace)
	o.SetName(name)
	o.SetAnnotations(map[string]string{RequestedBy: email})
	return o
}

// readBody decodes the JSON body into v (with whole numbers as int64), or
// answers 413 or 400.
func readBody(w http.ResponseWriter, r *http.Request, v any) bool {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		refuse(w, http.StatusRequestEntityTooLarge, "body-too-large", fmt.Sprintf("the body is larger than %d bytes", maxBody))
		return false
	case err != nil:
		refuse(w, http.StatusBadRequest, "invalid-body", "the body could not be read")
		return false
	}
	if err := utiljson.Unmarshal(b, v); err != nil {
		refuse(w, http.StatusBadRequest, "invalid-body", "the body is not a JSON object of the route: "+err.Error())
		return false
	}
	return true
}

// readFile reads the file at p as an object. It returns its blob SHA.
func readFile(r *http.Request, d intent.Deps, p string) (*unstructured.Unstructured, string, error) {
	raw, sha, err := d.Git.Read(r.Context(), gitwrite.FleetIntent(d.FQDN), intent.OfferRepo, p)
	if err != nil {
		return nil, "", err
	}
	j, err := yaml.YAMLToJSON(raw)
	if err != nil {
		return nil, "", fmt.Errorf("read %s: %w", p, err)
	}
	obj := map[string]any{}
	if err := utiljson.Unmarshal(j, &obj); err != nil {
		return nil, "", fmt.Errorf("read %s: %w", p, err)
	}
	return &unstructured.Unstructured{Object: obj}, sha, nil
}

// commit submits upserts or deletes and answers the outcome.
func (rt *Route) commit(w http.ResponseWriter, r *http.Request, d intent.Deps, c *auth.Claims, upserts []*unstructured.Unstructured, deletes []intent.Target, subject, match string) {
	o, err := intent.Submit(r.Context(), d, gitwrite.FleetIntent(d.FQDN), intent.OfferRepo, upserts, deletes, pathOf(d.FQDN), summary(subject), intent.Author(c.Email), gitwrite.ViaAPI, match, nil)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	rt.logger().Info("migration: change committed", "change", o.ChangeID, "commit", o.Commit, "subject", subject, "by", c.Email)
	intent.Answer(w, o, intent.OfferRepo, http.StatusAccepted, nil)
}

// celRule is one x-kubernetes-validations rule of a migration kind's CRD. path
// is where the rule sits, "" for the object itself; "[]" after a name is each
// item of that list. holds is the rule in Go: self is the value at path, old
// the value of the object the write replaces for a transition rule (nil when
// there is none).
type celRule struct {
	kind, path, rule, message string
	transition                bool
	holds                     func(self, old any) bool
}

// nameRule is the rule every migration kind's CRD holds on metadata.name.
var nameRule = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// reservedRanges are the ranges no item of spec.networkCIDRs may overlap.
var reservedRanges = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("fe80::/10"),
}

// named is the rule on metadata.name of kind.
func named(kind string) celRule {
	return celRule{kind: kind, path: "",
		rule:    `self.metadata.name.matches('^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$')`,
		message: "metadata.name must match ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$",
		holds: func(self, _ any) bool {
			n, _ := asMap(asMap(self)["metadata"])["name"].(string)
			return nameRule.MatchString(n)
		}}
}

// is reports whether m's field k is the string v.
func is(m map[string]any, k, v string) bool { s, _ := m[k].(string); return s == v }

// typed is a rule of a type-tagged object: when its type is t, field k must
// be present (want) or absent (!want).
func typed(kind, path, prefix, t, k string, want bool) celRule {
	c := celRule{kind: kind, path: path,
		holds: func(self, _ any) bool {
			m := asMap(self)
			return !is(m, "type", t) || present(m, k) == want
		}}
	if want {
		c.rule = "self.type != '" + t + "' || has(self." + k + ")"
		c.message = prefix + k + " is required when " + prefix + "type is " + t
	} else {
		c.rule = "self.type != '" + t + "' || !has(self." + k + ")"
		c.message = prefix + k + " is forbidden when " + prefix + "type is " + t
	}
	return c
}

// uniqueSources is the rule of a map's spec.map: no two entries name the
// same source.id.
func uniqueSources(kind string) celRule {
	return celRule{kind: kind, path: "spec.map",
		rule:    "self.all(e, self.exists_one(f, f.source.id == e.source.id))",
		message: "spec.map source.id values must be unique",
		holds: func(self, _ any) bool {
			l := asList(self)
			for _, e := range l {
				n := 0
				for _, f := range l {
					if reflect.DeepEqual(asMap(asMap(f)["source"])["id"], asMap(asMap(e)["source"])["id"]) {
						n++
					}
				}
				if n != 1 {
					return false
				}
			}
			return true
		}}
}

// immutable is a transition rule self == oldSelf at path of the Migration.
func immutable(path string) celRule {
	return celRule{kind: migrationRun.Name, path: path, transition: true,
		rule:    "self == oldSelf",
		message: path + " is immutable",
		holds:   func(self, old any) bool { return reflect.DeepEqual(self, old) }}
}

// usableRange is the rule on each item of spec.networkCIDRs: a range, /8 or
// longer for IPv4, that overlaps none of reservedRanges (CEL's cidr() refuses
// an IPv4-mapped IPv6 address and a zone).
func usableRange(v any) bool {
	s, _ := v.(string)
	p, err := netip.ParsePrefix(s)
	if err != nil || p.Addr().Is4In6() || (p.Addr().Is4() && p.Bits() < 8) {
		return false
	}
	for _, f := range reservedRanges {
		if p.Contains(f.Addr()) || f.Contains(p.Addr()) {
			return false
		}
	}
	return true
}

// celRules are the rules of the migration kinds' CRDs
// (products/vm-migration/chart/crds).
var celRules = []celRule{
	named(sourceProvider.Name),
	typed(sourceProvider.Name, "spec", "spec.", "vsphere", "url", true),
	typed(sourceProvider.Name, "spec", "spec.", "image", "url", false),
	typed(sourceProvider.Name, "spec", "spec.", "vsphere", "thumbprint", true),
	typed(sourceProvider.Name, "spec", "spec.", "image", "thumbprint", false),
	typed(sourceProvider.Name, "spec", "spec.", "image", "diskLibrary", false),
	typed(sourceProvider.Name, "spec", "spec.", "vsphere", "credentials", true),
	typed(sourceProvider.Name, "spec", "spec.", "image", "readPath", false),
	{kind: sourceProvider.Name, path: "spec",
		rule:    "self.type == 'image' || (has(self.readPath) && self.readPath != 'vddk') || has(self.diskLibrary)",
		message: "spec.diskLibrary is required when spec.readPath is vddk (the value an absent readPath means for type vsphere)",
		holds: func(self, _ any) bool {
			m := asMap(self)
			return is(m, "type", "image") || (present(m, "readPath") && !is(m, "readPath", "vddk")) || present(m, "diskLibrary")
		}},
	typed(sourceProvider.Name, "spec", "spec.", "vsphere", "networkCIDRs", true),
	{kind: sourceProvider.Name, path: "spec.networkCIDRs[]",
		rule: "isCIDR(self) && (cidr(self).ip().family() != 4 || cidr(self).prefixLength() >= 8)" +
			" && !cidr(self).containsIP(ip('127.0.0.0')) && !cidr('127.0.0.0/8').containsIP(cidr(self).ip())" +
			" && !cidr(self).containsIP(ip('::1')) && !cidr('::1/128').containsIP(cidr(self).ip())" +
			" && !cidr(self).containsIP(ip('169.254.0.0')) && !cidr('169.254.0.0/16').containsIP(cidr(self).ip())" +
			" && !cidr(self).containsIP(ip('fe80::')) && !cidr('fe80::/10').containsIP(cidr(self).ip())",
		message: "each item of spec.networkCIDRs must be a range, /8 or longer for IPv4, that does not overlap 127.0.0.0/8, ::1/128, 169.254.0.0/16 or fe80::/10 (so neither 0.0.0.0/0 nor ::/0)",
		holds:   func(self, _ any) bool { return usableRange(self) }},
	named(networkMap.Name),
	uniqueSources(networkMap.Name),
	typed(networkMap.Name, "spec.map[].destination", "destination.", "subnet", "subnetId", true),
	typed(networkMap.Name, "spec.map[].destination", "destination.", "subnet", "cidr", true),
	typed(networkMap.Name, "spec.map[].destination", "destination.", "subnet", "extensionRef", false),
	typed(networkMap.Name, "spec.map[].destination", "destination.", "extension", "cidr", false),
	typed(networkMap.Name, "spec.map[].destination", "destination.", "extension", "subnetId", false),
	typed(networkMap.Name, "spec.map[].destination", "destination.", "extension", "extensionRef", true),
	named(storageMap.Name),
	uniqueSources(storageMap.Name),
	named(migrationPlan.Name),
	named(migrationRun.Name),
	immutable("spec.plan"),
	immutable("spec.rehearsal"),
	{kind: migrationRun.Name, path: "spec.rollback",
		rule:    "!self.requested || has(self.reason)",
		message: "spec.rollback.reason is required when spec.rollback.requested is true",
		holds: func(self, _ any) bool {
			m := asMap(self)
			return m["requested"] != true || present(m, "reason")
		}},
	{kind: migrationRun.Name, path: "spec", transition: true,
		rule:    "has(self.vms) == has(oldSelf.vms) && (!has(self.vms) || self.vms == oldSelf.vms)",
		message: "spec.vms is immutable",
		holds: func(self, old any) bool {
			m, o := asMap(self), asMap(old)
			return present(m, "vms") == present(o, "vms") && (!present(m, "vms") || reflect.DeepEqual(m["vms"], o["vms"]))
		}},
	named(migrationWave.Name),
	{kind: migrationWave.Name, path: "spec.window",
		rule:    "self.notAfter > self.notBefore",
		message: "spec.window.notAfter must be later than spec.window.notBefore",
		holds: func(self, _ any) bool {
			m := asMap(self)
			from, okFrom := instant(m["notBefore"])
			to, okTo := instant(m["notAfter"])
			return okFrom && okTo && to.After(from)
		}},
}

// instant is v read as a date-time of the schema (RFC 3339), which CEL
// compares as a timestamp.
func instant(v any) (time.Time, bool) {
	s, _ := v.(string)
	t, err := time.Parse(time.RFC3339, s)
	return t, err == nil
}

// listRule is one x-kubernetes-list-type of a list under the spec of a
// migration kind's CRD: a set holds no item twice, a map no two items with the
// same keys.
type listRule struct {
	kind, path, listType string
	keys                 []string
}

// listRules are the list types under spec of the migration kinds' CRDs.
var listRules = []listRule{
	{kind: migrationPlan.Name, path: "spec.hooks", listType: "map", keys: []string{"name"}},
	{kind: migrationPlan.Name, path: "spec.vms", listType: "map", keys: []string{"id"}},
	{kind: migrationWave.Name, path: "spec.order", listType: "set"},
}

func asMap(v any) map[string]any { m, _ := v.(map[string]any); return m }

func asList(v any) []any { l, _ := v.([]any); return l }

// present is CEL's has(): the field is set.
func present(m map[string]any, k string) bool { v, ok := m[k]; return ok && v != nil }

// located is one value of a document and its field path, nil for the
// document itself.
type located struct {
	path  *field.Path
	value any
}

// at is every value at p in doc, p being a path of the rule tables.
func at(doc map[string]any, p string) []located {
	cur := []located{{value: doc}}
	if p == "" {
		return cur
	}
	for _, seg := range strings.Split(p, ".") {
		name, each := strings.CutSuffix(seg, "[]")
		var next []located
		for _, l := range cur {
			v, ok := asMap(l.value)[name]
			if !ok || v == nil {
				continue
			}
			fp := field.NewPath(name)
			if l.path != nil {
				fp = l.path.Child(name)
			}
			if !each {
				next = append(next, located{fp, v})
				continue
			}
			for i, item := range asList(v) {
				next = append(next, located{fp.Index(i), item})
			}
		}
		cur = next
	}
	return cur
}

// shown is the value a finding names: the type of an object or a list, as
// the API server shows it, the value itself otherwise.
func shown(v any) any {
	switch v.(type) {
	case map[string]any:
		return "object"
	case []any:
		return "array"
	}
	return v
}

// crdRules runs the rules of the CRD of doc's kind on doc; olds are the
// objects the write replaces, the old values of a transition rule.
func crdRules(doc map[string]any, olds []map[string]any) field.ErrorList {
	kind, _ := doc["kind"].(string)
	var errs field.ErrorList
	for _, c := range celRules {
		if c.kind != kind {
			continue
		}
		for _, l := range at(doc, c.path) {
			ok := true
			if c.transition {
				for _, old := range olds {
					for _, o := range at(old, c.path) {
						ok = ok && c.holds(l.value, o.value)
					}
				}
			} else {
				ok = c.holds(l.value, nil)
			}
			if ok {
				continue
			}
			if l.path == nil {
				n, _ := asMap(asMap(l.value)["metadata"])["name"].(string)
				errs = append(errs, field.Invalid(field.NewPath("metadata", "name"), n, c.message))
				continue
			}
			errs = append(errs, field.Invalid(l.path, shown(l.value), c.message))
		}
	}
	for _, lr := range listRules {
		if lr.kind != kind {
			continue
		}
		for _, l := range at(doc, lr.path) {
			seen := map[string]bool{}
			for i, item := range asList(l.value) {
				key := any(item)
				if lr.listType == "map" {
					tuple := make([]any, 0, len(lr.keys))
					for _, k := range lr.keys {
						tuple = append(tuple, asMap(item)[k])
					}
					key = tuple
				}
				b, _ := json.Marshal(key)
				if seen[string(b)] {
					errs = append(errs, field.Duplicate(l.path.Index(i), shown(item)))
				}
				seen[string(b)] = true
			}
		}
	}
	return errs
}

// ruled reports whether obj holds the x-kubernetes-validations rules and the
// list types of its CRD, old being the object the write replaces (nil: none,
// so no transition rule runs), or answers 422 schema-invalid: the API server
// would refuse the file and Flux would apply no change of the fleet
// repository.
func ruled(w http.ResponseWriter, obj, old *unstructured.Unstructured) bool {
	var olds []map[string]any
	if old != nil {
		olds = append(olds, old.Object)
	}
	errs := crdRules(obj.Object, olds)
	if len(errs) == 0 {
		return true
	}
	intent.WriteRefusal(w, &intent.SchemaError{Kind: obj.GetKind(), Name: obj.GetName(), Errors: errs})
	return false
}

// Put creates or replaces a source, a network map, a storage map, a plan or a
// wave.
func (rt *Route) Put(w http.ResponseWriter, r *http.Request) {
	c, ok := admin(w, r)
	if !ok {
		return
	}
	k, known := Kinds[chi.URLParam(r, "kind")]
	if !known {
		refuse(w, http.StatusNotFound, "unknown-kind", "no migration kind is written at "+chi.URLParam(r, "kind"))
		return
	}
	name, ok := objectName(w, r)
	if !ok {
		return
	}
	spec := map[string]any{}
	if !readBody(w, r, &spec) {
		return
	}
	obj := newObject(k, name, c.Email, spec)
	if errs := intent.Validate(obj); len(errs) > 0 {
		intent.WriteRefusal(w, &intent.SchemaError{Kind: k.Name, Name: name, Errors: errs})
		return
	}
	if !ruled(w, obj, nil) {
		return
	}
	if k == sourceProvider {
		if n, found, _ := unstructured.NestedString(spec, "credentials", "name"); found && n != name {
			refuse(w, http.StatusUnprocessableEntity, "credentials-name", "spec.credentials.name of a source must be its own name, "+name+": its credential is stored at source-"+name)
			return
		}
	}
	d, ok := rt.deps(w)
	if !ok {
		return
	}
	if k == migrationPlan && !flavorsKnown(w, r, d, spec) {
		return
	}
	rt.commit(w, r, d, c, []*unstructured.Unstructured{obj}, nil, "migration: put "+k.Name+" "+name, ifMatch(r))
}

// flavorsKnown reports whether every machine of the plan's spec names a
// flavor of the cloud profile, or answers.
func flavorsKnown(w http.ResponseWriter, r *http.Request, d intent.Deps, spec map[string]any) bool {
	if d.MachineFlavors == nil {
		intent.WriteRefusal(w, fmt.Errorf("%w: the cloud profile's flavors are not readable on this API", intent.ErrNotConfigured))
		return false
	}
	flavors, err := d.MachineFlavors(r.Context())
	if err != nil {
		intent.WriteRefusal(w, fmt.Errorf("%w: %v", intent.ErrCloudProfile, err))
		return false
	}
	offered := map[string]bool{}
	for _, f := range flavors {
		offered[f] = true
	}
	vms, _, _ := unstructured.NestedSlice(spec, "vms")
	var unknown []string
	for _, v := range vms {
		m, _ := v.(map[string]any)
		f, _ := m["flavor"].(string)
		if !offered[f] {
			unknown = append(unknown, f)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(flavors)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":   "flavor-unknown",
			"detail":  "the cloud profile offers no flavor " + strings.Join(unknown, ", "),
			"unknown": unknown,
			"flavors": flavors,
		})
		return false
	}
	return true
}

// ref is an object that names another in its spec.
type ref struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// referrers lists, for each kind, the kinds whose spec names an object of it
// and the field that names it.
var referrers = map[Kind][]struct {
	by    Kind
	field []string
}{
	sourceProvider: {{networkMap, []string{"provider"}}, {storageMap, []string{"provider"}}, {migrationPlan, []string{"provider"}}},
	networkMap:     {{migrationPlan, []string{"map", "network"}}},
	storageMap:     {{migrationPlan, []string{"map", "storage"}}},
	migrationPlan:  {{migrationRun, []string{"plan"}}},
	migrationWave:  {{migrationRun, []string{"wave"}}},
}

// users returns the objects whose file names object name of kind k.
func users(r *http.Request, d intent.Deps, k Kind, name string) ([]ref, error) {
	var out []ref
	for _, by := range referrers[k] {
		dir := Dir(d.FQDN) + "/" + by.by.Plural
		entries, err := d.Git.List(r.Context(), gitwrite.FleetIntent(d.FQDN), intent.OfferRepo, dir)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.IsDir || !strings.HasSuffix(e.Path, ".yaml") {
				continue
			}
			o, _, err := readFile(r, d, path.Join(dir, path.Base(e.Path)))
			if err != nil {
				return nil, err
			}
			if v, _, _ := unstructured.NestedString(o.Object, append([]string{"spec"}, by.field...)...); v == name {
				out = append(out, ref{Kind: by.by.Name, Name: o.GetName()})
			}
		}
	}
	return out, nil
}

// gone is the informer cache without the objects that are being deleted, so
// a delete is applied once the object carries a deletion timestamp.
type gone struct{ intent.ObjectCache }

func (c gone) Get(clusterID, kind, namespace, name string) *unstructured.Unstructured {
	if o := c.ObjectCache.Get(clusterID, kind, namespace, name); o != nil && o.GetDeletionTimestamp() == nil {
		return o
	}
	return nil
}

// Delete removes a source, a network map, a storage map or a plan that no
// other file names.
func (rt *Route) Delete(w http.ResponseWriter, r *http.Request) {
	c, ok := admin(w, r)
	if !ok {
		return
	}
	k, known := Kinds[chi.URLParam(r, "kind")]
	if !known {
		refuse(w, http.StatusNotFound, "unknown-kind", "no migration kind is written at "+chi.URLParam(r, "kind"))
		return
	}
	name, ok := objectName(w, r)
	if !ok {
		return
	}
	d, ok := rt.deps(w)
	if !ok {
		return
	}
	p := Path(d.FQDN, k, name)
	_, sha, err := d.Git.Read(r.Context(), gitwrite.FleetIntent(d.FQDN), intent.OfferRepo, p)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	if m := ifMatch(r); m != "" && m != sha {
		intent.WriteRefusal(w, &gitwrite.ConflictError{Path: p, Want: m, Current: sha})
		return
	}
	by, err := users(r, d, k, name)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	if len(by) > 0 {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":  "in-use",
			"detail": k.Name + " " + name + " is named by other migration objects; delete or change them first",
			"by":     by,
		})
		return
	}
	d.Cache = gone{d.Cache}
	del := intent.Target{APIVersion: APIVersion, Kind: k.Name, Namespace: Namespace, Name: name, Path: p}
	rt.commit(w, r, d, c, nil, []intent.Target{del}, "migration: delete "+k.Name+" "+name, sha)
}
