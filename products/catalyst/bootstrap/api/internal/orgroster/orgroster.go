// Package orgroster answers one question: which role does a person hold in an
// Organization at this moment. The answer is the Organization's own record,
// spec.owners of its Organization object. The issuer of agent tokens
// (internal/agenttoken) and the entry of an Organization's console
// (internal/handler) both ask here, so the two cannot disagree. It is a package
// of its own because the tests of agenttoken import handler.
package orgroster

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/core/services/shared/orgname"
)

// ErrNotFound: no Organization object has the name asked for.
var ErrNotFound = errors.New("no such Organization")

// Resource is the cluster-scoped Organization object; its name is the slug, and
// spec.owners lists its people and their roles.
var Resource = schema.GroupVersionResource{Group: "orgs.openova.io", Version: "v1", Resource: "organizations"}

var (
	mu        sync.Mutex
	inCluster dynamic.Interface
)

// InCluster is the client of the cluster this pod runs in. It is built on first
// use and kept once it is built. Every request to an Organization's console
// reads through it, so its rate limit is above the library's default of 5 per
// second.
func InCluster() (dynamic.Interface, error) {
	mu.Lock()
	defer mu.Unlock()
	if inCluster != nil {
		return inCluster, nil
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	cfg.QPS, cfg.Burst = 50, 100
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	inCluster = dyn
	return dyn, nil
}

// Person is one entry of spec.owners: a person the Organization itself lists and
// the role it gives them, in lower case.
type Person struct {
	Email string `json:"email"`
	Role  string `json:"role"`
	// InvitedUntil is the last day of an invitation the person has not accepted
	// yet (orgmembers.Ended), "" for a person who is in.
	InvitedUntil string `json:"invitedUntil,omitempty"`
	// Environments are the names of the Environments in which a person with the
	// role developer changes Applications.
	Environments []string `json:"environments,omitempty"`
}

// People returns the persons spec.owners of the Organization org lists. Its
// errors are those of RoleIn.
func People(ctx context.Context, dyn dynamic.Interface, org string) ([]Person, error) {
	obj, err := dyn.Resource(Resource).Get(ctx, org, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("the Organization %s: %w", org, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("the Organization %s could not be read: %v", org, err)
	}
	owners, _, err := unstructured.NestedSlice(obj.Object, "spec", "owners")
	if err != nil {
		return nil, fmt.Errorf("spec.owners of Organization %s: %v", org, err)
	}
	return PeopleOf(owners), nil
}

// PeopleOf reads the entries of spec.owners. An entry without an address is
// nobody.
func PeopleOf(owners []any) []Person {
	people := make([]Person, 0, len(owners))
	for _, o := range owners {
		entry, _ := o.(map[string]any)
		e, _ := entry["email"].(string)
		role, _ := entry["role"].(string)
		until, _ := entry[InvitedUntilField].(string)
		if e = strings.TrimSpace(e); e != "" {
			people = append(people, Person{Email: e, Role: strings.ToLower(strings.TrimSpace(role)), InvitedUntil: until, Environments: environmentsOf(entry)})
		}
	}
	return people
}

// The fields of an entry of spec.owners for Person.InvitedUntil and
// Person.Environments.
const (
	InvitedUntilField = "invitedUntil"
	EnvironmentsField = "environments"
)

func environmentsOf(entry map[string]any) (names []string) {
	list, _ := entry[EnvironmentsField].([]any)
	for _, n := range list {
		if name, _ := n.(string); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// Find returns the first entry with this address (orgname.SamePerson).
func Find(people []Person, email string) (Person, bool) {
	for _, p := range people {
		if strings.TrimSpace(email) != "" && orgname.SamePerson(p.Email, email) {
			return p, true
		}
	}
	return Person{}, false
}

// RoleOf is the role of the first entry with this email, or "". An invitation
// that has ended gives none.
func RoleOf(people []Person, email string) string {
	p, _ := Find(people, email)
	if orgmembers.Ended(p.InvitedUntil, time.Now()) {
		return ""
	}
	return p.Role
}

// RoleIn returns the role the person with email holds in the Organization org:
// the role of their entry in spec.owners, in lower case, or "" when the
// Organization does not list them. The error wraps ErrNotFound when there is no
// such Organization; any other error means it could not be read. A caller treats
// every error as "not known", never as a role.
func RoleIn(ctx context.Context, dyn dynamic.Interface, org, email string) (string, error) {
	people, err := People(ctx, dyn, org)
	return RoleOf(people, email), err
}
