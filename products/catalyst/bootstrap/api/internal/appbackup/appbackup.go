// Package appbackup holds the calls of the routes that write an Application: each of them orders the backup of the
// Application's database (docs/adr/0083). The two create routes order it with the Application, the update route for
// one that was installed before its Blueprint named the entry. What is ordered and where the bucket lies is package
// binding's (binding.PlanOrder).
package appbackup

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability/binding"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// Orders orders the backups of one request.
type Orders struct {
	Client dynamic.Interface
	Deps   intent.Deps
	// Intent reads the dependencies again when a commit is tried again (binding.AddConsumer).
	Intent intent.DepsFunc
	// Index is the capability index; nil is the one the binary embeds.
	Index capability.Index
	// Version is the catalogue's chart version of a Blueprint.
	Version binding.ChartVersion
	Author  gitwrite.Identity
	Log     *slog.Logger
}

// RequiresFunc answers spec.requires of a Blueprint.
type RequiresFunc func(ctx context.Context, blueprint string) ([]capability.Requirement, error)

func malformed(err error) *binding.Refusal {
	return &binding.Refusal{Status: http.StatusBadGateway, Code: "blueprint-schema-malformed", Message: err.Error()}
}

// With orders the backup of consumer's own database, by requires, and of each provider Application made with it, by
// the provider's own Blueprint.
func (o Orders) With(ctx context.Context, requires []capability.Requirement, of RequiresFunc, consumer *unstructured.Unstructured, providers ...*unstructured.Unstructured) *binding.Refusal {
	if r := binding.OrderOwn(ctx, o.Client, o.Deps, o.Index, consumer, requires); r != nil {
		return r
	}
	for _, p := range providers {
		blueprint, _, _ := unstructured.NestedString(p.Object, "spec", "blueprintRef", "name")
		requires, err := of(ctx, blueprint)
		if err != nil {
			return &binding.Refusal{Status: http.StatusServiceUnavailable, Code: "blueprint-unavailable", Message: err.Error()}
		}
		if r := binding.OrderOwn(ctx, o.Client, o.Deps, o.Index, p, requires); r != nil {
			return r
		}
	}
	return nil
}

// CreateApplication orders the backup of obj's own database by raw, the Blueprint object of the version obj installs, and
// commits obj. One that holds the binding of a backup goes the way of every Application with a Context in a shared
// instance (binding.AddConsumer), which writes the Organization's section after the commit. A name that is taken is
// intent.ErrExists, also for the same request again: its section is written by then.
func (o Orders) CreateApplication(ctx context.Context, org string, obj *unstructured.Unstructured, raw map[string]interface{}) (intent.Outcome, error) {
	requires, err := binding.RequiresOf(raw)
	if err != nil {
		return intent.Outcome{}, malformed(err)
	}
	if r := binding.OrderOwn(ctx, o.Client, o.Deps, o.Index, obj, requires); r != nil {
		return intent.Outcome{}, r
	}
	objs := []*unstructured.Unstructured{obj}
	if !binding.HoldsOrdered(obj) {
		return intent.CreateApplications(ctx, o.Deps, org, objs, o.Author, gitwrite.ViaAPI)
	}
	out, err := binding.AddConsumer(ctx, o.Intent, o.Deps, o.Index, org, objs, nil, false, o.Version, o.Author, gitwrite.ViaAPI)
	if r, ok := err.(*binding.Refusal); (ok && r.Code == "name-collision") || (err == nil && out.Noop) {
		return out, fmt.Errorf("%w: Application %s/%s", intent.ErrExists, org, obj.GetName())
	}
	return out, err
}

// Plan answers the backup an update of cur orders: cur's database has none yet and target, the Blueprint version
// the update installs, names one. A target that was not read orders nothing.
func (o Orders) Plan(ctx context.Context, cur *unstructured.Unstructured, target map[string]interface{}) (binding.PlatformOrder, error) {
	if target == nil {
		return binding.PlatformOrder{}, nil
	}
	requires, err := binding.RequiresOf(target)
	if err != nil {
		return binding.PlatformOrder{}, malformed(err)
	}
	order, r := binding.PlanOrder(ctx, o.Client, o.Deps, o.Index, cur, requires)
	if r != nil {
		return binding.PlatformOrder{}, r // never a nil *Refusal in an error
	}
	return order, nil
}

// Section writes the Organization's section after an update committed file with the binding of a backup. An update
// that ordered the backup answers a failure, as a create does; any other one of an Application that holds a backup
// heals a section an earlier call left unwritten, and its own answer does not depend on it.
func (o Orders) Section(ctx context.Context, file *unstructured.Unstructured, ordered binding.PlatformOrder, change string) error {
	if file == nil || !binding.HoldsOrdered(file) {
		return nil
	}
	r := binding.WriteSectionsOf(ctx, o.Deps, o.Index, file.GetNamespace(), []*unstructured.Unstructured{file}, o.Version, change, o.Author)
	if r == nil {
		return nil
	}
	if ordered.Ordered() {
		return r
	}
	o.Log.Warn("application update: the section of the database's backup is not written; the next update writes it", "name", file.GetName(), "namespace", file.GetNamespace(), "code", r.Code, "reason", r.Message)
	return nil
}
