package provisioner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// DelegationHolder is the deployment a delegation runs for, as the run needs
// it. The name servers of a Sovereign answer for its zone only once its kit
// has installed them, so how long a run waits is a question about the
// deployment and not about a clock that starts with the run.
type DelegationHolder struct {
	// Installing says whether the deployment is still being installed. A run
	// never stops while it is; DelegationDeadline counts from the last time it
	// was. nil: not known, the deadline counts from the start of the run.
	Installing func() bool
	// Reason keeps, on the deployment, why the parent stopped trying to
	// delegate zone; text "" says that the zone is written. nil: not kept.
	Reason func(zone, text string)
}

// errDelegationLapsed is the cause of a run that ended because its deployment
// has not been installing for DelegationDeadline. A run that is stopped, or
// that a later run of the same zone replaces, ends without it.
var errDelegationLapsed = errors.New("the deployment has not been installing for the whole deadline")

// watch ends the run of ctx, by cancel, once the deployment has not been
// installing for deadline; it returns when ctx is done.
func (h DelegationHolder) watch(ctx context.Context, cancel context.CancelCauseFunc, deadline time.Duration) {
	tick := time.NewTicker(max(min(15*time.Second, deadline/4), time.Millisecond))
	defer tick.Stop()
	last := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if h.Installing != nil && h.Installing() {
			last = time.Now()
		} else if time.Since(last) >= deadline {
			cancel(errDelegationLapsed)
			return
		}
	}
}

// ended reports how the run of ctx for zone ended and says whether the zone is
// written. A lapsed run leaves its reason on the deployment and in an error
// Event; a run that was stopped or replaced leaves neither, since nobody gave up.
func (h DelegationHolder) ended(ctx context.Context, zone string, err error, say func(level, message string)) bool {
	keep := h.Reason
	if keep == nil {
		keep = func(string, string) {}
	}
	switch {
	case err == nil:
		keep(zone, "")
		return true
	case errors.Is(context.Cause(ctx), errDelegationLapsed):
		text := err.Error() + "; the parent has stopped trying, because this deployment is no longer being installed: a retry of the deployment starts the delegation again"
		keep(zone, text)
		say("error", text)
	case ctx.Err() == nil:
		say("error", err.Error())
	}
	return false
}

// reasonSeparator stands between two reasons in the error of a deployment.
const reasonSeparator = " | "

// WithDelegationReason returns errorText, the error of a deployment, with text
// as the one reason why zone is not delegated: it replaces an earlier reason of
// that zone, text "" removes it, and every other part of errorText stays.
func WithDelegationReason(errorText, zone, text string) string {
	name := "the delegation of " + strings.TrimSuffix(canonicalZone(zone), ".")
	parts := []string{}
	for _, part := range strings.Split(errorText, reasonSeparator) {
		if part != "" && !strings.HasPrefix(part, name+" ") && !strings.HasPrefix(part, name+". ") {
			parts = append(parts, part)
		}
	}
	if text != "" {
		parts = append(parts, strings.ReplaceAll(text, reasonSeparator, "; "))
	}
	return strings.Join(parts, reasonSeparator)
}

// parentZoneAnswering is ParentZone, asked again after Every while the parent's
// PowerDNS gives an error: that error says nothing about the zone. ctx ends it.
func (d Delegator) parentZoneAnswering(ctx context.Context, zone string) (string, error) {
	every := d.Every
	if every <= 0 {
		every = 15 * time.Second
	}
	said := ""
	for {
		parent, err := d.ParentZone(ctx, zone)
		if err == nil {
			return parent, nil
		}
		if text := err.Error(); text != said && (ctx.Err() == nil || said == "") {
			said = text
			if d.Emit != nil {
				d.Emit("warn", "the delegation of "+zone+" waits for the parent's PowerDNS, it is asked again: "+text)
			}
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("the delegation of %s was not written before the deadline: %s", zone, said)
		case <-time.After(every):
		}
	}
}
