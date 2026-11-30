package suite

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/modelcontract"
)

// Check AIP-G04, Usage carries the verified Organization. The call of
// ModelUsageProbe also sends x-openova-organization: someone-else; its
// meter entry and its usage event name Organization conformance, the
// token's (docs/contracts/model-contract.md section 3). A call without a
// token gets 401 and no meter pod has an entry for its request; a call for
// the model nope gets 404 (section 1.5).
//
// From AIP-275: with spec.suspended true on the Organization object
// conformance (a merge patch), a call gets 403 organization_stopped and the
// one meter entry of its request is rejected with no event. The step sets
// the field back to false whatever it found, unless it was true before,
// and waits until the meter forwards a call again. It fails when there is
// no object conformance: the meter refuses only Organizations it knows.
const aipG04ID = "AIP-G04"

const aipG04Orgs = "organizations.orgs.openova.io"

func init() { RegisterCheck(modelCheck{id: aipG04ID, steps: aipG04Steps}) }

func aipG04Steps(ctx context.Context, cc *CheckContext, s *modelSession, step modelStep) {
	alias := modelcontract.ConformanceAlias
	step("a call that names Organization someone-else in a header is metered for the token's Organization", func(ev Evidence) error {
		org, a, id, err := ModelUsageProbe(withModelRun(ctx, cc))
		ev["organization"], ev["alias"], ev["request_id"] = org, a, id
		if err == nil && org != aipG07Org {
			err = fmt.Errorf("the usage event is for Organization %q, the token's is %s", org, aipG07Org)
		}
		return err
	})
	var anonymous string
	step("a call without a token gets 401", func(ev Evidence) error {
		r, err := s.client.Unauthorized(ctx, alias)
		anonymous, ev["request_id"], ev["status"], ev["error"] = r.RequestID, r.RequestID, r.Status, r.Code
		return err
	})
	step("a call for the model nope gets 404", func(ev Evidence) error {
		r, err := s.client.UnknownModel(ctx)
		ev["status"], ev["error"] = r.Status, r.Code
		return err
	})
	step("no meter pod has an entry for the call without a token", func(ev Evidence) error {
		got, err := s.entries(ctx, anonymous)
		if ev["entries"] = len(got); err == nil && len(got) > 0 {
			err = fmt.Errorf("%d meter pods have an entry for request %s, which had no token", len(got), anonymous)
		}
		return err
	})
	step("a call of Organization "+aipG07Org+" with spec.suspended true gets 403 organization_stopped and publishes no event", func(ev Evidence) (err error) {
		region := cc.Regions[0]
		was, err := region.Run(ctx, nil, "get", aipG04Orgs, aipG07Org, "-o", "jsonpath={.spec.suspended}")
		if err != nil {
			return fmt.Errorf("the meter refuses only an Organization whose object it knows, and %s %s cannot be read: %v", aipG04Orgs, aipG07Org, err)
		}
		before := strings.TrimSpace(string(was))
		if ev["suspended_before"] = before; before != "true" {
			if err := aipG04Suspend(ctx, region, true); err != nil {
				return err
			}
			defer func() {
				err = errors.Join(err, aipG04Resume(context.WithoutCancel(ctx), region, s, alias))
			}()
		}
		var refused modelcontract.Reply
		if _, err := poll(ctx, modelEntryWait, time.Second, func() (bool, string, error) {
			r, cerr := s.client.Chat(ctx, alias, "probe", nil)
			switch {
			case r.Status == http.StatusForbidden && r.Code == "organization_stopped":
				refused = r
				return true, "", nil
			case r.Status == http.StatusOK:
				return false, "the meter still forwards the calls of Organization " + aipG07Org, nil
			}
			return false, "", fmt.Errorf("the call answered %d %q, want 403 organization_stopped: %v", r.Status, r.Code, cerr)
		}); err != nil {
			return err
		}
		e, err := s.entry(ctx, refused.RequestID)
		ev["request_id"], ev["entry_status"], ev["published"], ev["event_organization"] = refused.RequestID, e.Status, e.Published, e.Event.Data.Organization
		if err == nil && (e.Organization != aipG07Org || e.Status != "rejected" || e.Published || e.Event.Data.Organization != "") {
			err = fmt.Errorf("the entry of request %s names Organization %q with status %q, published %v, event of %q; want %s, rejected, false and no event",
				refused.RequestID, e.Organization, e.Status, e.Published, e.Event.Data.Organization, aipG07Org)
		}
		return err
	})
}

// aipG04Suspend sets spec.suspended of the Organization object conformance.
func aipG04Suspend(ctx context.Context, region kube.Region, suspended bool) error {
	_, err := region.Run(ctx, nil, "patch", aipG04Orgs, aipG07Org, "--type", "merge", "-p", fmt.Sprintf(`{"spec":{"suspended":%t}}`, suspended))
	return err
}

// aipG04Resume sets spec.suspended of Organization conformance back to false and waits until
// the meter forwards a call of it again.
func aipG04Resume(ctx context.Context, region kube.Region, s *modelSession, alias string) error {
	if err := aipG04Suspend(ctx, region, false); err != nil {
		return fmt.Errorf("the Organization %s is left suspended: %v", aipG07Org, err)
	}
	_, err := poll(ctx, modelEntryWait, time.Second, func() (bool, string, error) {
		r, cerr := s.client.Chat(ctx, alias, "probe", nil)
		if r.Status == http.StatusForbidden && r.Code == "organization_stopped" {
			return false, "the meter still refuses Organization " + aipG07Org + " after spec.suspended was set to false", nil
		}
		return cerr == nil, "", cerr
	})
	return err
}
