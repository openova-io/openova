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

// Check CTL-G13, the recovery times after the loss of a region: decision record
// 0063, with the numbers of decision record 0027 R1. The check never causes a
// loss. The owner declares a drill and takes the writer region down; the
// surviving region's Continuum measures and records
// (core/controllers/continuum/internal/drill, products/continuum/DESIGN.md).
// The check judges the newest record that holds a measured loss, from the region
// repository of this Sovereign on the Git server of every region:
//  1. a drill measured a loss. Without one (nothing declared, no loss in the
//     declared period, a loss the drill could not time) nothing is judged and
//     the step is SKIP with the reason, so the check is not PASS. A newer drill
//     that measured nothing takes no measured result away; the evidence names
//     it. A region, a repository or a record that cannot be read fails;
//  2. Git: the survivor accepted commits within 10 minutes and at most 60
//     seconds of commits are lost, computed here from the recorded times and
//     never taken over from the record;
//  3. to 5. the database pair, OpenBao and the name of an Application: SKIP,
//     because the drill does not measure them yet.
//
// So the check cannot pass before the drill measures all four.
const regionLossTimesID = "CTL-G13"

// regionLossDrills prints "declared <path>" for the declared drill and
// "record <JSON>" for every record of the Sovereign whose name is $1. It reads
// the platform's own region repository and no other owner's, and ends with an
// error when the repository, its tree or a record cannot be read.
const regionLossDrills = `r=/data/git/gitea-repositories/openova/sovereign-regions.git
g() { git -c safe.directory='*' --git-dir="$r" "$@"; }
p="clusters/$1/continuum"
files=$(g ls-tree -r --name-only HEAD "$p/drill.yaml" "$p/drills/") || exit 3
printf '%s\n' "$files" | while read -r f; do
  case "$f" in
  "$p/drill.yaml") echo "declared $f" ;;
  "$p"/drills/*.json) body=$(g show "HEAD:$f") || exit 4; printf 'record %s\n' "$body" ;;
  esac
done`

// regionLossNoDrill is the reason of step 1 on a Sovereign without a drill.
const regionLossNoDrill = "not judged: no loss drill measured the recovery times on this Sovereign: its owner declares one in " +
	"clusters/<sovereign>/continuum/drill.yaml of the region repository and takes the writer region down in the declared period"

// The numbers of decision record 0027 R1 for Git.
const (
	regionLossGitRecovery = 10 * time.Minute
	regionLossGitLoss     = 60 * time.Second
)

// regionLossUnmeasured are the numbers of R1 that no drill measures yet: the
// steps from 3 on.
var regionLossUnmeasured = []string{
	"the survivor of a database pair at dataDurability required is writable within 15 minutes and nothing is lost",
	"no shared OpenBao value whose write to the peer returned is lost",
	"the survivor's edge answers the name of an Application within 2 minutes",
}

// regionLossNotMeasured is the reason of those steps.
const regionLossNotMeasured = "not judged: the loss drill does not measure this yet"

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

type regionLossTimesCheck struct {
	kubectl kubectlFunc
}

func init() { RegisterCheck(regionLossTimesCheck{kubectl: kube.Region.Run}) }

func (regionLossTimesCheck) ID() string { return regionLossTimesID }

func (c regionLossTimesCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	const first = "a loss drill measured the loss of the writer region"
	drill, notJudged, err := c.newest(ctx, cc.Regions, sovereignFQDN(cc.Prior))
	if err == nil && drill == nil {
		rec.Skip(regionLossTimesID+".1", first, notJudged)
		return nil
	}
	if !checkStep(rec, regionLossTimesID, 1, first, func(ev Evidence) error {
		if err != nil {
			return err
		}
		ev["drill"], ev["lost_region"], ev["measured_by"], ev["recorded_at"] =
			drill.Drill, drill.LostRegion, drill.MeasuredBy, drill.WrittenAt
		if notJudged != "" {
			ev["newer_drill"] = notJudged
		}
		return nil
	}) {
		return nil
	}
	checkStep(rec, regionLossTimesID, 2, "the survivor's Git accepts commits within 10 minutes and lost at most 60 seconds of them", func(ev Evidence) error {
		return drill.git(ev)
	})
	for i, name := range regionLossUnmeasured {
		rec.Skip(fmt.Sprintf("%s.%d", regionLossTimesID, i+3), name, regionLossNotMeasured)
	}
	return nil
}

// newest reads the drills of the Sovereign fqdn on every region's Git server.
// It returns the newest record of a drill that measured a loss, and why a newer
// drill, or without a measured one any drill, is not judged; or an error when a
// region or a record cannot be read.
func (c regionLossTimesCheck) newest(ctx context.Context, regions []kube.Region, fqdn string) (*regionLossRecord, string, error) {
	if len(regions) < 2 {
		return nil, fmt.Sprintf("not judged: the run has %d region(s) and a region loss needs a surviving region", len(regions)), nil
	}
	if fqdn == "" {
		return nil, "", errors.New("the run did not learn the name of the Sovereign: step D0.1 recorded no sovereignFQDN")
	}
	var measured, other *regionLossRecord
	declared := false
	for _, r := range regions {
		pod, out, err := regionLossCheck{kubectl: c.kubectl}.inGitPod(ctx, r, regionLossDrills, fqdn)
		if err != nil {
			return nil, "", fmt.Errorf("region %s: reading the drills: %v", r.ID, err)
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
					return nil, "", fmt.Errorf("region %s: a drill's record does not parse: %v", r.ID, err)
				}
				newest := &other
				if rec.Phase == "recovered" {
					newest = &measured
				}
				if *newest == nil || rec.WrittenAt.After((*newest).WrittenAt) {
					*newest = rec
				}
			default:
				return nil, "", fmt.Errorf("region %s: pod %s printed %q, not a drill", r.ID, pod, line)
			}
		}
	}
	switch {
	case other != nil && (measured == nil || other.WrittenAt.After(measured.WrittenAt)):
		return measured, other.unmeasured(), nil
	case measured != nil:
		return measured, "", nil
	case declared:
		return nil, "not judged: a loss drill is declared and no region recorded it: its period has not begun, " +
			"or the log of the surviving region's Continuum names why it is refused", nil
	}
	return nil, regionLossNoDrill, nil
}

// unmeasured is the reason why a drill that measured no loss is not judged. An
// open drill records no reason of its own.
func (r *regionLossRecord) unmeasured() string {
	why := r.Reason
	if why == "" {
		why = "it has not ended; its last write is of " + r.WrittenAt.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("not judged: the newest loss drill %s is %q and measured nothing: %s", r.Drill, r.Phase, why)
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
