package intent

// NET-259 (ADR-0038 WF6): the web application firewall of one Gateway, one
// WebApplicationFirewall (compose.openova.io/v1alpha1, in the Gateway's
// namespace), is one file of the fleet repository OfferRepo at
// clusters/<fqdn>/intent/firewalls/<namespace>/<gateway>.yaml (contract C4, the
// Git layout), committed with the scope fleet-intent; the Kustomization
// sovereign-intent applies it and Crossplane composes it with the Composition
// waf-<implementation> the file names. This file holds the two writes of the
// firewall routes: set (add or change) and remove. Each is one commit. A
// change and a removal carry the blob of the committed file as precondition,
// never what the cluster runs: Flux may not have applied the last commit yet,
// and the next change is still based on it. Two kinds of object run without a
// file. The kit's own (ADR-0050, FirewallFrontLabel) is taken over: the first
// change writes the file from it. Any other was written by hand and is refused
// (ErrFirewallNotInGit).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/kube-openapi/pkg/validation/spec"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

const (
	// FirewallKind is the kind of a firewall object.
	FirewallKind = "WebApplicationFirewall"
	// FirewallAPIVersion is its apiVersion.
	FirewallAPIVersion = "compose.openova.io/v1alpha1"
	// gatewayKind is the cache's kind name of a Gateway.
	gatewayKind = "gateway"
	// firewallKind is the cache's kind name of a WebApplicationFirewall.
	firewallKind = "webapplicationfirewall"
	// firewallCompositionPrefix prefixes the implementation in the name of
	// the Composition a firewall file names: waf-coraza, waf-native.
	firewallCompositionPrefix = "waf-"
	// FirewallRuleSetVersion is the Core Rule Set version a new firewall
	// takes: the one the filter carries, waf.ruleSetVersions of
	// platform/crossplane-claims/chart/values.yaml (a test holds them equal).
	// A change keeps the version of the committed file.
	FirewallRuleSetVersion = "4.14.0"
	// firewallNameMax is metadata.name's maxLength in the definition.
	firewallNameMax = 20
	// FirewallFrontLabel marks the firewall that holds the public ports of its
	// Gateway: the kit's object (clusters/_template/sovereign-firewall/) and
	// the file made from it. Its value is "true" for the shared Gateway and the
	// Gateway's name for the console's own: the kit's Kustomization of each
	// Gateway selects its own object by it. The Gateway behind it listens on inner ports, so
	// without this listener nothing reaches it.
	FirewallFrontLabel = "catalyst.openova.io/gateway-front"
	// consoleGateway is the console's own Gateway. Where it listens on the
	// nodes, its public ports are 8443 and 8080.
	consoleGateway = "cilium-gateway-console"
	// firewallFrontImplementation is the one implementation that has a
	// listener of its own.
	firewallFrontImplementation = "coraza"
)

// firewallFields are the fields of spec a file takes over from the kit's
// object. spec.crossplane is Crossplane's own but for the Composition's name,
// and spec.organizationHosts the organization controller's: a file that named
// it would take it away from its writer.
var firewallFields = []string{"gatewayRef", "ruleSet", "failureMode", "requestBodyLimitKb", "hostOverrides", "exclusions"}

var (
	// ErrFirewallNotInGit: a WebApplicationFirewall of the Gateway runs and
	// has no file; it was written by hand and is not changed here. 409.
	ErrFirewallNotInGit = errors.New("intent: a WebApplicationFirewall of this Gateway runs and has no file in Git; it was written by hand, remove it there first")
	// ErrFirewallInFront: the change would take the listener away that holds
	// the public ports of the Gateway. 409.
	ErrFirewallInFront = errors.New("intent: this firewall holds the public ports of its Gateway, so it cannot be removed or changed to an implementation without a listener of its own; set its mode to detect to stop it from refusing requests, or give the ports back to the Gateway first")
	// ErrIfMatchRequired: a removal names no committed file blob. 428.
	ErrIfMatchRequired = errors.New("intent: removing a firewall needs If-Match with the blob of its committed file")
)

// FirewallChoice is what the sovereign-admin chooses for one Gateway.
type FirewallChoice struct {
	Implementation string `json:"implementation"`
	Mode           string `json:"mode"`
	Level          int64  `json:"level"`
}

// FirewallsDir is the folder of the firewall files of Sovereign fqdn.
func FirewallsDir(fqdn string) string {
	return "clusters/" + fqdn + "/intent/firewalls"
}

// FirewallPath is the file of the firewall of Gateway namespace/gateway.
func FirewallPath(fqdn, namespace, gateway string) string {
	return FirewallsDir(fqdn) + "/" + namespace + "/" + gateway + ".yaml"
}

// FirewallName is the object name of the firewall of gateway: the Gateway's
// own name when it fits the definition's 20 characters, else its first 11
// characters and 8 hexadecimal digits of its SHA-256.
func FirewallName(gateway string) string {
	if len(gateway) <= firewallNameMax {
		return gateway
	}
	sum := sha256.Sum256([]byte(gateway))
	return strings.TrimRight(gateway[:11], "-") + "-" + hex.EncodeToString(sum[:])[:8]
}

// FirewallChoiceOf reads the choice a firewall object holds.
func FirewallChoiceOf(obj *unstructured.Unstructured) FirewallChoice {
	if obj == nil {
		return FirewallChoice{}
	}
	ref, _, _ := unstructured.NestedString(obj.Object, "spec", "crossplane", "compositionRef", "name")
	mode, _, _ := unstructured.NestedString(obj.Object, "spec", "mode")
	return FirewallChoice{Implementation: strings.TrimPrefix(ref, firewallCompositionPrefix), Mode: mode, Level: firewallLevel(obj)}
}

// firewallLevel reads spec.level, an integer the cache holds as int64 and a
// parsed file as float64.
func firewallLevel(obj *unstructured.Unstructured) int64 {
	v, _, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "level")
	switch n := v.(type) {
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}

// CheckFirewall checks c against the definition of WebApplicationFirewall:
// implementation takes a value of status.implementation's enum, mode one of
// spec.mode's and level a value in spec.level's bounds. A refusal is a
// *SchemaError whose fields are the body's: implementation, mode, level.
func CheckFirewall(c FirewallChoice) error {
	all, err := loadSchemas()
	if err != nil {
		return err
	}
	s, ok := all["compose.openova.io/v1alpha1/"+FirewallKind]
	if !ok {
		return fmt.Errorf("%w: no schema is embedded for %s", ErrInvalid, FirewallKind)
	}
	var errs field.ErrorList
	errs = append(errs, checkEnum(field.NewPath("implementation"), c.Implementation, schemaAt(s, "status", "implementation"))...)
	errs = append(errs, checkEnum(field.NewPath("mode"), c.Mode, schemaAt(s, "spec", "mode"))...)
	if l := schemaAt(s, "spec", "level"); l == nil || l.Minimum == nil || l.Maximum == nil {
		errs = append(errs, field.InternalError(field.NewPath("level"), errors.New("the definition gives level no bounds")))
	} else if float64(c.Level) < *l.Minimum || float64(c.Level) > *l.Maximum {
		errs = append(errs, field.Invalid(field.NewPath("level"), c.Level, fmt.Sprintf("must be %.0f to %.0f", *l.Minimum, *l.Maximum)))
	}
	if len(errs) > 0 {
		return &SchemaError{Kind: FirewallKind, Errors: errs}
	}
	return nil
}

func schemaAt(s *spec.Schema, path ...string) *spec.Schema {
	for _, p := range path {
		next, ok := s.Properties[p]
		if !ok {
			return nil
		}
		s = &next
	}
	return s
}

func checkEnum(p *field.Path, v string, s *spec.Schema) field.ErrorList {
	if s == nil || len(s.Enum) == 0 {
		return field.ErrorList{field.InternalError(p, errors.New("the definition gives "+p.String()+" no values"))}
	}
	allowed := make([]string, 0, len(s.Enum))
	for _, e := range s.Enum {
		allowed = append(allowed, fmt.Sprint(e))
		if fmt.Sprint(e) == v {
			return nil
		}
	}
	if v == "" {
		return field.ErrorList{field.Required(p, "one of "+strings.Join(allowed, ", "))}
	}
	return field.ErrorList{field.NotSupported(p, v, allowed)}
}

// firewallNames refuses a namespace or a Gateway name that is not a DNS
// label: it would name no file, or one outside the folder.
func firewallNames(namespace, gateway string) error {
	var errs field.ErrorList
	if msgs := validation.IsDNS1123Label(namespace); len(msgs) > 0 {
		errs = append(errs, field.Invalid(field.NewPath("metadata", "namespace"), namespace, strings.Join(msgs, "; ")))
	}
	if msgs := validation.IsDNS1123Label(gateway); len(msgs) > 0 {
		errs = append(errs, field.Invalid(field.NewPath("spec", "gatewayRef", "name"), gateway, strings.Join(msgs, "; ")))
	}
	if len(errs) > 0 {
		return &SchemaError{Kind: FirewallKind, Name: gateway, Errors: errs}
	}
	return nil
}

func firewallSummary(verb, namespace, gateway string) string {
	s := verb + " firewall " + namespace + "/" + gateway
	if len(s) > 72 {
		s = s[:72]
	}
	return s
}

// CommittedFirewall reads the firewall file of Gateway namespace/gateway: the
// object and its blob SHA. No file is gitwrite.ErrNotFound.
func CommittedFirewall(ctx context.Context, d Deps, namespace, gateway string) (*unstructured.Unstructured, string, error) {
	if err := organizationDeps(d); err != nil {
		return nil, "", err
	}
	if err := firewallNames(namespace, gateway); err != nil {
		return nil, "", err
	}
	path := FirewallPath(d.FQDN, namespace, gateway)
	content, sha, err := d.Git.Read(ctx, gitwrite.FleetIntent(d.FQDN), OfferRepo, path)
	if err != nil {
		return nil, "", err
	}
	obj, ok := parseFile(content)
	if !ok {
		return nil, "", fmt.Errorf("intent: %s of %s/%s holds no object", path, OfferRepo.Owner, OfferRepo.Name)
	}
	return obj, sha, nil
}

// SetFirewall commits the firewall c of Gateway namespace/gateway. An ifMatch
// of "" or gitwrite.AbsentSHA adds it: a file of the Gateway is a
// *gitwrite.ConflictError, and a firewall written by hand that runs without a
// file is ErrFirewallNotInGit. Any other ifMatch changes the committed file whose blob
// it is, keeping every field the choice does not name (the rule set, the
// failure mode, the exclusions); a file of another blob, or none, is a
// *gitwrite.ConflictError. The first change of the kit's own object writes the
// file from what runs; an implementation without a listener is
// ErrFirewallInFront for a firewall that holds the public ports. A choice the
// definition does not allow is a *SchemaError and commits nothing. It waits up
// to SyncWait until the cache shows the change; a change Flux has not applied
// by then is committed, State StateCommitted.
func SetFirewall(ctx context.Context, d Deps, namespace, gateway string, c FirewallChoice, ifMatch string, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	if err := organizationDeps(d); err != nil {
		return Outcome{}, err
	}
	if err := firewallNames(namespace, gateway); err != nil {
		return Outcome{}, err
	}
	if err := CheckFirewall(c); err != nil {
		return Outcome{}, err
	}
	if ifMatch == "" {
		ifMatch = gitwrite.AbsentSHA
	}
	name := FirewallName(gateway)
	cur, sha, err := CommittedFirewall(ctx, d, namespace, gateway)
	switch {
	case errors.Is(err, gitwrite.ErrNotFound):
		live := d.Cache.Get(d.ClusterID, firewallKind, namespace, name)
		if writtenByHand(live) {
			return Outcome{}, fmt.Errorf("%w (WebApplicationFirewall %s/%s)", ErrFirewallNotInGit, namespace, name)
		}
		// A revision with no file is refused by the commit's own If-Match.
		cur = &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": FirewallAPIVersion,
			"kind":       FirewallKind,
			"spec": map[string]interface{}{
				"gatewayRef": map[string]interface{}{"name": gateway},
				"ruleSet":    map[string]interface{}{"version": FirewallRuleSetVersion},
			},
		}}
		cur.SetName(name)
		cur.SetNamespace(namespace)
		if inFront(live) {
			takeOver(cur, live)
		}
	case err != nil:
		return Outcome{}, err
	case ifMatch != sha:
		return Outcome{}, &gitwrite.ConflictError{Path: FirewallPath(d.FQDN, namespace, gateway), Want: ifMatch, Current: sha}
	}
	if inFront(cur) && c.Implementation != firewallFrontImplementation {
		return Outcome{}, fmt.Errorf("%w (WebApplicationFirewall %s/%s)", ErrFirewallInFront, namespace, name)
	}
	obj := cur.DeepCopy()
	if err := unstructured.SetNestedField(obj.Object, c.Mode, "spec", "mode"); err != nil {
		return Outcome{}, err
	}
	if err := unstructured.SetNestedField(obj.Object, c.Level, "spec", "level"); err != nil {
		return Outcome{}, err
	}
	if err := unstructured.SetNestedField(obj.Object, firewallCompositionPrefix+c.Implementation, "spec", "crossplane", "compositionRef", "name"); err != nil {
		return Outcome{}, err
	}
	verb := "Set"
	if ifMatch == gitwrite.AbsentSHA {
		verb = "Add"
	}
	pathOf := func(*unstructured.Unstructured) string { return FirewallPath(d.FQDN, namespace, gateway) }
	return Submit(ctx, d, gitwrite.FleetIntent(d.FQDN), OfferRepo, []*unstructured.Unstructured{obj}, nil, pathOf,
		firewallSummary(verb, namespace, gateway), author, via, ifMatch, nil)
}

// inFront: the firewall holds the public ports of its Gateway.
func inFront(o *unstructured.Unstructured) bool {
	return o != nil && o.GetLabels()[FirewallFrontLabel] != ""
}

// gatewayHoldsPublicPorts: every listener of the Gateway is on a public port, so
// nothing is lost with the firewall in front of it. A Gateway that is not known
// holds nothing.
func gatewayHoldsPublicPorts(d Deps, namespace, gateway string) bool {
	gw := d.Cache.Get(d.ClusterID, gatewayKind, namespace, gateway)
	if gw == nil {
		return false
	}
	listeners, _, err := unstructured.NestedSlice(gw.Object, "spec", "listeners")
	if err != nil || len(listeners) == 0 {
		return false
	}
	public := map[int64]bool{443: true, 80: true}
	if gateway == consoleGateway {
		public[8443], public[8080] = true, true
	}
	for _, l := range listeners {
		m, _ := l.(map[string]interface{})
		if port, _, err := unstructured.NestedInt64(m, "port"); err != nil || !public[port] {
			return false
		}
	}
	return true
}

// takeOver puts into file what the sovereign-admin would lose if the first
// change started from nothing: the settings of the running kit object live, and
// the mark that it holds the public ports. The kit's IfNotPresent annotation is
// left behind, because Flux would then never apply the file.
func takeOver(file, live *unstructured.Unstructured) {
	from, _, _ := unstructured.NestedMap(live.Object, "spec")
	spec := map[string]interface{}{}
	for _, f := range firewallFields {
		if v, ok := from[f]; ok {
			spec[f] = v
		}
	}
	file.Object["spec"] = spec
	file.SetLabels(map[string]string{FirewallFrontLabel: live.GetLabels()[FirewallFrontLabel]})
}

// writtenByHand: a firewall object that is not the kit's and lacks the marks
// every object of this writer carries (ManagedByLabel and a change id). An
// object that has them and no file is one a committed removal has not pruned
// yet.
func writtenByHand(o *unstructured.Unstructured) bool {
	return o != nil && !inFront(o) && (o.GetLabels()[ManagedByLabel] != ManagedByValue || o.GetAnnotations()[ChangeIDAnnotation] == "")
}

// DeleteFirewall deletes the firewall file of Gateway namespace/gateway whose
// blob is ifMatch; Flux prunes the object and Crossplane what it composed. A
// firewall written by hand that runs without a file is ErrFirewallNotInGit, one
// in front of a Gateway that does not hold its public ports itself is
// ErrFirewallInFront. No
// file and an ifMatch of "" or gitwrite.AbsentSHA commits nothing: applied, or
// committed while the cache still shows the object of an earlier removal; no
// file and another ifMatch is gitwrite.ErrNotFound. A file and no ifMatch is
// ErrIfMatchRequired; a file of another blob is a *gitwrite.ConflictError. It
// is applied once the cache shows the object gone or marked for deletion.
func DeleteFirewall(ctx context.Context, d Deps, namespace, gateway, ifMatch string, author gitwrite.Identity, via gitwrite.Via) (Outcome, error) {
	if err := organizationDeps(d); err != nil {
		return Outcome{}, err
	}
	if ifMatch == "" {
		ifMatch = gitwrite.AbsentSHA
	}
	name := FirewallName(gateway)
	cur, _, err := CommittedFirewall(ctx, d, namespace, gateway)
	switch {
	case errors.Is(err, gitwrite.ErrNotFound):
		live := d.Cache.Get(d.ClusterID, firewallKind, namespace, name)
		if writtenByHand(live) {
			return Outcome{}, fmt.Errorf("%w (WebApplicationFirewall %s/%s)", ErrFirewallNotInGit, namespace, name)
		}
		if inFront(live) && !gatewayHoldsPublicPorts(d, namespace, gateway) {
			return Outcome{}, fmt.Errorf("%w (WebApplicationFirewall %s/%s)", ErrFirewallInFront, namespace, name)
		}
		if ifMatch != gitwrite.AbsentSHA {
			return Outcome{}, err
		}
	case err != nil:
		return Outcome{}, err
	case ifMatch == gitwrite.AbsentSHA:
		return Outcome{}, ErrIfMatchRequired
	case inFront(cur) && !gatewayHoldsPublicPorts(d, namespace, gateway):
		return Outcome{}, fmt.Errorf("%w (WebApplicationFirewall %s/%s)", ErrFirewallInFront, namespace, name)
	default:
		name = cur.GetName()
	}
	// A file of another blob is refused by the commit's own If-Match.
	target := Target{APIVersion: FirewallAPIVersion, Kind: FirewallKind, Namespace: namespace, Name: name, Path: FirewallPath(d.FQDN, namespace, gateway)}
	d.Cache = deleting{d.Cache}
	return Submit(ctx, d, gitwrite.FleetIntent(d.FQDN), OfferRepo, nil, []Target{target}, nil,
		firewallSummary("Remove", namespace, gateway), author, via, ifMatch, nil)
}
