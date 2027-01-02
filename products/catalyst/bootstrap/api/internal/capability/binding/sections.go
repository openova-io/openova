package binding

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// The install route's part of the shared implementations: the element of a consumer's backing list that a shared
// implementation serves (Attach), and the Organization's section of that implementation's Contexts in every
// region's folder of the fleet repository, written after the commit of the Organization's repository
// (WriteSections). The route keeps only the calls.

// ModeShared is the mode Attach answers for an element a shared implementation serves: the consumer's binding
// holds its Context, no Application of its own is created and the consumer has no dependsOn.
const ModeShared = "shared"

// ChartVersion answers the catalogue's chart version of blueprint; an error or an empty version is a failure.
type ChartVersion func(ctx context.Context, blueprint string) (string, error)

// VersionOf is the ChartVersion of a catalogue whose entry of a Blueprint meta reads, without a caller's session.
func VersionOf[M any](meta func(ctx context.Context, blueprint, session string) (*M, error), version func(*M) string) ChartVersion {
	return func(ctx context.Context, blueprint string) (string, error) {
		m, err := meta(ctx, blueprint, "")
		if m == nil {
			return "", err
		}
		return version(m), err
	}
}

// Attach adds the binding of one resolved element of the backing list to bindings, after the chart's own rules
// (CheckBeforeCommit): one render serves every Context of a shared section, so a Context its chart refuses would
// stop the others. An implementation with one shared Application per region in a fixed namespace takes the
// Context in the binding (AddShared) and answers ModeShared: the bootstrap-kit slot or the module owns that
// Application, so a reuse may name only it. Any other element is added as before and keeps mode.
func Attach(bindings map[string]interface{}, r *Resolved, implementation, consumerNS string, entry map[string]interface{}, mode, instance string) (string, *Refusal) {
	if err := CheckBeforeCommit(r, implementation, consumerNS, entry); err != nil {
		return "", &Refusal{Status: http.StatusUnprocessableEntity, Code: "context-refused-by-chart",
			Message: fmt.Sprintf("the chart of %s refuses this Context: %v", implementation, err)}
	}
	if r == nil || !r.Placement.Shared() {
		Add(bindings, r, consumerNS)
		return mode, nil
	}
	if mode == "reuse" && instance != "" && instance != r.Placement.SharedInstance {
		return "", &Refusal{Status: http.StatusConflict, Code: "backing-shared-instance",
			Message: fmt.Sprintf("%s has one shared Application per region, %s; %q is not it", implementation, r.Placement.SharedInstance, instance)}
	}
	AddShared(bindings, r, consumerNS, entry)
	return ModeShared, nil
}

// WriteSections writes, after the commit of the Organization's repository, that Organization's section of the
// Contexts of every shared implementation of placements into every region's folder of the fleet repository
// (Project), rebuilt from the Organization's Application files. A failure answers 503
// shared-section-not-written: the consumer's file is committed and the next call of the route writes the
// section, which the catalogue's read route shows as not in place until then. change is the commit of the
// Organization's repository, empty for a repeated call.
func WriteSections(ctx context.Context, d intent.Deps, org string, placements []capability.Placement, version ChartVersion, change string, author gitwrite.Identity) *Refusal {
	if len(placements) == 0 {
		return nil
	}
	notWritten := func(err error) *Refusal {
		committed := "the Organization's file is committed"
		if change != "" {
			committed += " (change " + change + ")"
		}
		return &Refusal{Status: http.StatusServiceUnavailable, Code: "shared-section-not-written",
			Message: fmt.Sprintf("%s; the section of its shared Contexts is not written to the regions' folders: %v; the next call of this route writes it", committed, err)}
	}
	versions := map[string]string{}
	for _, p := range placements {
		if !p.InstanceInModule {
			continue
		}
		v, err := version(ctx, p.Blueprint)
		if v = strings.TrimSpace(v); err == nil && v == "" {
			err = errors.New("the catalogue names none")
		}
		if err != nil {
			return notWritten(fmt.Errorf("the chart version of %s: %w", p.Blueprint, err))
		}
		versions[p.Blueprint] = v
	}
	if _, err := Project(ctx, d.Git, d.FQDN, org, placements, versions, OrgReader(d, org, nil), author); err != nil {
		var full *FullError
		if errors.Is(err, ErrOrganizationGone) {
			return orgGone(org)
		}
		if errors.As(err, &full) {
			return &Refusal{Status: http.StatusConflict, Code: SharedInstanceFull,
				Message: fmt.Sprintf("the Organization's file is committed but its shared instance has no room for it, so the Context is not placed and is shown as refused: %v", full)}
		}
		return notWritten(err)
	}
	return nil
}

// orgGone is the route's refusal of a deleted Organization (422 organization-not-found): a create that finds the
// Organization not alive before its commit writes nothing; one whose Organization is deleted after its commit has
// its section removed by the projection.
func orgGone(org string) *Refusal {
	return &Refusal{Status: http.StatusUnprocessableEntity, Code: "organization-not-found",
		Message: fmt.Sprintf("Organization %q does not exist on this Sovereign", org)}
}

// SharedInstanceFull is the code of a Context its shared instance has no room for (the chart's maxContexts).
const SharedInstanceFull = "shared-instance-full"

// SharedContextRefused is the code of an add whose own Context the projection would leave out (Trusted), such as a
// second Application of the Organization under an alias that another one's binding holds.
const SharedContextRefused = "shared-context-refused"

// ApplicationNotWritten is the code of an add whose first commit (the record and the mark) the Organization's
// repository did not take: 503 with the repository's reason; nothing is written.
const ApplicationNotWritten = "application-not-written"

// CheckAdd is the check before an add, on the mark the commit will be conditional on: the projection itself, run
// dry (DryProject, the function WriteSectionsOf writes with). It builds the document each region would hold after
// the add, apps (the Organization's Applications, read after mark) plus added, the consumer first and then the
// providers made with it, as a commit on mark writes them
// (Mark.AsCommitted), and answers what the write would answer: 409 shared-instance-full when a Context would be
// left out, 409 shared-context-refused when the projection does not take a Context of added (Trusted; no
// writer would ever make its binding, and the consumer would wait for it without end), 422 context-refused-by-chart
// when the chart refuses the document, 503 when the documents cannot be read. A refusal writes nothing. Add
// commits on exactly mark, so an add of this Organization after the read fails the commit's condition and the add starts again from the read; the one case the dry run cannot hold is a
// commit by ANOTHER Organization to the shared document between the dry run and the second commit: the record is
// committed, Project leaves the Context out and the route answers 409 shared-instance-full ("the Organization's
// file is committed"). idx nil is the index the binary embeds.
func CheckAdd(ctx context.Context, d intent.Deps, idx capability.Index, org string, mark *intent.Mark, apps []*unstructured.Unstructured, added ...*unstructured.Unstructured) *Refusal {
	placements, err := SharedPlacements(idx, added)
	if err != nil {
		return &Refusal{Status: http.StatusInternalServerError, Code: "capability-index-invalid", Message: err.Error()}
	}
	if len(placements) == 0 {
		return nil
	}
	notRead := func(err error) *Refusal {
		return &Refusal{Status: http.StatusServiceUnavailable, Code: "shared-section-not-written",
			Message: fmt.Sprintf("the Contexts of the shared releases cannot be read: %v; nothing is written; repeat the call", err)}
	}
	// The record as the commit writes it: its pending binding path takes the epoch the commit gives it (Trusted
	// drops a pending path, so the record about to be written would be missing from the document).
	var after []*unstructured.Unstructured
	isNew := map[string]bool{}
	for i, o := range added {
		// The commit keeps a provider that has its file already (CreateApplicationsAt).
		if i > 0 && slices.ContainsFunc(apps, func(a *unstructured.Unstructured) bool { return a.GetName() == o.GetName() }) {
			continue
		}
		after, isNew[o.GetName()] = append(after, mark.AsCommitted(o)), true
	}
	for _, a := range apps {
		if !isNew[a.GetName()] { // the record the commit replaces
			after = append(after, a)
		}
	}
	_, left, refused, err := DryProject(ctx, d.Git, d.FQDN, org, placements, after)
	switch {
	case errors.Is(err, errNotRendered):
		return &Refusal{Status: http.StatusUnprocessableEntity, Code: "context-refused-by-chart",
			Message: fmt.Sprintf("%v; nothing is written", err)}
	case err != nil:
		return notRead(err)
	case len(left) > 0:
		return &Refusal{Status: http.StatusConflict, Code: SharedInstanceFull,
			Message: fmt.Sprintf("the shared release has no room for this add, so this Context is not added and nothing is written: %v", &FullError{Left: left})}
	}
	for _, f := range refused {
		if isNew[f.Application] {
			return &Refusal{Status: http.StatusConflict, Code: SharedContextRefused,
				Message: fmt.Sprintf("the binding %s of %s on the shared %s would never be made, so nothing is written: %s", f.Alias, f.Application, f.Implementation, f.Reason)}
		}
	}
	return nil
}

// AddPasses is how many times AddConsumer starts again from the read of the mark before it answers 503.
const AddPasses = 3

// AddConsumer is the write of the install route for objs (the consumer first), after admission. Each pass reads the
// Organization's mark once, checks the add on it (CheckAdd) and commits the record and the mark conditional on
// exactly that mark (intent.CreateApplicationsAt); a commit whose condition fails writes nothing and the next
// pass starts again from the read; after AddPasses passes it answers 503 applications-changed. Then it writes
// the sections (WriteSectionsOf). A committed record of the consumer's name that binds the same Blueprint with
// the same bindings and every other field the same (SameAdd: the whole record) is the same request again: its
// sections are written or confirmed (RewriteSections) and it answers as the first call would (intent.Present); a
// record of the name with any other field is 409 name-collision that points at the update route, and taken (a live
// Application of the name with no record, or a file at the record's path that the next read does not show) is 409
// name-collision. A refusal is a *Refusal.
func AddConsumer(ctx context.Context, deps intent.DepsFunc, d intent.Deps, idx capability.Index, org string, objs []*unstructured.Unstructured, edits []intent.ApplicationEdit, taken bool, version ChartVersion, author gitwrite.Identity, via gitwrite.Via) (intent.Outcome, error) {
	consumer := objs[0]
	collision := &Refusal{Status: http.StatusConflict, Code: "name-collision", Message: fmt.Sprintf("Application %q already exists in Org %s", consumer.GetName(), org)}
	for try := 0; try < AddPasses; try++ {
		mark, err := intent.ReadMark(ctx, d, org)
		if err != nil {
			return intent.Outcome{}, err
		}
		apps, err := intent.Applications(ctx, d, org)
		if err != nil {
			return intent.Outcome{}, err
		}
		// A create that binds a shared implementation finds its Organization alive after the read of its mark, or
		// writes nothing: a deletion that ran before this read leaves no record behind it.
		if shared, _ := SharedPlacements(idx, objs); len(shared) > 0 {
			st, err := OrgReader(d, org, nil)(ctx)
			if err != nil {
				return intent.Outcome{}, err
			}
			if !st.Alive {
				return intent.Outcome{}, orgGone(org)
			}
		}
		for _, a := range apps {
			if a.GetName() != consumer.GetName() {
				continue
			}
			// A file of another Organization of the name is no earlier request of this one.
			if intent.OrganizationID(a) != mark.OrganizationID() || !SameAdd(d, a, consumer) {
				return intent.Outcome{}, otherSettings(consumer.GetName(), org)
			}
			if r := RewriteSections(ctx, deps, idx, org, version, author); r != nil {
				return intent.Outcome{}, r
			}
			return intent.Present(d, org, consumer), nil
		}
		if taken {
			return intent.Outcome{}, collision
		}
		if r := CheckAdd(ctx, d, idx, org, mark, apps, objs...); r != nil {
			return intent.Outcome{}, r
		}
		o, err := intent.CreateApplicationsAt(ctx, d, mark, objs, author, via, edits...)
		var conflict *gitwrite.ConflictError
		switch {
		case errors.Is(err, intent.ErrMarkMoved):
			continue // nothing is written: read the mark again
		case errors.As(err, &conflict): // a file at the record's path: the next read tells the same add from a collision
			taken = true
			continue
		case errors.Is(err, intent.ErrExists):
			return intent.Outcome{}, collision
		case err != nil:
			if status, _ := intent.Refusal(err); status != http.StatusInternalServerError && !errors.Is(err, gitwrite.ErrUnavailable) {
				return o, err // a refusal with its own code (the schema, a binding path taken, intent not ready)
			}
			// the commit itself failed (the repository unreachable or refusing): a 503 with its reason, not a 500
			return o, &Refusal{Status: http.StatusServiceUnavailable, Code: ApplicationNotWritten,
				Message: "the Organization's repository did not take the commit of the Application, nothing is written; the same request again adds it: " + err.Error()}
		}
		if r := WriteSectionsOf(ctx, d, idx, org, objs, version, o.ChangeID, author); r != nil {
			return o, r
		}
		return o, nil
	}
	return intent.Outcome{}, &Refusal{Status: http.StatusServiceUnavailable, Code: "applications-changed",
		Message: "the Organization's Applications changed while this one was added; try again"}
}

// SameAdd is whether the committed record a is what an add of consumer writes, the whole record: the record the
// add would write, its pending binding paths given the epochs a holds, compared with a in the canonical form a
// commit writes (intent.SameRecord). Any other field that differs (the values, the isolation level, the
// Blueprint's version, one binding) is another request.
func SameAdd(d intent.Deps, a, consumer *unstructured.Unstructured) bool {
	return intent.SameRecord(d, a, consumer)
}

// otherSettings is the 409 name-collision of an add whose name an Application with other settings holds: nothing is
// written, and a change of that Application goes through the update route.
func otherSettings(name, org string) *Refusal {
	return &Refusal{Status: http.StatusConflict, Code: "name-collision",
		Message: fmt.Sprintf("an Application %q exists in Org %s with other settings than this request; nothing is written; a change to it goes through the update route (PUT .../applications/%s)", name, org, name)}
}

// WriteSectionsOf is WriteSections of the shared implementations the bindings of written name, after the commit
// that wrote those Applications; idx nil is the index the binary embeds.
func WriteSectionsOf(ctx context.Context, d intent.Deps, idx capability.Index, org string, written []*unstructured.Unstructured, version ChartVersion, change string, author gitwrite.Identity) *Refusal {
	placements, err := SharedPlacements(idx, written)
	if err != nil {
		return &Refusal{Status: http.StatusInternalServerError, Code: "capability-index-invalid", Message: err.Error()}
	}
	return WriteSections(ctx, d, org, placements, version, change, author)
}

// RewriteSections rebuilds, for a repeated call of the route, the sections of every shared implementation the
// Organization's Application files bind (SharedPlacements): the route is idempotent and a section a failed
// second commit left unwritten is written by the next call. A repository the commit library cannot reach yet
// answers 503 shared-section-not-written: the section cannot be read nor rebuilt, so the call is repeated.
func RewriteSections(ctx context.Context, deps intent.DepsFunc, idx capability.Index, org string, version ChartVersion, author gitwrite.Identity) *Refusal {
	d, err := intent.Ready(ctx, deps, org)
	if err != nil {
		return &Refusal{Status: http.StatusServiceUnavailable, Code: "shared-section-not-written",
			Message: fmt.Sprintf("the repository of Organization %s is not ready: %v; the section of its shared Contexts is not rebuilt; repeat the call", org, err)}
	}
	apps, err := intent.Applications(ctx, d, org)
	if err != nil {
		return &Refusal{Status: http.StatusServiceUnavailable, Code: "shared-section-not-written", Message: err.Error()}
	}
	mark, err := intent.ReadMark(ctx, d, org)
	if err != nil {
		return &Refusal{Status: http.StatusServiceUnavailable, Code: "shared-section-not-written", Message: err.Error()}
	}
	// Only the Organization's own files name an instance: a file of an earlier Organization of the name makes none.
	apps = slices.DeleteFunc(apps, func(a *unstructured.Unstructured) bool {
		return intent.OrganizationID(a) != mark.OrganizationID()
	})
	placements, err := SharedPlacements(idx, apps)
	if err != nil {
		return &Refusal{Status: http.StatusInternalServerError, Code: "capability-index-invalid", Message: err.Error()}
	}
	return WriteSections(ctx, d, org, placements, version, "", author)
}

// RestoreSections is RewriteSections for a pass over an Organization that exists: it writes a section again that was
// lost, or that the pass before this one committed no more, from the Organization's own files. Whose file a file is
// decides the Organization's identity, never its name (OrgReader): the files of an earlier Organization of the name
// are not projected, so it gives nobody anything of another Organization. An Organization whose own files bind
// no shared implementation, and a section that is in place, commit nothing. A failure that a repeat can heal is the
// error, so the caller repeats the pass; a refusal for good (no room, the Organization is deleted) is logged and
// holds nothing: the catalogue's read route shows it.
func RestoreSections(ctx context.Context, deps intent.DepsFunc, idx capability.Index, org string, version ChartVersion, author gitwrite.Identity, log *slog.Logger) error {
	ref := RewriteSections(ctx, deps, idx, org, version, author)
	if ref == nil {
		return nil
	}
	if ref.Status < http.StatusInternalServerError {
		log.Warn("a shared section of the Organization is refused", "slug", org, "code", ref.Code, "reason", ref.Message)
		return nil
	}
	return fmt.Errorf("%s: %s", ref.Code, ref.Message)
}

// StampVersion sets spec.blueprintRef.version of obj, which the CRD requires as an exact semver: the Blueprint
// object's own version resolved, falling back to the catalogue's fallback; neither leaves obj as it is.
func StampVersion(obj *unstructured.Unstructured, resolved, fallback string) {
	v := strings.TrimSpace(resolved)
	if v == "" {
		v = strings.TrimSpace(fallback)
	}
	if v != "" {
		_ = unstructured.SetNestedField(obj.Object, v, "spec", "blueprintRef", "version")
	}
}
