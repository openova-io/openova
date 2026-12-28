package binding

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// A binding of an installed Application moves to another service account by expand and contract, so the
// Application answers all the time:
//
//	start   the provider's Context gets a new binding path and names the old one as `previous`; the consumer's
//	        binding names the new path. The provider keeps both logins, so the running pods go on with the old one
//	        and the new pods start with the new one.
//	finish  an update made after the new pods are ready drops `previous`; the provider removes the old login.
//	back    until then an update that asks for the old account swaps the two paths; both logins still stand.
//
// The consumer's file and the provider's are written in one commit.

// LabelApplication is the label the Application controller puts on every HelmRelease of an Application.
const LabelApplication = "catalyst.openova.io/app"

// move is the change of one binding: the consumer goes from one path to another, and the provider's Context
// holds previous beside it ("" holds none). from == to ends a move.
type move struct {
	alias, account     string
	provider           *unstructured.Unstructured // the live Application
	from, to, previous string
}

// Moves are the changes one update of a consumer makes to its bindings.
type Moves struct{ moves []move }

// Unfinished reports whether a binding of consumer still has its previous login, so PlanMoves needs the
// consumer's HelmReleases.
func Unfinished(consumer *unstructured.Unstructured, apps []unstructured.Unstructured) bool {
	for _, b := range bindingsOf(consumer) {
		if _, entry := contextAt(apps, b.path); entry != nil && previousOf(entry) != "" {
			return true
		}
	}
	return false
}

// PlanUpdate reads what PlanMoves needs from the cluster for an update of the Application cur (kind
// applications) to the Blueprint version target, and returns its plan. A nil target was not read. An
// Application without a binding reads nothing.
func PlanUpdate(ctx context.Context, client dynamic.Interface, applications schema.GroupVersionResource, cur *unstructured.Unstructured, target map[string]interface{}) (Moves, error) {
	if held, _, _ := unstructured.NestedMap(cur.Object, "spec", "parameters", "bindings"); len(held) == 0 {
		return Moves{}, nil
	}
	unread := func(err error) (Moves, error) {
		return Moves{}, &Refusal{Status: http.StatusBadGateway, Code: "bindings-unreadable", Message: err.Error()}
	}
	var requires []capability.Requirement
	if target != nil {
		requires = []capability.Requirement{}
		spec, _ := target["spec"].(map[string]interface{})
		b, err := json.Marshal(spec["requires"])
		if err == nil && spec["requires"] != nil {
			err = json.Unmarshal(b, &requires)
		}
		if err != nil {
			return unread(fmt.Errorf("spec.requires of the Blueprint: %w", err))
		}
	}
	apps, err := client.Resource(applications).Namespace(cur.GetNamespace()).List(ctx, metav1.ListOptions{})
	if err != nil {
		return unread(err)
	}
	var releases []unstructured.Unstructured
	if Unfinished(cur, apps.Items) {
		list, err := client.Resource(helmwatch.HelmReleaseGVR).Namespace(cur.GetNamespace()).List(ctx, metav1.ListOptions{LabelSelector: LabelApplication + "=" + cur.GetName()})
		if err != nil {
			return unread(err)
		}
		releases = list.Items
	}
	moves, refusal := PlanMoves(cur, requires, apps.Items, releases)
	if refusal != nil { // never a nil *Refusal in an error
		return Moves{}, refusal
	}
	return moves, nil
}

// Keep returns next, the parameters that replace those of the Application cur, with the bindings cur has: they
// are the platform's, so an edit that leaves them out, or echoes an older copy, changes none.
func Keep(cur *unstructured.Unstructured, next map[string]interface{}) map[string]interface{} {
	bindings, bound, _ := unstructured.NestedFieldCopy(cur.Object, "spec", "parameters", "bindings")
	if !bound {
		return next
	}
	out := maps.Clone(next)
	if out == nil {
		out = map[string]interface{}{}
	}
	out["bindings"] = bindings
	return out
}

// PlanMoves compares where the bindings of consumer lie with the accounts requires names and returns the
// changes. requires is the spec.requires of the Blueprint version the update installs; nil when it was not read:
// then no move starts and one that is complete still ends. apps are the Applications of the Organization and
// releases the consumer's HelmReleases, both as the cluster holds them.
func PlanMoves(consumer *unstructured.Unstructured, requires []capability.Requirement, apps, releases []unstructured.Unstructured) (Moves, *Refusal) {
	var out Moves
	named := map[string]capability.Requirement{}
	for _, r := range requires {
		named[r.Alias] = r
	}
	for _, b := range bindingsOf(consumer) {
		r, ok := named[b.alias]
		now, known := accountOf(b.path)
		if !ok {
			if requires != nil {
				continue
			}
			r = capability.Requirement{Alias: b.alias, ServiceAccount: now}
		}
		if !known {
			if r.ServiceAccount != "" {
				return Moves{}, notSupported(r.Alias, "its provider is shared by all Organizations")
			}
			continue
		}
		app, entry := contextAt(apps, b.path)
		if r.ServiceAccount == now {
			if entry != nil && previousOf(entry) != "" && settled(consumer, app, releases, b) {
				out.moves = append(out.moves, move{alias: b.alias, provider: app, account: now, from: b.path, to: b.path})
			}
			continue
		}
		if entry == nil {
			return Moves{}, notApplied(b.alias)
		}
		blueprint, _, _ := unstructured.NestedString(app.Object, "spec", "blueprintRef", "name")
		if err := r.CheckServiceAccount(blueprint); err != nil {
			return Moves{}, notSupported(r.Alias, err.Error())
		}
		if refusal := olderProvider(app, r.ServiceAccount); refusal != nil {
			return Moves{}, refusal
		}
		m := move{alias: b.alias, provider: app, account: r.ServiceAccount, from: b.path, previous: b.path,
			to: PendingPath(consumer.GetNamespace(), r.ServiceAccount, b.alias, r.Capability)}
		if previous := previousOf(entry); previous != "" {
			if back, ok := accountOf(previous); ok && back == r.ServiceAccount {
				m.to = previous
			} else if !settled(consumer, app, releases, b) {
				return Moves{}, &Refusal{Status: http.StatusConflict, Code: "binding-move-in-progress",
					Message: fmt.Sprintf("the binding %q still moves to another service account; wait until the Application runs on the new login in every region, then update it again", b.alias)}
			}
		}
		out.moves = append(out.moves, m)
	}
	return out, nil
}

// Consumer makes the changes in the consumer's file. It refuses a file whose binding is neither where the
// cluster has it nor already with the account asked for: Flux has not applied the last change.
func (m Moves) Consumer(file *unstructured.Unstructured) error {
	for _, mv := range m.moves {
		if mv.from == mv.to {
			continue
		}
		path, _, _ := unstructured.NestedString(file.Object, "spec", "parameters", "bindings", mv.alias, "path")
		if path == mv.from {
			if err := unstructured.SetNestedField(file.Object, mv.to, "spec", "parameters", "bindings", mv.alias, "path"); err != nil {
				return err
			}
		} else if account, ok := accountOf(path); !ok || account != mv.account {
			return notApplied(mv.alias)
		}
	}
	return nil
}

// Live are the Applications whose files Providers changes, as the cluster holds them (intent.Ready adopts one
// that has no file yet).
func (m Moves) Live() []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, mv := range m.moves {
		if !slices.Contains(out, mv.provider) {
			out = append(out, mv.provider)
		}
	}
	return out
}

// Providers are the changes in the files of the providers, one edit for each provider.
func (m Moves) Providers() []intent.ApplicationEdit {
	byProvider := map[string][]move{}
	for _, mv := range m.moves {
		name := mv.provider.GetName()
		byProvider[name] = append(byProvider[name], mv)
	}
	names := make([]string, 0, len(byProvider))
	for name := range byProvider {
		names = append(names, name)
	}
	sort.Strings(names)
	var edits []intent.ApplicationEdit
	for _, name := range names {
		moves := byProvider[name]
		edits = append(edits, intent.ApplicationEdit{Name: name, Mutate: func(file *unstructured.Unstructured) error {
			for _, mv := range moves {
				if err := mv.provide(file); err != nil {
					return err
				}
			}
			return nil
		}})
	}
	return edits
}

// provide makes the change in the provider's file.
func (mv move) provide(file *unstructured.Unstructured) error {
	parameters, _, err := unstructured.NestedMap(file.Object, "spec", "parameters")
	if err != nil {
		return err
	}
	for _, entry := range contextsIn(parameters) {
		held, _ := entry["binding"].(map[string]interface{})
		path, _ := held["path"].(string)
		if path != mv.from {
			// The same change is in the file already and Flux has not applied it.
			if account, ok := accountOf(path); ok && account == mv.account && held["previous"] == mv.from {
				return nil
			}
			continue
		}
		if mv.from != mv.to {
			if refusal := olderProvider(file, mv.account); refusal != nil {
				return refusal
			}
		}
		held["path"] = mv.to
		if mv.previous == "" {
			delete(held, "previous")
		} else {
			held["previous"] = mv.previous
		}
		consumer, _ := entry["consumer"].(map[string]interface{})
		if consumer == nil {
			return notApplied(mv.alias)
		}
		if mv.account == "" {
			delete(consumer, "serviceAccount")
		} else {
			consumer["serviceAccount"] = mv.account
		}
		return unstructured.SetNestedMap(file.Object, parameters, "spec", "parameters")
	}
	if mv.from == mv.to {
		return nil // the file went on; a later update ends that move
	}
	return notApplied(mv.alias)
}

// settled reports whether every pod of the consumer uses the binding b: the provider has applied its Context,
// and every HelmRelease of the consumer carries the path of b, is Ready at its own generation and waits for its
// pods. The Application's own Ready is not enough: its controller copies it from a HelmRelease that may not
// have applied the path yet. A region whose HelmRelease this cluster does not hold is not settled.
func settled(consumer, provider *unstructured.Unstructured, releases []unstructured.Unstructured, b bound) bool {
	regions, _, _ := unstructured.NestedSlice(consumer.Object, "spec", "regions")
	if !readyNow(consumer) || !readyNow(provider) || len(releases) == 0 || len(releases) < len(regions) {
		return false
	}
	for i := range releases {
		hr := &releases[i]
		path, _, _ := unstructured.NestedString(hr.Object, "spec", "values", "bindings", b.alias, "path")
		noWait, _, _ := unstructured.NestedBool(hr.Object, "spec", "upgrade", "disableWait")
		if path != b.path || noWait || !readyNow(hr) {
			return false
		}
	}
	return true
}

// readyNow reports Ready=True of the object's present generation.
func readyNow(o *unstructured.Unstructured) bool {
	observed, _, _ := unstructured.NestedInt64(o.Object, "status", "observedGeneration")
	if observed != o.GetGeneration() {
		return false
	}
	conditions, _, _ := unstructured.NestedSlice(o.Object, "status", "conditions")
	for _, c := range conditions {
		if m, _ := c.(map[string]interface{}); m["type"] == "Ready" {
			return m["status"] == "True"
		}
	}
	return false
}

// bound is a binding an Application has.
type bound struct{ alias, path string }

// bindingsOf are the bindings of an Application, sorted by alias. One whose provider is shared by all
// Organizations has no account (accountOf of its path is unknown) and is listed with the path "".
func bindingsOf(app *unstructured.Unstructured) []bound {
	held, _, _ := unstructured.NestedMap(app.Object, "spec", "parameters", "bindings")
	var out []bound
	for alias, v := range held {
		b, _ := v.(map[string]interface{})
		path, _ := b["path"].(string)
		if b["context"] != nil {
			path = ""
		}
		out = append(out, bound{alias, path})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].alias < out[j].alias })
	return out
}

// accountOf reads the service account in a binding path that pathStem made; "" is the shared one.
func accountOf(path string) (string, bool) {
	p := strings.Split(path, "/")
	switch {
	case len(p) == 6 && p[0] == "mounted" && p[1] == "data" && p[3] == "shared":
		return "", true
	case len(p) == 7 && p[0] == "mounted" && p[1] == "data" && p[3] == "sa" && p[4] != "":
		return p[4], true
	}
	return "", false
}

// contextAt finds the Application whose Context holds the binding path, and that Context.
func contextAt(apps []unstructured.Unstructured, path string) (*unstructured.Unstructured, map[string]interface{}) {
	if path == "" {
		return nil, nil
	}
	for i := range apps {
		parameters, _, _ := unstructured.NestedMap(apps[i].Object, "spec", "parameters")
		for _, entry := range contextsIn(parameters) {
			if held, _ := entry["binding"].(map[string]interface{}); held["path"] == path {
				return &apps[i], entry
			}
		}
	}
	return nil, nil
}

// contextsIn are the entries with a binding in the lists of an Application's parameters.
func contextsIn(parameters map[string]interface{}) []map[string]interface{} {
	var out []map[string]interface{}
	for _, v := range parameters {
		list, _ := v.([]interface{})
		for _, e := range list {
			if entry, _ := e.(map[string]interface{}); entry["binding"] != nil {
				out = append(out, entry)
			}
		}
	}
	return out
}

// previousOf is the path of the login a Context holds beside its own while its binding moves.
func previousOf(entry map[string]interface{}) string {
	held, _ := entry["binding"].(map[string]interface{})
	previous, _ := held["previous"].(string)
	return previous
}

func notSupported(alias, why string) *Refusal {
	return &Refusal{Status: http.StatusUnprocessableEntity, Code: "service-account-not-supported",
		Message: fmt.Sprintf("the binding %q cannot belong to one service account: %s", alias, why)}
}

// olderProvider refuses a binding for one service account on a provider whose installed version keeps none: its
// chart would refuse the Context, so the provider could take no further change. The shared binding needs nothing.
func olderProvider(app *unstructured.Unstructured, account string) *Refusal {
	version, _, _ := unstructured.NestedString(app.Object, "spec", "blueprintRef", "version")
	if account == "" || capability.KeepsAccountBindings(version) {
		return nil
	}
	return &Refusal{Status: http.StatusConflict, Code: "provider-update-required",
		Message: fmt.Sprintf("Application %q runs version %q, which cannot keep a binding for one service account; update %q first, then try again", app.GetName(), version, app.GetName())}
}

func notApplied(alias string) *Refusal {
	return &Refusal{Status: http.StatusConflict, Code: "binding-not-applied",
		Message: fmt.Sprintf("the last change of the binding %q is not applied yet; try again when the Application is ready", alias)}
}
