package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The Organization `conformance`. The token issuer admits the gate's own
// identity for that one Organization (agentTokens.callers of the umbrella
// chart), so the checks of the model plane read its object, its usage and its
// agents. No installation has it from its own install: a run in the cloud
// makes it, through the console API as a person would, before the first check
// that needs it.
//
// It stays after the run. The name of a removed Organization's agent space is
// never given out again (core/controllers/organization/internal/controller/
// agent_space.go), so a run that removed it would leave the next run on the
// same installation without agents. RemoveOrganization refuses it.

// conformanceRuntime is how long the agent runtime of a new Organization may
// take: its database, its certificates and its first install.
var conformanceRuntime = 20 * time.Minute

// conformanceNeeds are the checks that need the Organization. The value says
// whether the check also needs the Organization's agent runtime.
var conformanceNeeds = map[string]bool{
	aipG04ID: false,
	aipG09ID: false,
	aipG08ID: true,
	aipG11ID: true,
	aipG22ID: true,
}

// conformanceCheck is a check with the Organization made first.
type conformanceCheck struct {
	Check
	runtime bool
}

// withConformanceOrganization puts the step that makes the Organization in
// front of each check that needs it. A list without such a check makes no
// Organization.
func withConformanceOrganization(checks []Check) []Check {
	out := make([]Check, len(checks))
	for i, c := range checks {
		out[i] = c
		if runtime, needs := conformanceNeeds[c.ID()]; needs {
			out[i] = conformanceCheck{Check: c, runtime: runtime}
		}
	}
	return out
}

// Run makes the Organization, or finds it, and then runs the check. Without
// the Organization the check is not run: the step says why.
func (c conformanceCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	name := "the Organization " + aipG07Org + " exists"
	if c.runtime {
		name += " and its agent runtime is Ready"
	}
	if !checkStep(rec, c.ID(), 0, name, func(ev Evidence) error {
		ev["organization"] = aipG07Org
		if err := ensureConformanceOrganization(ctx, cc); err != nil {
			return err
		}
		if !c.runtime {
			return nil
		}
		said, err := conformanceRuntimeReady(ctx, cc)
		ev["agent_runtime"] = said
		return err
	}) {
		return nil
	}
	return c.Check.Run(ctx, cc, rec)
}

// ensureConformanceOrganization creates the Organization unless it exists, and
// waits until its state is done.
func ensureConformanceOrganization(ctx context.Context, cc *CheckContext) error {
	if cc == nil || cc.API == nil {
		return fmt.Errorf("the Organization %s is made through the console API, and the run has no console session", aipG07Org)
	}
	return ensureOrganization(ctx, cc, aipG07Org)
}

// conformanceRuntimeReady waits until the Organization's object says that its
// agent runtime is Ready: the condition the Organization controller copies
// from the runtime's own release. It returns what the object said last.
func conformanceRuntimeReady(ctx context.Context, cc *CheckContext) (string, error) {
	if len(cc.Regions) == 0 {
		return "", errors.New("the run names no region to read the Organization's object in")
	}
	said := "nothing"
	_, err := poll(ctx, conformanceRuntime, fixtureWaits.every, func() (bool, string, error) {
		out, err := cc.Regions[0].Run(ctx, nil, "get", aipG04Orgs, aipG07Org, "-o", "json")
		if err != nil {
			said = trunc(err.Error(), 300)
			return false, said, nil
		}
		status := ""
		status, said = conformanceCondition(out)
		return status == "True", said, nil
	})
	if err != nil {
		return said, fmt.Errorf("the agent runtime of the Organization %s is not Ready: %w", aipG07Org, err)
	}
	return said, nil
}

// conformanceCondition reads the condition AgentRuntimeReady of an
// Organization's object: its status, and a line for the record.
func conformanceCondition(object []byte) (status, said string) {
	var org struct {
		Status struct {
			Conditions []struct{ Type, Status, Reason, Message string }
		}
	}
	if err := json.Unmarshal(object, &org); err != nil {
		return "", "the Organization's object is no JSON: " + err.Error()
	}
	for _, c := range org.Status.Conditions {
		if c.Type == "AgentRuntimeReady" {
			return c.Status, strings.TrimSpace(fmt.Sprintf("AgentRuntimeReady=%s %s: %s", c.Status, c.Reason, c.Message))
		}
	}
	return "", "the Organization's object has no condition AgentRuntimeReady"
}
