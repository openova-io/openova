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

// Check CMP-G31, the access counts equal the grant, target and session
// objects (CMP-155). Route R18 answers, for the cluster of each region, three
// access signals counted from the access kinds of bp-guacamole: the grants
// active now, the targets whose policy requires no approval, and the findings
// of session reviews that carry no disposition. The check reads them in the
// first region of the run, the region the API runs in:
//
//  1. Route R18 answers the three access signals of the cluster the posture
//     names.
//  2. Each signal is counted and equals the count of the AccessGrant,
//     AccessTarget and AccessSession objects of the region, read with kubectl
//     and counted by the same rules: a grant counts when its phase is Active,
//     it is not suspended and now lies in its window; a target when its policy
//     says approval.required false; a session by its findings without a
//     disposition. A signal not known fails with its reason. The read model
//     follows the cluster through its informers: both are read again until
//     they agree or the wait ends, and so is a read of either that fails, and
//     a kind the region does not serve yet while its Blueprint installs. The
//     step records the reason of every read it read again.
//
// A region that serves the three kinds and holds none of their objects
// measures nothing and fails at once, so the check stays expected-fail until a
// conformance Sovereign holds access objects.
const (
	accessCountsID   = "CMP-G31"
	accessCountsPoll = 5 * time.Second
)

// errAccessNothingMeasured ends step 2 at once: reading again measures nothing
// more in a region that serves the access kinds and holds none of them.
var errAccessNothingMeasured = errors.New("nothing was measured")

// The access kinds as kubectl reads them, in the order of the signals.
var accessResources = []struct{ signal, resource string }{
	{"grantsActive", "accessgrants.access.openova.io"},
	{"targetsNoApproval", "accesstargets.access.openova.io"},
	{"findingsUndisposed", "accesssessions.access.openova.io"},
}

// accessSignal is one access signal as route R18 answers it.
type accessSignal struct {
	State  string `json:"state"`
	Count  *int   `json:"count"`
	Reason string `json:"reason"`
}

// accessRow is what the check reads of a region of route R18.
type accessRow struct {
	Cluster string                   `json:"cluster"`
	Access  map[string]*accessSignal `json:"access"`
}

type accessCountsCheck struct {
	kubectl kubectlFunc
	wait    time.Duration // the longest wait for the read model to agree with the objects
	poll    time.Duration // the pause between two reads of the wait
	now     func() time.Time
	sleep   func(ctx context.Context, d time.Duration) error // a pause of the wait; a test advances its clock instead
}

func init() {
	RegisterCheck(accessCountsCheck{kubectl: kube.Region.Run, wait: complianceWait, poll: accessCountsPoll, now: time.Now, sleep: func(ctx context.Context, d time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
			return nil
		}
	}})
}

func (accessCountsCheck) ID() string { return accessCountsID }

func (c accessCountsCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	region := cc.Regions[0]
	var cluster string
	read := func() (map[string]*accessSignal, error) {
		var a struct {
			Items []accessRow `json:"items"`
		}
		if _, err := cc.API.Get(ctx, base+"/clusters", &a); err != nil {
			return nil, err
		}
		for _, it := range a.Items {
			if it.Cluster != cluster {
				continue
			}
			for _, r := range accessResources {
				if it.Access[r.signal] == nil {
					return nil, fmt.Errorf("R18 answers no access signal %s for cluster %s", r.signal, cluster)
				}
			}
			return it.Access, nil
		}
		return nil, fmt.Errorf("R18 lists no cluster %s", cluster)
	}
	if !checkStep(rec, accessCountsID, 1, "route R18 answers the three access signals of the cluster of region "+region.ID+" (GET .../compliance/posture, GET .../compliance/clusters)", func(ev Evidence) error {
		var p posturePosture
		if _, err := cc.API.Get(ctx, base+"/posture", &p); err != nil {
			return err
		}
		if cluster = p.Cluster; cluster == "" {
			return errors.New("the Sovereign posture names no cluster")
		}
		signals, err := read()
		ev["cluster"], ev["access"] = cluster, signals
		return err
	}) {
		return nil
	}
	// agree reads R18 and the objects once and compares the signals with them.
	agree := func(ev Evidence) error {
		signals, err := read()
		if err != nil {
			return err
		}
		counts, objects, err := c.count(ctx, region, c.now())
		if err != nil {
			return err
		}
		if objects == 0 {
			return fmt.Errorf("%w: region %s has no AccessGrant, AccessTarget or AccessSession object", errAccessNothingMeasured, region.ID)
		}
		var wrong []string
		for _, r := range accessResources {
			if s := signals[r.signal]; s.State != "counted" || s.Count == nil || *s.Count != counts[r.signal] {
				wrong = append(wrong, fmt.Sprintf("the signal %s answers %s %v %q; the %s count %d", r.signal, s.State, accessValue(s.Count), s.Reason, r.resource, counts[r.signal]))
			}
		}
		ev["access"], ev["objects"], ev["counts"] = signals, objects, counts
		return errors.Join(errorsOf(wrong)...)
	}
	checkStep(rec, accessCountsID, 2, "each access signal of R18 equals the count of the AccessGrant, AccessTarget and AccessSession objects of region "+region.ID, func(ev Evidence) error {
		deadline := c.now().Add(c.wait)
		var again []string // the reasons of the reads that were read again
		for reads := 1; ; reads++ {
			err := agree(ev)
			ev["reads"] = reads
			left := deadline.Sub(c.now())
			if err == nil || errors.Is(err, errAccessNothingMeasured) || left <= 0 {
				return err
			}
			again = append(again, err.Error())
			ev["readAgain"] = again
			if serr := c.sleep(ctx, min(left, c.poll)); serr != nil {
				return errors.Join(err, serr)
			}
		}
	})
	return nil
}

// accessValue is a count for a message: the number, or null.
func accessValue(n *int) any {
	if n == nil {
		return "null"
	}
	return *n
}

// count reads the access objects of region r and counts each signal at now,
// with the number of objects read. A kind the region does not serve fails this
// read only: its Blueprint may still install it, so the wait reads again.
func (c accessCountsCheck) count(ctx context.Context, r kube.Region, now time.Time) (map[string]int, int, error) {
	counts, objects := map[string]int{}, 0
	for _, res := range accessResources {
		out, err := c.kubectl(r, ctx, nil, "get", res.resource, "-A", "-o", "json")
		if err != nil {
			if strings.Contains(err.Error(), notServed) {
				return nil, 0, fmt.Errorf("region %s does not serve %s", r.ID, res.resource)
			}
			return nil, 0, fmt.Errorf("[%s] the %s: %v", r.ID, res.resource, err)
		}
		var l kube.List
		if err := json.Unmarshal(out, &l); err != nil {
			return nil, 0, fmt.Errorf("[%s] the %s are not JSON: %v", r.ID, res.resource, err)
		}
		objects += len(l.Items)
		for _, o := range l.Items {
			counts[res.signal] += accessCountOf(res.signal, o, now)
		}
	}
	return counts, objects, nil
}

// accessCountOf is what object o adds to signal at now.
func accessCountOf(signal string, o kube.Object, now time.Time) int {
	switch signal {
	case "grantsActive":
		start, errStart := time.Parse(time.RFC3339, o.Str("spec", "window", "notBefore"))
		end, errEnd := time.Parse(time.RFC3339, o.Str("spec", "window", "notAfter"))
		if o.Str("status", "phase") == "Active" && o.Get("spec", "suspended") != true &&
			errStart == nil && errEnd == nil && !now.Before(start) && now.Before(end) {
			return 1
		}
	case "targetsNoApproval":
		if o.Get("spec", "policy", "approval", "required") == false {
			return 1
		}
	case "findingsUndisposed":
		n := 0
		for _, f := range o.Objects("status", "review", "findings") {
			if f.Get("disposition") == nil {
				n++
			}
		}
		return n
	}
	return 0
}
