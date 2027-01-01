package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
)

// Right is what the witness holds for one database: the regions that have every
// write confirmed so far (transition/right.go). Generation 0 = never written.
type Right struct {
	Regions    string
	Generation int64
	// Since is when it was written.
	Since time.Time
}

// Rights are the registers of the right to confirm alone, one per member key.
type Rights interface {
	Read(ctx context.Context, key string) (Right, error)
	// Swap replaces from by regions and returns ErrConflict when the register
	// is not from any more, or cannot be written yet.
	Swap(ctx context.Context, key, regions string, from Right) (Right, error)
}

// coverage is what this process knows of one member's register.
type coverage struct {
	since time.Time // both regions have had every write in each reading since
	// hold and regions: what this region last read or wrote, in which hold.
	// Only the holder writes a register, so it stands as long as the hold.
	hold    WriterHold
	regions string
}

// withRights takes the rights a plan needs before anything of the plan is
// written, and turns the plan into one that stands still where it cannot.
func (c *Controller) withRights(ctx context.Context, judged WriterHold, g transition.Group, rec *transition.Record, v transition.View, p transition.Policy, res transition.Result) transition.Result {
	if c.GitWriter == nil || judged.Region != c.Region {
		return res // no writer lease, or nothing will be written here
	}
	if out, ok := c.adopt(ctx, judged, g, rec, v, p, res); ok {
		return out
	}
	c.settle(ctx, judged, g, rec, v, p, res)
	why := c.takeRights(ctx, judged, g, rec, v, p, res)
	if why == "" {
		return res
	}
	out := transition.PlanBlocked(g, rec, v, p, why)
	out.Desired, out.Committed = res.Desired, res.Committed
	if again := c.takeRights(ctx, judged, g, rec, v, p, out); again != "" {
		out.Commit, out.Message = nil, why
	}
	return out
}

// known is what the register of key says in this hold. Only the holder writes it,
// so one reading per hold is enough.
func (c *Controller) known(ctx context.Context, judged WriterHold, key string) (string, error) {
	c.mu.Lock()
	cov := c.covered[key]
	c.mu.Unlock()
	if cov.hold == judged {
		return cov.regions, nil
	}
	r, err := c.Rights.Read(ctx, key)
	if err != nil {
		return "", err
	}
	c.know(judged, key, r.Regions)
	return r.Regions, nil
}

func (c *Controller) know(hold WriterHold, key, regions string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.covered == nil {
		c.covered = map[string]coverage{}
	}
	cov := c.covered[key]
	cov.hold, cov.regions = hold, regions
	c.covered[key] = cov
}

// adopt brings the region files of this Git server in line with a region that
// went on alone without it (transition.Adopt), before anything is planned on them.
func (c *Controller) adopt(ctx context.Context, judged WriterHold, g transition.Group, rec *transition.Record, v transition.View, p transition.Policy, res transition.Result) (transition.Result, bool) {
	if c.Rights == nil || rec.InFlight() {
		return res, false
	}
	for _, m := range g.Members {
		if !transition.Ruled(m, v) {
			continue
		}
		stop := func(why string, cm *transition.Commit) (transition.Result, bool) {
			out := transition.PlanBlocked(g, rec, v, p, why)
			out.Desired, out.Committed, out.Commit = res.Desired, res.Committed, cm
			return out, true
		}
		holds, err := c.known(ctx, judged, m.Key())
		if err != nil {
			return stop(fmt.Sprintf("%s: the witness does not say which region has every confirmed write: %v", m.App, err), nil)
		}
		if cm := transition.Adopt(m, v, holds, c.Region); cm != nil {
			return stop(cm.Reason, cm)
		}
	}
	return res, false
}

// takeRights takes every right res needs, or says why not. All are read before
// the first one is taken: a group whose members cannot all go takes none.
func (c *Controller) takeRights(ctx context.Context, judged WriterHold, g transition.Group, rec *transition.Record, v transition.View, p transition.Policy, res transition.Result) string {
	needs := transition.RightNeeds(g, rec, v, res)
	if len(needs) == 0 {
		return ""
	}
	if c.Rights == nil {
		return "there is no register of which region has every confirmed write"
	}
	held := make([]Right, len(needs))
	for i, n := range needs {
		r, err := c.Rights.Read(ctx, n.Member.Key())
		if err != nil {
			return fmt.Sprintf("%s: the witness does not say which region has every confirmed write: %v", n.Member.App, err)
		}
		held[i] = r
		if r.Generation == 0 && !transition.Ruled(n.Member, v) {
			continue
		}
		if why := n.Refused(r.Regions); why != "" {
			return why
		}
		// As in settle: the commit that used it may reach the database later than
		// the reading that shows that it was not used.
		if d := v.Now.Sub(r.Since); n.Returns(r.Regions) && d < p.RegionLoss {
			return fmt.Sprintf("%s: %s answers again and is demoted in %s: %s was given the right to go on alone, and must show until then that it did not", n.Member.App, n.Region, (p.RegionLoss - d).Round(time.Second), r.Regions)
		}
	}
	taken := map[string]string{}
	for i, n := range needs {
		key := n.Member.Key()
		if held[i].Regions == n.Region || taken[key] == n.Region || held[i].Generation == 0 && !transition.Ruled(n.Member, v) {
			continue
		}
		c.know(WriterHold{}, key, "") // read again if the answer does not come
		if _, err := c.Rights.Swap(ctx, key, n.Region, held[i]); errors.Is(err, ErrConflict) {
			return fmt.Sprintf("%s: which region has every confirmed write changed at this moment; it is read again at the next tick", n.Member.App)
		} else if err != nil {
			return fmt.Sprintf("%s: the witness did not take that %s goes on alone: %v", n.Member.App, n.Region, err)
		}
		taken[key] = n.Region
		c.know(judged, key, n.Region)
		c.log().Info("a region may go on without the other one", "member", key, "region", n.Region, "before", held[i].Regions)
	}
	return ""
}

// settle records that both regions have every confirmed write, once the writer
// was seen to wait for its standby for StandbyHold and nothing moves. A right to
// go on alone stays for RegionLoss at least: the commit that used it may reach
// the database later than the reading that shows the wait of before.
func (c *Controller) settle(ctx context.Context, judged WriterHold, g transition.Group, rec *transition.Record, v transition.View, p transition.Policy, res transition.Result) {
	if c.Rights == nil {
		return
	}
	// A move that was called off before its first commit keeps its record open, and
	// the group is converged all the same: nothing of it is on its way.
	still := res.Commit == nil && (res.Outcome == transition.OutcomeConverged || !rec.InFlight() && !res.Record.InFlight())
	for _, m := range g.Members {
		key := m.Key()
		writer, standby, ok := transition.Covered(m, v)
		c.mu.Lock()
		if c.covered == nil {
			c.covered = map[string]coverage{}
		}
		cov := c.covered[key]
		if !ok || !still {
			cov.since = time.Time{}
		} else if cov.since.IsZero() {
			cov.since = v.Now
		}
		c.covered[key] = cov
		c.mu.Unlock()
		both := writer + "+" + standby
		if !ok || !still || !transition.Lasted(cov.since, v.Now) || cov.hold == judged && cov.regions == both {
			continue
		}
		r, err := c.Rights.Read(ctx, key)
		if err == nil && r.Regions != both {
			if r.Generation > 0 && v.Now.Sub(r.Since) < p.RegionLoss || c.GitWriter() != judged {
				continue
			}
			if r, err = c.Rights.Swap(ctx, key, both, r); err == nil {
				c.log().Info("both regions have every confirmed write", "member", key, "writer", writer, "standby", standby)
			}
		}
		if err != nil {
			c.log().Warn("the witness did not take that both regions have every confirmed write; tried again at the next tick", "member", key, "err", err)
			continue
		}
		c.know(judged, key, r.Regions)
	}
}
