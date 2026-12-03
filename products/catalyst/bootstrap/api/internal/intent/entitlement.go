package intent

// Batch B2 (CTL-190): a decision of the billing area about an Organization
// (suspend, resume, overage-stop, overage-resume, plan-change) reaches the
// cluster as a commit of the Organization's file,
// clusters/<fqdn>/intent/organizations/<slug>.yaml of the fleet repository,
// never as a patch of the object. ApplyEntitlementDecision is the one
// committer: the six suspend and overage routes call it, and so will the
// consumer of the billing area's decision event.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

const (
	// DecisionIDAnnotation and DecisionSeqAnnotation record on the file of an
	// Organization the last decision applied to it and that decision's
	// sequence, a decimal integer.
	DecisionIDAnnotation  = "catalyst.openova.io/decision-id"
	DecisionSeqAnnotation = "catalyst.openova.io/decision-seq"
	// SuspendActorAnnotation and OverageStopActorAnnotation name who last
	// decided a suspension or an overage stop.
	SuspendActorAnnotation     = "orgs.openova.io/suspend-actor"
	OverageStopActorAnnotation = "orgs.openova.io/overage-stop-actor"
	// DecisionTrailer is the commit trailer that carries the decision's identifier.
	DecisionTrailer = "Decision-Id"
	// maxReason is the most characters the schema keeps of a reason.
	maxReason = 512
)

// The decisions an entitlement decision may carry.
const (
	DecisionSuspend       = "suspend"
	DecisionResume        = "resume"
	DecisionOverageStop   = "overage-stop"
	DecisionOverageResume = "overage-resume"
	DecisionPlanChange    = "plan-change"
)

// ErrDecision is wrapped by every refusal of a malformed Decision. Nothing
// was committed.
var ErrDecision = errors.New("intent: invalid entitlement decision")

// decisionIDRE: a decision identifier is one line of visible ASCII, since it
// is a commit trailer and an annotation value.
var decisionIDRE = regexp.MustCompile(`^[!-~]{1,253}$`)

// Decision is one entitlement decision about an Organization.
type Decision struct {
	DecisionID   string     // unique, and stable across a redelivery
	Sequence     int64      // above zero; rises with each decision for the same Organization
	Organization string     // the slug
	Decision     string     // one of the Decision constants
	Reason       string     // free text; the first 512 characters are kept
	Until        *time.Time // when an overage stop lapses; required for overage-stop
	PlanSlug     string     // the new plan; required for plan-change
	// Actor is who decided, written into the actor annotation of a suspend,
	// resume, overage-stop or overage-resume; "" leaves the annotation as it is.
	Actor  string
	Author gitwrite.Identity // the person of the commit; the zero value is the robot
	Via    gitwrite.Via      // "" is gitwrite.ViaEvent
}

// check refuses a Decision that names no change or misses a field its
// decision needs.
func (dec Decision) check() error {
	switch {
	case !decisionIDRE.MatchString(dec.DecisionID):
		return fmt.Errorf("%w: decisionId %q is not 1 to 253 visible ASCII characters", ErrDecision, dec.DecisionID)
	case dec.Sequence <= 0:
		return fmt.Errorf("%w: sequence %d is not above zero", ErrDecision, dec.Sequence)
	case !orgSlugRE.MatchString(dec.Organization):
		return fmt.Errorf("%w: organization %q is not a slug", ErrDecision, dec.Organization)
	case dec.Decision == DecisionOverageStop && dec.Until == nil:
		return fmt.Errorf("%w: overage-stop needs until", ErrDecision)
	case dec.Decision == DecisionPlanChange && dec.PlanSlug == "":
		return fmt.Errorf("%w: plan-change needs planSlug", ErrDecision)
	}
	switch dec.Decision {
	case DecisionSuspend, DecisionResume, DecisionOverageStop, DecisionOverageResume, DecisionPlanChange:
		return nil
	}
	return fmt.Errorf("%w: decision %q is not suspend, resume, overage-stop, overage-resume or plan-change", ErrDecision, dec.Decision)
}

// orgSlugRE is a name an Organization file may have: a DNS label.
var orgSlugRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// apply sets the fields of the decision on obj, the Organization's file, and
// the decision's annotations.
func (dec Decision) apply(obj *unstructured.Unstructured) {
	spec, ok := obj.Object["spec"].(map[string]interface{})
	if !ok {
		spec = map[string]interface{}{}
		obj.Object["spec"] = spec
	}
	reason := strings.TrimSpace(dec.Reason)
	if len([]rune(reason)) > maxReason {
		reason = string([]rune(reason)[:maxReason])
	}
	set := func(key, value string) {
		if value == "" {
			delete(spec, key)
			return
		}
		spec[key] = value
	}
	actor := SuspendActorAnnotation
	switch dec.Decision {
	case DecisionSuspend:
		spec["suspended"] = true
		set("suspendReason", reason)
	case DecisionResume:
		spec["suspended"] = false
		delete(spec, "suspendReason")
	case DecisionOverageStop:
		spec["overageStoppedUntil"] = dec.Until.UTC().Format(time.RFC3339)
		set("overageStopReason", reason)
		actor = OverageStopActorAnnotation
	case DecisionOverageResume:
		delete(spec, "overageStoppedUntil")
		delete(spec, "overageStopReason")
		actor = OverageStopActorAnnotation
	case DecisionPlanChange:
		spec["planSlug"] = dec.PlanSlug
		actor = ""
	}
	ann := obj.GetAnnotations()
	if ann == nil {
		ann = map[string]string{}
	}
	ann[DecisionIDAnnotation], ann[DecisionSeqAnnotation] = dec.DecisionID, strconv.FormatInt(dec.Sequence, 10)
	if a := strings.TrimSpace(dec.Actor); a != "" && actor != "" {
		ann[actor] = a
	}
	obj.SetAnnotations(ann)
}

// ApplyEntitlementDecision commits dec to the file of its Organization, with
// the trailer Decision-Id and Via dec.Via (gitwrite.ViaEvent when empty), and
// waits up to SyncWait until the cache shows the change, as Submit does. A
// decision whose sequence is not above the file's decision-seq annotation
// commits nothing and returns Noop: so a redelivered or an older decision
// never undoes a newer one. A conflict is retried up to three times on the
// file read again. A live Organization without a file is adopted first and
// awaited (not applied within SyncWait is ErrNotReady); no file and no live
// Organization is gitwrite.ErrNotFound. A malformed dec is ErrDecision.
func ApplyEntitlementDecision(ctx context.Context, d Deps, dec Decision) (Outcome, error) {
	if err := organizationDeps(d); err != nil {
		return Outcome{}, err
	}
	if err := dec.check(); err != nil {
		return Outcome{}, err
	}
	via := dec.Via
	if via == "" {
		via = gitwrite.ViaEvent
	}
	slug := dec.Organization
	scope, path := gitwrite.FleetIntent(d.FQDN), OrganizationPath(d.FQDN, slug)
	adopted := false
	for try := 0; ; try++ {
		content, sha, err := d.Git.Read(ctx, scope, OfferRepo, path)
		if errors.Is(err, gitwrite.ErrNotFound) && !adopted {
			adopted = true
			if live := d.Cache.Get(d.ClusterID, "organization", "", slug); live != nil && live.GetDeletionTimestamp() == nil {
				if _, aerr := adoptOrganizations(ctx, d, []*unstructured.Unstructured{live}, true); aerr != nil {
					return Outcome{}, aerr
				}
				content, sha, err = d.Git.Read(ctx, scope, OfferRepo, path)
			}
		}
		if err != nil {
			return Outcome{}, fmt.Errorf("intent: Organization %s: %w", slug, err)
		}
		obj, ok := parseFile(content)
		if !ok {
			return Outcome{}, fmt.Errorf("intent: %s of %s/%s holds no object", path, OfferRepo.Owner, OfferRepo.Name)
		}
		if seq := obj.GetAnnotations()[DecisionSeqAnnotation]; seq != "" {
			seen, perr := strconv.ParseInt(seq, 10, 64)
			if perr != nil {
				return Outcome{}, fmt.Errorf("intent: %s carries %s %q, which is not an integer", path, DecisionSeqAnnotation, seq)
			}
			if seen >= dec.Sequence {
				return stale(d, obj, path, sha), nil
			}
		}
		dec.apply(obj)
		out, err := Submit(ctx, d, scope, OfferRepo, []*unstructured.Unstructured{obj}, nil, organizationPathOf(d.FQDN),
			organizationSummary("Apply "+dec.Decision+" to", slug), dec.Author, via, sha, map[string]string{DecisionTrailer: dec.DecisionID})
		if gitwrite.IsConflict(err) && try < updateRetries {
			continue
		}
		return out, err
	}
}

// stale is the Outcome of a decision whose sequence the file has passed:
// nothing is committed, Commit is empty, and the change is that of the file,
// applied when the cache shows the Organization carrying it.
func stale(d Deps, obj *unstructured.Unstructured, path, sha string) Outcome {
	id := obj.GetAnnotations()[ChangeIDAnnotation]
	out := Outcome{ChangeID: id, Noop: true, ETag: sha,
		Targets: []Target{{APIVersion: obj.GetAPIVersion(), Kind: obj.GetKind(), Name: obj.GetName(), Path: path, Op: gitwrite.OpUpsert}}}
	out.Applied = allDone(d, []waitTarget{{kind: "organization", name: obj.GetName(), wantID: id}})
	return withState(out)
}
