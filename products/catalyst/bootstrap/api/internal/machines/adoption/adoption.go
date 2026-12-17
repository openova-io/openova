// Package adoption brings a machine the inventory found in a cloud account,
// and that no Application declares, under the platform's management.
//
// Adoption runs in two steps. The first commits an Application of a Blueprint
// that declares the adoption values, whose values equal the machine's observed
// shape and carry adoptCloudId, the machine's identifier in its cloud: the
// composed Workspace imports the server and only observes it while
// adoptObserveOnly is true. The second, the promotion, commits
// adoptObserveOnly false; it is allowed only when the Workspace's last plan
// had zero changes, so that the Application describes the server exactly and
// taking over changes nothing. Neither step writes the Machine or any other
// cluster object: both commit to the Organization's intent.
package adoption

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	bpv1 "github.com/openova-io/openova/core/controllers/pkg/apis/blueprint/v1alpha1"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
)

const (
	// ParamCloudID and ParamObserveOnly are the adoption values a Blueprint
	// must declare in its configSchema to adopt a machine.
	ParamCloudID     = "adoptCloudId"
	ParamObserveOnly = "adoptObserveOnly"
	// AnnotationLastPlan is the annotation of the composed Workspace that
	// records its last plan as "add=N change=N destroy=N".
	AnnotationLastPlan = "machines.openova.io/last-plan"

	applicationAPIVersion = "apps.openova.io/v1"
	managedBy             = "catalyst-api"
)

var (
	// ErrInvalid: the request or the machine cannot make an Application.
	ErrInvalid = errors.New("adoption: invalid")
	// ErrNotAdoption: the Application does not adopt the machine.
	ErrNotAdoption = errors.New("adoption: the Application adopts no such machine")
	// ErrPlanUnknown: the Workspace records no plan, or one that cannot be read.
	ErrPlanUnknown = errors.New("adoption: the Workspace records no readable last plan")
	// ErrPlanHasChanges: the Workspace's last plan changes the server.
	ErrPlanHasChanges = errors.New("adoption: the Workspace's last plan has changes")
)

// Request is the body of the adopt route. The machine's shape comes from its
// inventory record; what the inventory cannot observe comes from here.
type Request struct {
	// Organization is the Organization's namespace, where the Application lives.
	Organization string `json:"organization"`
	// Environment and Region place the Application.
	Environment string `json:"environment"`
	Region      string `json:"region"`
	// Image is the catalogue name of the machine's image: a server reports no
	// image the catalogue can resolve.
	Image string `json:"image"`
	// Blueprint and BlueprintVersion name the Blueprint to declare; Adopts
	// checks that it declares the adoption values.
	Blueprint        string `json:"blueprint"`
	BlueprintVersion string `json:"blueprintVersion"`
	// Name is the Application's name; the machine's name when empty.
	Name string `json:"name,omitempty"`
}

// Validate returns what keeps the request from naming an Application.
func (r Request) Validate() error {
	for field, v := range map[string]string{"organization": r.Organization, "environment": r.Environment, "region": r.Region, "blueprint": r.Blueprint} {
		if errs := validation.IsDNS1123Label(v); len(errs) > 0 {
			return fmt.Errorf("%w: %s %q: %s", ErrInvalid, field, v, strings.Join(errs, "; "))
		}
	}
	if r.Name != "" {
		if errs := validation.IsDNS1123Label(r.Name); len(errs) > 0 {
			return fmt.Errorf("%w: name %q: %s", ErrInvalid, r.Name, strings.Join(errs, "; "))
		}
	}
	if r.Image == "" || r.BlueprintVersion == "" {
		return fmt.Errorf("%w: image and blueprintVersion are required", ErrInvalid)
	}
	return nil
}

// Adopts returns nil when the cached Blueprint named blueprint declares both
// adoption values in its configSchema. The writer reads the declaration, never
// the Blueprint's name: a Blueprint that does not declare adoptCloudId would
// make a second server instead of adopting the first.
func Adopts(d intent.Deps, blueprint string) error {
	if d.Cache == nil {
		return fmt.Errorf("%w: no cache to read Blueprint %q from", ErrInvalid, blueprint)
	}
	bp := d.Cache.Get(d.ClusterID, "blueprint", "", blueprint)
	if bp == nil {
		return fmt.Errorf("%w: Blueprint %q is not in the catalog", ErrInvalid, blueprint)
	}
	for _, p := range []string{ParamCloudID, ParamObserveOnly} {
		if _, ok, _ := unstructured.NestedMap(bp.Object, "spec", "configSchema", "properties", p); !ok {
			return fmt.Errorf("%w: Blueprint %q declares no %s", ErrInvalid, blueprint, p)
		}
	}
	return nil
}

// Adopted returns nil when the cached Application name of Organization org
// holds adoptCloudId cloudID, and ErrNotAdoption otherwise.
func Adopted(d intent.Deps, org, name, cloudID string) error {
	if d.Cache == nil || cloudID == "" {
		return fmt.Errorf("%w: %s/%s", ErrNotAdoption, org, name)
	}
	app := d.Cache.Get(d.ClusterID, "application", org, name)
	if app == nil {
		return fmt.Errorf("%w: no Application %s/%s", ErrNotAdoption, org, name)
	}
	if id, _, _ := unstructured.NestedString(app.Object, "spec", "parameters", ParamCloudID); id != cloudID {
		return fmt.Errorf("%w: Application %s/%s holds %s %q, not %q", ErrNotAdoption, org, name, ParamCloudID, id, cloudID)
	}
	return nil
}

// Application returns the Application that adopts machine m: its values are
// the machine's observed shape, the image of the request, adoptCloudId the
// machine's identifier in its cloud and adoptObserveOnly true.
func Application(m *v1alpha1.Machine, req Request) (*unstructured.Unstructured, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if m.Spec.ExternalID == "" {
		return nil, fmt.Errorf("%w: Machine %s/%s has no externalId", ErrInvalid, m.Namespace, m.Name)
	}
	if m.Status.Shape == nil || m.Status.Shape.Flavor == "" {
		return nil, fmt.Errorf("%w: Machine %s/%s reports no flavor", ErrInvalid, m.Namespace, m.Name)
	}
	name := req.Name
	if name == "" {
		name = m.Name
	}
	if errs := validation.IsDNS1123Label(name); len(errs) > 0 {
		return nil, fmt.Errorf("%w: Application name %q: %s", ErrInvalid, name, strings.Join(errs, "; "))
	}
	params := map[string]interface{}{
		"flavor":             m.Status.Shape.Flavor,
		"image":              req.Image,
		"deletionProtection": true,
		ParamCloudID:         m.Spec.ExternalID,
		ParamObserveOnly:     true,
	}
	switch m.Status.PowerState {
	case "Running", "Stopped":
		params["powerState"] = m.Status.PowerState
	}
	if ip := net.ParseIP(m.Status.PrimaryAddress); ip != nil && ip.To4() != nil {
		params["privateAddress"] = m.Status.PrimaryAddress
	}
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": applicationAPIVersion,
		"kind":       "Application",
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": req.Organization,
			"labels": map[string]interface{}{
				"catalyst.openova.io/managed-by":        managedBy,
				"catalyst.openova.io/organization":      req.Organization,
				"catalyst.openova.io/environment":       req.Environment,
				"catalyst.openova.io/blueprint":         req.Blueprint,
				"catalyst.openova.io/blueprint-version": req.BlueprintVersion,
			},
		},
		"spec": map[string]interface{}{
			"environmentRef":  req.Environment,
			"blueprintRef":    map[string]interface{}{"name": req.Blueprint, "version": req.BlueprintVersion},
			"placement":       bpv1.ApplicationPlacement{Mode: "singleton"}.Canonical(),
			"regions":         []interface{}{req.Region},
			"organizationRef": req.Organization,
			"parameters":      params,
		},
	}}
	return obj, nil
}

// CommitApplication commits the adopting Application obj into the intent of
// Organization org (its namespace) as actor; the Outcome is what intent
// answers for a commit.
func CommitApplication(ctx context.Context, d intent.Deps, org string, obj *unstructured.Unstructured, actor string) (intent.Outcome, error) {
	return intent.CreateApplications(ctx, d, org, []*unstructured.Unstructured{obj}, intent.Author(actor), gitwrite.ViaAPI)
}

// Promote commits adoptObserveOnly false into Application name of
// Organization org, which must hold adoptCloudId cloudID in the intent. The
// caller checks the Workspace's last plan first.
func Promote(ctx context.Context, d intent.Deps, org, name, cloudID, actor string) (intent.Outcome, error) {
	return intent.UpdateApplication(ctx, d, org, name, "", PromoteValues(cloudID), intent.Author(actor), gitwrite.ViaAPI)
}

// PromoteValues returns the edit that sets adoptObserveOnly false in an
// Application that adopts the machine cloudID, and refuses any other.
func PromoteValues(cloudID string) func(*unstructured.Unstructured) error {
	return func(obj *unstructured.Unstructured) error {
		id, _, _ := unstructured.NestedString(obj.Object, "spec", "parameters", ParamCloudID)
		if id == "" || id != cloudID {
			return fmt.Errorf("%w: %s holds %s %q, not %q", ErrNotAdoption, obj.GetName(), ParamCloudID, id, cloudID)
		}
		return unstructured.SetNestedField(obj.Object, false, "spec", "parameters", ParamObserveOnly)
	}
}

// ParsePlan reads a plan record "add=N change=N destroy=N". Each count must
// appear once; anything else is ErrPlanUnknown.
func ParsePlan(s string) (add, change, destroy int, err error) {
	seen := map[string]int{}
	for _, f := range strings.Fields(s) {
		k, v, ok := strings.Cut(f, "=")
		n, convErr := strconv.Atoi(v)
		if !ok || convErr != nil || n < 0 {
			return 0, 0, 0, fmt.Errorf("%w: %q", ErrPlanUnknown, s)
		}
		if _, dup := seen[k]; dup {
			return 0, 0, 0, fmt.Errorf("%w: %q", ErrPlanUnknown, s)
		}
		seen[k] = n
	}
	if len(seen) != 3 {
		return 0, 0, 0, fmt.Errorf("%w: %q", ErrPlanUnknown, s)
	}
	for _, k := range []string{"add", "change", "destroy"} {
		if _, ok := seen[k]; !ok {
			return 0, 0, 0, fmt.Errorf("%w: %q", ErrPlanUnknown, s)
		}
	}
	return seen["add"], seen["change"], seen["destroy"], nil
}

// ZeroChange returns nil when the Workspace ws records a last plan with zero
// changes. An absent Workspace, an absent record or one that cannot be read
// refuses, like a plan with changes.
func ZeroChange(ws *unstructured.Unstructured) error {
	if ws == nil {
		return fmt.Errorf("%w: no Workspace", ErrPlanUnknown)
	}
	add, change, destroy, err := ParsePlan(ws.GetAnnotations()[AnnotationLastPlan])
	if err != nil {
		return err
	}
	if add+change+destroy != 0 {
		return fmt.Errorf("%w: add=%d change=%d destroy=%d", ErrPlanHasChanges, add, change, destroy)
	}
	return nil
}
