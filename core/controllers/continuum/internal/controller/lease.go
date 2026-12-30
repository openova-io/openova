package controller

import (
	"context"
	"errors"
	"fmt"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// Where a group's lease is.
//
// A Continuum of an earlier version keeps it on the branch of the region
// files, and the regions of a Sovereign are not upgraded at one moment. Two
// regions that read two different leases would both act, so the branch of the
// region files stays authoritative for a group until its lease file there is
// replaced, once, by a mark (transition.HandOverMark):
//
//   - No mark: the file is the lease, as in an earlier version.
//   - A region that has something to write, and finds that lease free and its
//     last move finished, writes the mark by compare-and-swap on the content
//     it read, and nothing else in that tick. If it loses the swap, another
//     region took the lease or wrote the mark.
//   - A mark that is read back from the writer's Git server: only a lease on
//     the lease branch written under that mark counts. An earlier version
//     takes the mark for a live lease and stands still.
//
// That is one commit per group on the branch Flux follows, once.

// groupLease is a group's lease as read, and where it is written.
type groupLease struct {
	transition.LeaseFile
	repo Repo
	sha  string
	// unwritten: the lease was handed over and the lease branch holds none
	// written since. It is so right after the hand-over, and also when the
	// branch was lost, made again or put back to an older state.
	unwritten bool
}

// readLease reads a group's lease from where it is authoritative.
func (c *Controller) readLease(ctx context.Context, repo Repo, path string) (groupLease, error) {
	read := func(r Repo) (groupLease, error) {
		data, sha, _, err := c.Store.Read(ctx, r, path)
		if err != nil {
			return groupLease{}, err
		}
		l, err := transition.ParseLease(data)
		return groupLease{LeaseFile: l, repo: r, sha: sha}, err
	}
	mark, err := read(repo)
	if err != nil || !mark.IsHandOverMark() {
		return mark, err
	}
	if mark.ExpiresAt() == "" {
		return groupLease{}, errors.New("the hand-over mark has no valid renewedAt, so no lease can be matched to it")
	}
	lease, err := read(repo.Leases())
	if err != nil {
		return groupLease{}, err
	}
	if lease.HandedOver == mark.RenewedAt {
		return lease, nil
	}
	// The history of the mark, if it is finished: whatever its age, Plan
	// takes nothing from it that would move a Primary.
	last := mark.Transition
	if last.InFlight() {
		last = nil
	}
	lease.LeaseFile = transition.LeaseFile{Group: mark.Group, Transition: last, HandedOver: mark.RenewedAt}
	lease.unwritten = true
	return lease, nil
}

// handOver writes the mark. The move starts in the tick that reads it back.
func (c *Controller) handOver(ctx context.Context, members []member, st groupStatus, held groupLease, path string) error {
	mark := transition.HandOverMark(st.group, held.Transition, c.now())
	body, err := mark.Marshal()
	if err != nil {
		return err
	}
	err = c.Store.Write(ctx, held.repo, path, body, held.sha,
		fmt.Sprintf("continuum(%s): %s — lease handed over to the branch %s", c.Region, st.group, regionfile.LeaseBranch))
	if errors.Is(err, ErrConflict) {
		c.log().Info("lease compare-and-swap lost at the hand-over; another region acted", "group", st.group)
		return c.statusAll(ctx, members, st)
	}
	if err != nil {
		return fmt.Errorf("hand the lease %s over: %w", path, err)
	}
	c.log().Info("lease handed over", "group", st.group, "branch", regionfile.LeaseBranch)
	st.message = "the lease of the group is handed over to the branch " + regionfile.LeaseBranch + "; the move starts at the next tick"
	return c.statusAll(ctx, members, st)
}

// withoutLease limits what a group may do that has no lease on the lease
// branch. A move that was under way there cannot be told from one that never
// began, except by the region files: Plan is Blocked when they disagree. When
// they agree, a move starts from the primary they name, with its demotion
// token; but not towards a region that does not answer, because the lost
// record may be the one of a move away from that region.
func (c *Controller) withoutLease(group string, held groupLease, view transition.View, res transition.Result) transition.Result {
	if r := res.Record; held.unwritten && r.InFlight() && !view.Regions[r.To].Reachable {
		res = transition.Result{Outcome: transition.OutcomeBlocked, Desired: res.Desired, Committed: res.Committed, Record: held.Transition,
			Message: fmt.Sprintf("a move from %s to %s would start, but %s does not answer", r.From, r.To, r.To)}
	}
	why := ""
	if held.unwritten && res.Outcome == transition.OutcomeBlocked {
		res.Message += fmt.Sprintf(" (the branch %s holds no lease of this group written since it was handed over at %s: no move began there yet, or the branch was lost, made again or put back)", regionfile.LeaseBranch, held.HandedOver)
		why = res.Message
	}
	c.mu.Lock()
	was := c.standing[group]
	if c.standing == nil {
		c.standing = map[string]string{}
	}
	c.standing[group] = why
	c.mu.Unlock()
	if why != "" && why != was {
		c.log().Warn("group stands still without a lease", "group", group, "why", why)
	}
	return res
}
