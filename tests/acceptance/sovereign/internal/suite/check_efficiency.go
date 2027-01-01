package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
)

// Check CMP-G27, the efficiency value of a workload equals its recomputation
// and no data is not measured (CMP-170). It reads what the installation's owner
// can read, with the session of the run and no login to a cluster: the
// compliance routes, the objects of the first region (the region the API runs
// in) from the console's API, and the metrics store of that region through
// Grafana (check_efficiency_store.go). It changes nothing on the installation
// but what the owner's sign-in to Grafana does.
//
// A workload has a value only with a day of usage, so a fresh installation has
// none. The check needs an age (NeedsAge): in a run in two parts it is judged in
// part two.
//
//  1. The Sovereign posture names the API's cluster and has the axis
//     efficiency. While its reason says the window is being read, the check
//     reads the posture again after each frame of the compliance stream (the
//     product sends a change frame of kind usage when a read lands), for
//     effWait at most; it makes no request on a timer.
//  2. It reads the Pods, ReplicaSets, Jobs, Deployments, StatefulSets and
//     DaemonSets of the region, and the product's query from Grafana's default
//     data source, the metrics store, at every hour from E-24h to E, E the last
//     whole hour at least five minutes ago: the window of E and the one before,
//     which the product shows while it reads the newer one. When the region has
//     running Pods and the store no series of any of them, it is another
//     region's store or an empty one, and the check fails.
//  3. Of the workloads whose running Pods were all created more than 25 hours
//     before E, up to effSample in order of id that the posture of scope
//     workload knows: the axis has the value floor(100 * sum min(u, r) /
//     sum max(u, r)) over every container and hour of one of the two windows
//     (u the usage, r the memory request), with subjects 1 and not measured 0,
//     when every container has a request and 24 points in it; else no value,
//     a reason and not measured 1. At least one has a value: a Sovereign
//     younger than a day has none and fails here.
//  4. Of the workloads with a running Pod created between 22 and 2 hours
//     before E, which have fewer than 24 hours of usage in either window, up
//     to effSample: no value, a reason and not measured 1, never 0 or 100.
//  5. On a run of two regions or more, the posture of each other region
//     has no value for the axis and, when it counts a workload, the reason
//     that memory usage is not delivered from that region.
const (
	effID           = "CMP-G27"
	effAxis         = "efficiency"
	effWait         = 5 * time.Minute
	effSample       = 10
	effPoints       = 24
	effReading      = "The memory usage of the last 24 hours is being read"
	effNotDelivered = "Memory usage is not delivered from this region"
	effQuery        = `max by (namespace, pod, container) (avg_over_time(container_memory_working_set_bytes{container!="",container!="POD"}[1h]))`
)

// effKinds are the kinds the check reads, by their name in the console's API.
var effKinds = []struct{ name, kind string }{{"pod", "Pod"}, {"replicaset", "ReplicaSet"}, {"job", "Job"},
	{"deployment", "Deployment"}, {"statefulset", "StatefulSet"}, {"daemonset", "DaemonSet"}}

type efficiencyCheck struct {
	now  func() time.Time
	wait time.Duration
}

func init() { RegisterCheck(efficiencyCheck{now: time.Now, wait: effWait}) }

func (efficiencyCheck) ID() string { return effID }

// NeedsAge: step 3 needs a Pod created 25 hours before E, and E is up to one hour
// and five minutes ago. The rest is for the installation, whose workloads are
// younger than its environment.
func (efficiencyCheck) NeedsAge() time.Duration { return 30 * time.Hour }

// effAxisRow is the axis efficiency of a posture.
type effAxisRow struct {
	ID          string `json:"id"`
	Value       *int   `json:"value"`
	Subjects    int    `json:"subjects"`
	NotMeasured int    `json:"notMeasured"`
	Reason      string `json:"reason"`
}

// effOutcome is the value of a workload in one window; nil: not measured.
type effOutcome = *int

func (a effAxisRow) String() string {
	v := "null"
	if a.Value != nil {
		v = strconv.Itoa(*a.Value)
	}
	return fmt.Sprintf("value %s, subjects %d, not measured %d, reason %q", v, a.Subjects, a.NotMeasured, a.Reason)
}

// errNoSubject is the answer 404 of the posture of a workload no finding names.
var errNoSubject = errors.New("the workload is not a subject")

// readEffAxis reads a posture and its axis efficiency: the cluster it names
// and the regions it lists delivered. Any answer but 200 is an error,
// errNoSubject for 404.
func readEffAxis(ctx context.Context, c *api.Client, path string) (string, []string, effAxisRow, error) {
	var p struct {
		Cluster string       `json:"cluster"`
		Axes    []effAxisRow `json:"axes"`
		Regions []struct {
			Cluster string `json:"cluster"`
			State   string `json:"state"`
		} `json:"regions"`
	}
	if r, err := getOnce(ctx, c, path, &p); err != nil {
		if r != nil && r.Status == http.StatusNotFound {
			err = errNoSubject
		}
		return "", nil, effAxisRow{}, err
	}
	var delivered []string
	for _, r := range p.Regions {
		if r.State == "delivered" {
			delivered = append(delivered, r.Cluster)
		}
	}
	for _, a := range p.Axes {
		if a.ID == effAxis {
			return p.Cluster, delivered, a, nil
		}
	}
	return p.Cluster, delivered, effAxisRow{}, fmt.Errorf("GET %s: the posture has no axis %s", path, effAxis)
}

// effRead reads the objects of effKinds in cluster from the console's API.
func effRead(ctx context.Context, cc *CheckContext, cluster string, ev Evidence) ([]effObject, error) {
	var out []effObject
	for _, k := range effKinds {
		rows, clusters, err := readRows(ctx, cc.getOnce, cc.Deploy.ID, k.name, ev)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(clusters, cluster) {
			return nil, fmt.Errorf("GET %s: the answer does not cover the cluster of the posture, but %d others", k.name, len(clusters))
		}
		for _, row := range rows {
			if row.cluster != cluster {
				continue
			}
			text, err := json.Marshal(row.Object)
			if err != nil {
				return nil, err
			}
			var o effObject
			if err := json.Unmarshal(text, &o); err != nil {
				return nil, fmt.Errorf("GET %s: %s/%s cannot be read: %v", k.name, row.Namespace(), row.Name(), err)
			}
			o.Kind = k.kind // a row need not name its kind
			out = append(out, o)
		}
	}
	return out, nil
}

// effObject is what the check reads of an object of effKinds.
type effObject struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Namespace         string    `json:"namespace"`
		Name              string    `json:"name"`
		CreationTimestamp time.Time `json:"creationTimestamp"`
		OwnerReferences   []struct {
			Kind       string `json:"kind"`
			Name       string `json:"name"`
			Controller bool   `json:"controller"`
		} `json:"ownerReferences"`
	} `json:"metadata"`
	Spec struct {
		Containers []effContainer `json:"containers"`
	} `json:"spec"`
	Status struct {
		Phase string `json:"phase"`
	} `json:"status"`
}

type effContainer struct {
	Name      string `json:"name"`
	Resources struct {
		Requests map[string]string `json:"requests"`
	} `json:"resources"`
}

// effWorkload is one workload of the region: its running Pods.
type effWorkload struct {
	id     string // <cluster>/<namespace>/<kind>/<name>, the scopeId of the workload
	pods   []effObject
	newest time.Time // the creation of its newest Pod
}

// effTopOwners groups the running Pods by their top owner: a Pod's
// controller, a ReplicaSet's Deployment, a Job's CronJob. A Pod whose chain
// reaches a controller of another kind, or an owner not listed, is left out.
func effTopOwners(cluster string, objects []effObject) []*effWorkload {
	byKey := map[string]effObject{}
	for _, o := range objects {
		byKey[o.Kind+"/"+o.Metadata.Namespace+"/"+o.Metadata.Name] = o
	}
	next := map[string]map[string]bool{"Pod": {"ReplicaSet": true, "Job": true, "StatefulSet": true, "DaemonSet": true}, "ReplicaSet": {"Deployment": true}, "Job": {"CronJob": true}}
	out := map[string]*effWorkload{}
	for _, p := range objects {
		if p.Kind != "Pod" || p.Status.Phase != "Running" {
			continue
		}
		top, ok := p, true
		for ok {
			kind, name := "", ""
			for _, r := range top.Metadata.OwnerReferences {
				if r.Controller {
					kind, name = r.Kind, r.Name
				}
			}
			if kind == "" {
				break // top is the top owner
			}
			o, listed := byKey[kind+"/"+top.Metadata.Namespace+"/"+name]
			if ok = next[top.Kind][kind] && (listed || kind == "CronJob"); ok && !listed {
				o = effObject{Kind: kind} // a CronJob is not read: it owns nothing further
				o.Metadata.Namespace, o.Metadata.Name = top.Metadata.Namespace, name
			}
			top = o
		}
		if !ok {
			continue
		}
		id := cluster + "/" + top.Metadata.Namespace + "/" + top.Kind + "/" + top.Metadata.Name
		w := out[id]
		if w == nil {
			w = &effWorkload{id: id}
			out[id] = w
		}
		w.pods = append(w.pods, p)
		if p.Metadata.CreationTimestamp.After(w.newest) {
			w.newest = p.Metadata.CreationTimestamp
		}
	}
	list := make([]*effWorkload, 0, len(out))
	for _, w := range out {
		list = append(list, w)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].id < list[j].id })
	return list
}

var effSuffixes = map[string]float64{"Ki": 1 << 10, "Mi": 1 << 20, "Gi": 1 << 30, "Ti": 1 << 40, "Pi": 1 << 50, "Ei": 1 << 60,
	"k": 1e3, "M": 1e6, "G": 1e9, "T": 1e12, "P": 1e15, "E": 1e18, "m": 1e-3}

// effBytes is a memory quantity in bytes, rounded up as the API reads it.
func effBytes(q string) (float64, bool) {
	for _, n := range []int{2, 1} {
		if f, ok := effSuffixes[q[max(len(q)-n, 0):]]; ok && len(q) > n {
			v, err := strconv.ParseFloat(q[:len(q)-n], 64)
			return math.Ceil(v * f), err == nil
		}
	}
	v, err := strconv.ParseFloat(q, 64)
	return math.Ceil(v), err == nil
}

// outcome is the value of w over the window of points that ends at end.
func (w *effWorkload) outcome(series map[[3]string]map[int64]float64, end time.Time) effOutcome {
	var num, den float64
	for _, p := range w.pods {
		for _, c := range p.Spec.Containers {
			r, ok := effBytes(c.Resources.Requests["memory"])
			if !ok || r <= 0 {
				return nil
			}
			points := series[[3]string{p.Metadata.Namespace, p.Metadata.Name, c.Name}]
			for i := range effPoints {
				v, ok := points[end.Add(-time.Duration(effPoints-1-i)*time.Hour).Unix()]
				if !ok {
					return nil
				}
				num, den = num+min(v, r), den+max(v, r)
			}
		}
	}
	if den == 0 {
		return nil
	}
	v := int(math.Floor(100 * num / den))
	return &v
}

// effMatches says whether the axis of a workload is one of the outcomes.
func effMatches(a effAxisRow, outcomes ...effOutcome) bool {
	for _, o := range outcomes {
		switch {
		case o != nil && a.Value != nil && *a.Value == *o && a.Subjects == 1 && a.NotMeasured == 0:
			return true
		case o == nil && a.Value == nil && a.Reason != "" && a.Subjects == 0 && a.NotMeasured == 1:
			return true
		}
	}
	return false
}

func effText(o effOutcome) string {
	if o == nil {
		return "not measured"
	}
	return strconv.Itoa(*o)
}

func (c efficiencyCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	region := cc.Regions[0]
	streamCtx, closeStream := context.WithCancel(ctx)
	defer closeStream()
	var cluster string
	var delivered []string
	if !checkStep(rec, effID, 1, "the Sovereign posture has the axis efficiency, read for a window (GET .../compliance/posture and .../stream)", func(ev Evidence) error {
		frames, err := openStream(streamCtx, cc.API, base+"/stream")
		if err != nil {
			return err
		}
		n, err := onFrames(frames, c.wait, true, func(frame string) (bool, string, error) {
			cl, regions, a, err := readEffAxis(ctx, cc.API, base+"/posture")
			if err != nil {
				return false, "", err
			}
			cluster, delivered, ev["axis"] = cl, regions, a.String()
			switch {
			case cl == "":
				return false, "", errors.New("the Sovereign posture names no cluster")
			case a.Value != nil && a.Subjects == 0, a.Value == nil && a.Reason == "", a.NotMeasured > 0 && a.Reason == "":
				return false, "", fmt.Errorf("the axis efficiency of the Sovereign has %s", a)
			}
			return a.Reason != effReading, "the axis efficiency of the Sovereign: " + a.String(), nil
		})
		ev["frames_read"] = n
		return err
	}) {
		return nil
	}
	end := c.now().Add(-5 * time.Minute).Truncate(time.Hour)
	var workloads []*effWorkload
	var series map[[3]string]map[int64]float64
	ok := checkStep(rec, effID, 2, "the objects of region "+region.ID+" and the memory usage of its store from E-24h to E are read", func(ev Evidence) error {
		objects, err := effRead(ctx, cc, cluster, ev)
		if err != nil {
			return err
		}
		workloads = effTopOwners(cluster, objects)
		grafana, err := openGrafana(ctx, cc.API, ev)
		if err != nil {
			return err
		}
		if series, err = grafana.series(ctx, end.Add(-effPoints*time.Hour), end); err != nil {
			return err
		}
		running, known := 0, 0
		for _, w := range workloads {
			for _, p := range w.pods {
				running++
				if slices.ContainsFunc(p.Spec.Containers, func(c effContainer) bool {
					return len(series[[3]string{p.Metadata.Namespace, p.Metadata.Name, c.Name}]) > 0
				}) {
					known++
				}
			}
		}
		ev["end"], ev["workloads"], ev["series"] = end.UTC().Format(time.RFC3339), len(workloads), len(series)
		ev["running_pods"], ev["running_pods_with_usage"] = running, known
		if running > 0 && known == 0 {
			return fmt.Errorf("the metrics store has %d series and none of the %d running Pods of region %s", len(series), running, region.ID)
		}
		return nil
	})
	// compare is steps 3 and 4: the axis of each workload of the sample is one of its two outcomes.
	compare := func(ev Evidence, sample []*effWorkload) (int, error) {
		valued, compared := 0, []string{}
		for _, w := range sample {
			path := base + "/posture?scope=workload&scopeId=" + url.QueryEscape(w.id)
			_, _, a, err := readEffAxis(ctx, cc.API, path)
			switch {
			case errors.Is(err, errNoSubject):
				continue
			case err != nil:
				return valued, err
			}
			now, before := w.outcome(series, end), w.outcome(series, end.Add(-time.Hour))
			if !effMatches(a, now, before) {
				return valued, fmt.Errorf("the axis efficiency of %s has %s; the recomputation is %s for the window of E and %s for the one before", w.id, a, effText(now), effText(before))
			}
			if a.Value != nil {
				valued++
			}
			if compared = append(compared, w.id+": "+a.String()); len(compared) == effSample {
				break
			}
		}
		ev["compared"] = compared
		return valued, nil
	}
	ok = ok && checkStep(rec, effID, 3, "the value of each workload of a full day equals its recomputation over the window", func(ev Evidence) error {
		var old []*effWorkload
		for _, w := range workloads {
			if w.newest.Before(end.Add(-25 * time.Hour)) {
				old = append(old, w)
			}
		}
		valued, err := compare(ev, old)
		if err == nil && valued == 0 {
			err = fmt.Errorf("none of the %d workloads older than a day has a value of the axis efficiency", len(old))
		}
		return err
	})
	ok = ok && checkStep(rec, effID, 4, "a workload with less than a day of usage has no value and a reason, never 0 or 100", func(ev Evidence) error {
		var young []*effWorkload
		for _, w := range workloads {
			if w.newest.After(end.Add(-22*time.Hour)) && w.newest.Before(end.Add(-2*time.Hour)) {
				young = append(young, w)
			}
		}
		_, err := compare(ev, young)
		return err
	})
	if ok && len(cc.Regions) > 1 {
		checkStep(rec, effID, 5, "the posture of each other region has no value of the axis efficiency, its usage not delivered", func(ev Evidence) error {
			others, want := []string{}, len(cc.Regions)-1
			for _, r := range delivered {
				if r == cluster {
					continue
				}
				_, _, a, err := readEffAxis(ctx, cc.API, base+"/posture?region="+url.QueryEscape(r))
				switch {
				case err != nil:
					return err
				case a.Value != nil || a.Subjects != 0 || a.NotMeasured > 0 && a.Reason != effNotDelivered:
					return fmt.Errorf("the axis efficiency of region %s has %s, want no value with the reason %q", r, a, effNotDelivered)
				}
				if cc.Workload != nil && r == cc.Deploy.ID+"-"+cc.Workload.Region.ID {
					want++ // it stands for no other region
				}
				others = append(others, r+": "+a.String())
			}
			ev["regions"] = others
			if len(others) < want {
				return fmt.Errorf("the posture lists %d other regions delivered on a run of %d regions", len(others), len(cc.Regions))
			}
			return nil
		})
	}
	return nil
}
