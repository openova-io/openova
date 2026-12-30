package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Step 7 of check CTL-G10 judges the newest loss drill recorded on the
// Sovereign's Git servers. The owner declares a drill and takes the writer
// region down; the surviving region's Continuum measures and records
// (core/controllers/continuum/internal/drill, products/continuum/DESIGN.md).
// The numbers are computed here from the recorded times, never taken over.

// regionLossDrills prints "declared <path>" for every declared drill and
// "record <JSON>" for every record of the region repository.
const regionLossDrills = `cd /data/git/gitea-repositories || exit 3
for d in */sovereign-regions.git; do
  [ -d "$d" ] || continue
  git -c safe.directory='*' --git-dir="$d" ls-tree -r --name-only HEAD | while read -r f; do
    case "$f" in
    clusters/*/continuum/drill.yaml) echo "declared $f" ;;
    clusters/*/continuum/drills/*.json) printf 'record '; git -c safe.directory='*' --git-dir="$d" show "HEAD:$f" ;;
    esac
  done
done`

// regionLossNoDrill is the reason of step 7 on a Sovereign without a drill.
const regionLossNoDrill = "no loss drill measured the recovery times on this Sovereign: its owner declares one in " +
	"clusters/<sovereign>/continuum/drill.yaml of the region repository and takes the writer region down in the declared period"

// The numbers of decision record 0027 R1 for Git.
const (
	regionLossGitRecovery = 10 * time.Minute
	regionLossGitLoss     = 60 * time.Second
)

// regionLossUnmeasured are the numbers of R1 that no drill measures yet.
const regionLossUnmeasured = "the drill does not measure yet: the database pair writable within 15 minutes with nothing lost, " +
	"OpenBao losing nothing, the survivor's edge answering an Application's name within 2 minutes"

type regionLossMark struct {
	Seq       int64     `json:"seq"`
	WrittenAt time.Time `json:"writtenAt"`
}

// regionLossRecord is the part of a drill's record the judgement needs.
type regionLossRecord struct {
	Drill      string    `json:"drill"`
	LostRegion string    `json:"lostRegion"`
	MeasuredBy string    `json:"measuredBy"`
	Phase      string    `json:"phase"`
	Reason     string    `json:"reason"`
	ArmedAt    time.Time `json:"armedAt"`
	WrittenAt  time.Time `json:"writtenAt"`
	Services   map[string]struct {
		LastAcknowledged regionLossMark `json:"lastAcknowledged"`
		LostAt           time.Time      `json:"lostAt"`
		Found            regionLossMark `json:"found"`
		FirstAcceptedAt  time.Time      `json:"firstAcceptedAt"`
	} `json:"services"`
}

func (c regionLossCheck) drilled(ctx context.Context, regions []kube.Region, ev Evidence) error {
	var newest *regionLossRecord
	declared := false
	for _, r := range regions {
		pod, out, err := c.inGitPod(ctx, r, regionLossDrills)
		if err != nil {
			return fmt.Errorf("region %s: reading the drills: %v", r.ID, err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			kind, rest, _ := strings.Cut(line, " ")
			switch kind {
			case "":
			case "declared":
				declared = true
			case "record":
				rec := &regionLossRecord{}
				if err := json.Unmarshal([]byte(rest), rec); err != nil {
					return fmt.Errorf("region %s: a drill's record does not parse: %v", r.ID, err)
				}
				if newest == nil || rec.WrittenAt.After(newest.WrittenAt) {
					newest = rec
				}
			default:
				return fmt.Errorf("region %s: pod %s printed %q, not a drill", r.ID, pod, line)
			}
		}
	}
	ev["declared"] = declared
	if newest == nil {
		if declared {
			return errors.New("a loss drill is declared and no region recorded it: its period has not begun, or the log of the surviving region's Continuum names why it is refused")
		}
		return errors.New(regionLossNoDrill)
	}
	ev["drill"], ev["phase"], ev["lost_region"], ev["measured_by"], ev["recorded_at"] =
		newest.Drill, newest.Phase, newest.LostRegion, newest.MeasuredBy, newest.WrittenAt
	if newest.Phase != "recovered" {
		return fmt.Errorf("the newest loss drill %s is %s and measured nothing: %s", newest.Drill, newest.Phase, newest.Reason)
	}
	faults := []string{}
	if err := newest.git(ev); err != nil {
		faults = append(faults, fmt.Sprintf("drill %s: %v", newest.Drill, err))
	}
	return errors.New(strings.Join(append(faults, regionLossUnmeasured), "; "))
}

// git judges Git from the raw times: the recovery runs from the last write the
// lost region confirmed to the first the survivor accepted, the loss from the
// last write the survivor holds to the moment the region was gone.
func (r *regionLossRecord) git(ev Evidence) error {
	m, ok := r.Services["git"]
	if !ok {
		return errors.New("the record holds no times of Git")
	}
	bounded, held := m.Found.Seq > 0, m.Found.WrittenAt
	if !bounded {
		held = r.ArmedAt
	}
	last := m.LastAcknowledged
	if last.Seq < 1 || r.ArmedAt.IsZero() || last.WrittenAt.Before(r.ArmedAt) || held.Before(r.ArmedAt) ||
		!m.LostAt.After(last.WrittenAt) || held.After(m.LostAt) || !m.FirstAcceptedAt.After(m.LostAt) {
		return errors.New("the recorded times of Git are not in the order of a loss")
	}
	recovery, loss := m.FirstAcceptedAt.Sub(last.WrittenAt), m.LostAt.Sub(held)
	numbers := Evidence{"recovery_seconds": recovery.Seconds(), "lost_writes": max(0, last.Seq-m.Found.Seq)}
	if bounded {
		numbers["data_loss_seconds"] = loss.Seconds()
	}
	ev["git"] = numbers
	faults := []string{}
	if recovery > regionLossGitRecovery {
		faults = append(faults, fmt.Sprintf("the survivor's Git accepted commits after %v, more than %v", recovery, regionLossGitRecovery))
	}
	switch {
	case !bounded:
		faults = append(faults, "the survivor holds none of the drill's commits: its copy may have stopped long before the loss")
	case loss > regionLossGitLoss:
		faults = append(faults, fmt.Sprintf("up to %v of commits are lost, more than %v", loss, regionLossGitLoss))
	}
	if len(faults) > 0 {
		return errors.New(strings.Join(faults, "; "))
	}
	return nil
}
