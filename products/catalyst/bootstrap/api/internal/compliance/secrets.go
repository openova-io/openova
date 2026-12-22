// secrets.go — the secrets signals of route R18 (CMP-154): per region, the
// Secrets that no entry of the exception register covers, the entries whose
// review is overdue, and the static secrets older than their rotation period.
// They are shown beside the region and never scored: no check, finding or axis
// reads them. The answer holds counts only: no name of a Secret, no namespace
// of one and no content.
package compliance

import (
	_ "embed"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/yaml"
)

const (
	// The kinds of the cache that the secrets signals read.
	kindSecret         = "secret"
	kindNamespace      = "namespace"
	kindPushSecret     = "pushsecret"
	kindExternalSecret = "externalsecret"

	// organizationNamespaceLabel marks a namespace of an Organization: it is
	// not a platform namespace.
	organizationNamespaceLabel = "openova.io/organization"
	// libraryLabel with the value libraryName marks the PushSecrets of the
	// secrets library: one per epoch of a static secret.
	libraryLabel = "secrets.openova.io/library"
	libraryName  = "secrets-lib"

	giteaTokenNamespace  = "flux-system"
	giteaTokenName       = "gitea-webhook-token"      //nolint:gosec // G101: the name of a static secret, not a credential
	databasePasswordType = "kubernetes.io/basic-auth" //nolint:gosec // G101: a type of Secret, not a credential

	// staticSecretPeriod is the rotation period of a database password and of
	// a Gitea token by platform/external-secrets/README.md, section "Secret
	// Types". No other kind of static secret has a stated period.
	staticSecretPeriod = 90 * 24 * time.Hour

	reviewDateLayout = "2006-01-02"
)

// uncountedSecretTypes are the Secret types the register does not judge, those
// of scripts/secret-object-register.py.
var uncountedSecretTypes = map[string]bool{
	"kubernetes.io/service-account-token": true,
	"helm.sh/release.v1":                  true,
	"bootstrap.kubernetes.io/token":       true,
}

// epochName splits the name of a PushSecret of the secrets library into the
// name of the static secret and the epoch.
var epochName = regexp.MustCompile(`^(.+)-e([0-9]+)$`)

// secretRegisterYAML is the copy of
// scripts/secret-guard-baselines/secret-object-register.yaml that the API
// embeds; TestTheSecretRegisterCopyIsCurrent holds it equal to the source.
//
//go:embed secret-object-register.yaml
var secretRegisterYAML []byte

// secretRegister is the exception register of Secret objects.
type secretRegister struct {
	AllowedUnmatched *int                  `json:"allowedUnmatched"`
	Entries          []secretRegisterEntry `json:"entries"`
}

type secretRegisterEntry struct {
	ID        string `json:"id"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Class     string `json:"class"`
	ReviewBy  string `json:"reviewBy"`

	pattern *regexp.Regexp // Name, for the whole name of a Secret
}

// embeddedSecretRegister parses the embedded register once.
var embeddedSecretRegister = sync.OnceValues(func() (*secretRegister, error) {
	reg := &secretRegister{}
	if err := yaml.Unmarshal(secretRegisterYAML, reg); err != nil {
		return nil, err
	}
	if reg.AllowedUnmatched == nil || len(reg.Entries) == 0 {
		return nil, errors.New("it holds no limit or no entry")
	}
	for i := range reg.Entries {
		e := &reg.Entries[i]
		pattern, err := regexp.Compile(`^(?:` + e.Name + `)$`)
		if err != nil {
			return nil, fmt.Errorf("entry %s: %w", e.ID, err)
		}
		if _, err := time.Parse(reviewDateLayout, e.ReviewBy); e.ReviewBy != "" && err != nil {
			return nil, fmt.Errorf("entry %s: %w", e.ID, err)
		}
		e.pattern = pattern
	}
	return reg, nil
})

// matches reports whether an entry covers the Secret of a platform namespace.
// The namespace "<organization>" of an entry never equals a real one.
func (reg *secretRegister) matches(namespace, name string) bool {
	for _, e := range reg.Entries {
		if (e.Namespace == "*" || e.Namespace == namespace) && e.pattern.MatchString(name) {
			return true
		}
	}
	return false
}

// overdue counts the entries of class U or T whose review date is before the
// day of now in UTC. An entry with no date is not overdue.
func (reg *secretRegister) overdue(now time.Time) int {
	today, n := now.UTC().Format(reviewDateLayout), 0
	for _, e := range reg.Entries {
		if (e.Class == "U" || e.Class == "T") && e.ReviewBy != "" && e.ReviewBy < today {
			n++
		}
	}
	return n
}

// SecretCount is one secrets signal of a region, in a state of the access
// signals: AccessCounted with the count, its limit and whether it is over the
// limit, or AccessNotInstalled or AccessNotKnown with the reason.
type SecretCount struct {
	State         string `json:"state"`
	Count         *int   `json:"count,omitempty"`
	Limit         *int   `json:"limit,omitempty"`
	Over          *bool  `json:"over,omitempty"`
	WithoutPeriod *int   `json:"withoutPeriod,omitempty"` // staticOverAge only: the static secrets no period judges
	Reason        string `json:"reason,omitempty"`
}

// SecretsAnswer is the secrets signals of one region.
type SecretsAnswer struct {
	Unregistered   SecretCount `json:"unregistered"`
	ReviewsOverdue SecretCount `json:"reviewsOverdue"`
	StaticOverAge  SecretCount `json:"staticOverAge"`
}

func secretCounted(n, limit int) SecretCount {
	over := n > limit
	return SecretCount{State: AccessCounted, Count: &n, Limit: &limit, Over: &over}
}

func secretNotKnown(reason string) SecretCount {
	return SecretCount{State: AccessNotKnown, Reason: reason}
}

// secrets answers the secrets signals of the cluster at now; sync and held are
// those of rm.sync.
func (rm *ReadModel) secrets(cluster string, sync map[string]bool, held bool, now time.Time) SecretsAnswer {
	a := SecretsAnswer{StaticOverAge: rm.staticOverAge(cluster, sync, held, now)}
	reg, err := embeddedSecretRegister()
	if err != nil {
		a.Unregistered = secretNotKnown("the register of Secret objects: " + err.Error())
		a.ReviewsOverdue = a.Unregistered
		return a
	}
	a.Unregistered = rm.unregistered(cluster, sync, held, reg)
	// The register is one file, so this number needs no cache and is the same
	// for every region.
	a.ReviewsOverdue = secretCounted(reg.overdue(now), 0)
	return a
}

// unregistered counts the Secrets of the platform namespaces of the cluster
// that no register entry matches, by the rules of the census of
// scripts/secret-object-register.py.
func (rm *ReadModel) unregistered(cluster string, sync map[string]bool, held bool, reg *secretRegister) SecretCount {
	namespaces, reason := rm.coreObjects(cluster, kindNamespace, sync, held)
	if reason != "" {
		return secretNotKnown(reason)
	}
	secrets, reason := rm.coreObjects(cluster, kindSecret, sync, held)
	if reason != "" {
		return secretNotKnown(reason)
	}
	organization := map[string]bool{}
	for _, o := range namespaces {
		if _, ok := o.GetLabels()[organizationNamespaceLabel]; ok {
			organization[o.GetName()] = true
		}
	}
	n := 0
	for _, o := range secrets {
		kind, _, _ := unstructured.NestedString(o.Object, "type")
		if !organization[o.GetNamespace()] && !uncountedSecretTypes[kind] && !reg.matches(o.GetNamespace(), o.GetName()) {
			n++
		}
	}
	return secretCounted(n, *reg.AllowedUnmatched)
}

// coreObjects lists a kind that every Kubernetes API serves from the cache of
// the cluster, or says why the cache cannot answer it.
func (rm *ReadModel) coreObjects(cluster, kind string, sync map[string]bool, held bool) ([]*unstructured.Unstructured, string) {
	switch {
	case rm.store == nil:
		return nil, ReasonNoStore
	case !held:
		return nil, ReasonRegionNoCache
	case len(notListed(sync, kind)) > 0:
		return nil, ReasonRegionNotListed + ": " + kind
	}
	objs, _, err := rm.store.List(cluster, kind, labels.Everything())
	if err != nil {
		return nil, kind + ": " + err.Error()
	}
	return objs, ""
}

// staticSecret is one static secret: the PushSecrets of one namespace that
// differ in their epoch only. A rotation raises the epoch and so creates an
// object, so its age is that of the object with the highest epoch.
type staticSecret struct {
	epoch   uint64
	created time.Time
}

// staticOverAge counts the static secrets of the cluster that are older than
// their rotation period at now.
func (rm *ReadModel) staticOverAge(cluster string, sync map[string]bool, held bool, now time.Time) SecretCount {
	var pushed, external []*unstructured.Unstructured
	collect := func(into *[]*unstructured.Unstructured) func(*unstructured.Unstructured) int {
		return func(o *unstructured.Unstructured) int {
			*into = append(*into, o)
			return 0
		}
	}
	if a := rm.accessCount(cluster, kindPushSecret, sync, held, collect(&pushed)); a.State != AccessCounted {
		return SecretCount{State: a.State, Reason: a.Reason}
	}
	// The kind of a static secret is read from its ExternalSecret: without
	// that kind a database password would pass as a secret with no period.
	if a := rm.accessCount(cluster, kindExternalSecret, sync, held, collect(&external)); a.State != AccessCounted {
		return secretNotKnown(a.Reason)
	}
	basicAuth := map[[2]string]bool{}
	for _, o := range external {
		kind, _, _ := unstructured.NestedString(o.Object, "spec", "target", "template", "type")
		basicAuth[[2]string{o.GetNamespace(), o.GetName()}] = kind == databasePasswordType
	}
	n, withoutPeriod := 0, 0
	for key, s := range staticSecrets(pushed) {
		if !basicAuth[key] && key != [2]string{giteaTokenNamespace, giteaTokenName} {
			withoutPeriod++
		} else if now.Sub(s.created) > staticSecretPeriod {
			n++
		}
	}
	c := secretCounted(n, 0)
	c.WithoutPeriod = &withoutPeriod
	return c
}

// staticSecrets groups the PushSecrets of the secrets library by namespace and
// by name before the epoch. A name with no epoch stands for itself.
func staticSecrets(pushed []*unstructured.Unstructured) map[[2]string]staticSecret {
	out := map[[2]string]staticSecret{}
	for _, o := range pushed {
		if o.GetLabels()[libraryLabel] != libraryName {
			continue
		}
		s, name := staticSecret{created: o.GetCreationTimestamp().Time}, o.GetName()
		if m := epochName.FindStringSubmatch(name); m != nil {
			if epoch, err := strconv.ParseUint(m[2], 10, 64); err == nil {
				s.epoch, name = epoch, m[1]
			}
		}
		key := [2]string{o.GetNamespace(), name}
		if held, ok := out[key]; !ok || s.epoch > held.epoch {
			out[key] = s
		}
	}
	return out
}
