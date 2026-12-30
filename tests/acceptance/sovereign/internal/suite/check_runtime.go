package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CMP-G16, a runtime detection arrives by push (CMP-101). The check
// starts one bare Pod in the first region, the region the API runs in, that
// reads /etc/shadow with the runtime sensor's own image (which has cat): the
// sensor reports the rule "Read sensitive file untrusted" on that Pod, its
// side-car publishes the event to the NATS of the region, and the API reads
// it from the stream. Within 120 seconds a change frame of kind runtime must
// arrive on the open compliance stream, and route R13 must list an open
// finding of that rule whose subject is the Pod. The rule is matched with the
// Pod, not any finding of the Pod: a kind node reports other rules on every
// Pod start (lab test CMP-S2). No row of R13 may have a key other than those
// of a runtime row: every field of the event but the kept ones is dropped.
//
// On a run with the capability multi-region, the detections of the second
// region do not reach the API, whose NATS has no link to that region's: R13
// lists every cluster other than the API's own as not delivered, and the
// posture of such a cluster (the region filter of the posture route, CMP-150)
// answers with no number for the axis runtime and the reason that its
// detections are not delivered; a refused request fails.
//
// The run leaves no open finding behind: it deletes the namespace of the Pod,
// and the product closes the findings of a namespace that no longer exists
// (rule R; the other way, a waiver that makes the finding expected, the
// decision routes refuse for a runtime rule). After a change frame of kind
// runtime, R13 must list no finding of that namespace.
// The check makes no request on a timer: while it waits it reads the stream,
// and it reads R13 again only after a frame arrived.
const (
	runtimeID           = "CMP-G16"
	runtimeTrigger      = "shadow-reader"
	runtimeRule         = "Read sensitive file untrusted"
	runtimeSensorNS     = "falco"
	runtimeSensorDS     = "falco"
	runtimeWait         = 120 * time.Second
	runtimeMultiCap     = "multi-region"
	runtimeAxis         = "runtime"
	runtimeNotDelivered = "Runtime detections are not delivered from the regions in view" // the reason of the axis of a cluster not delivered
)

// runtimeManifest is the trigger as JSON: a bare Pod of the namespace %q,
// which is not the namespace of an Organization, with the image %q. It reads
// /etc/shadow once and ends. It satisfies the policies that enforce after
// hand-over (labels of Flux, probes, requests), as the seed of CMP-G01 does.
const runtimeManifest = `{"apiVersion": "v1", "kind": "Pod",
  "metadata": {"name": "shadow-reader", "namespace": %q, "labels": {
    "app.kubernetes.io/managed-by": "flux", "kustomize.toolkit.fluxcd.io/name": "cmp-gate", "policy.cilium.io/enforced": "true"}},
  "spec": {"restartPolicy": "Never", "containers": [{"name": "reader", "image": %q, "command": ["cat", "/etc/shadow"],
    "livenessProbe": {"tcpSocket": {"port": 8080}}, "readinessProbe": {"tcpSocket": {"port": 8080}},
    "resources": {"requests": {"cpu": "10m", "memory": "16Mi"}}}]}}`

// The keys of a row of route R13 and of one of its events.
var (
	runtimeRowKeys   = []string{"events", "firstSeen", "last", "lastSeen", "organization", "priority", "rule", "runsAs", "state", "subject", "unattributed"}
	runtimeEventKeys = []string{"evtType", "fdName", "procName", "time"}
)

type runtimeCheck struct {
	kubectl kubectlFunc
	wait    time.Duration // the longest wait for the finding
}

func init() { RegisterCheck(runtimeCheck{kubectl: kube.Region.Run, wait: runtimeWait}) }

func (runtimeCheck) ID() string { return runtimeID }

// runtimeAnswer is route R13 as the check reads it: the rows as objects, so
// that a key no runtime row has is seen; Known false: the API does not know
// the findings now, and items may be null.
type runtimeAnswer struct {
	Items        []map[string]any `json:"items"`
	Known        *bool            `json:"known"`
	Reason       string           `json:"reason"`
	NotDelivered []string         `json:"notDelivered"`
}

func readRuntime(ctx context.Context, c *api.Client, base string) (runtimeAnswer, error) {
	var a runtimeAnswer
	_, err := c.Get(ctx, base+"/runtime", &a)
	switch {
	case err != nil:
	case a.Known == nil:
		err = errors.New("GET .../compliance/runtime: the answer does not say whether the findings are known")
	case *a.Known && a.Items == nil:
		err = errors.New("GET .../compliance/runtime: the answer has no list items")
	}
	return a, err
}

// triggerRow returns the open row of the rule on the trigger Pod of the cluster and namespace, or nil.
// The Pod exists while it is read, so its row is attributed.
func triggerRow(a runtimeAnswer, cluster, ns string) map[string]any {
	for _, it := range a.Items {
		s, _ := it["subject"].(map[string]any)
		if it["rule"] == runtimeRule && it["state"] == "open" && it["unattributed"] == false && s["cluster"] == cluster && s["namespace"] == ns && s["kind"] == "Pod" && s["name"] == runtimeTrigger {
			return it
		}
	}
	return nil
}

// isRuntimeChange reports whether a frame is a change frame of kind runtime.
func isRuntimeChange(frame string) bool {
	var f struct {
		Kinds []string `json:"kinds"`
	}
	return json.Unmarshal([]byte(frame), &f) == nil && contains(f.Kinds, "runtime")
}

// keysOf returns the sorted keys of an object.
func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// strayKeys names every row of R13, and every event of a row, whose keys are
// not exactly those of a runtime row and of an event.
func strayKeys(a runtimeAnswer) []string {
	var out []string
	for i, it := range a.Items {
		if k := keysOf(it); !reflect.DeepEqual(k, runtimeRowKeys) {
			out = append(out, fmt.Sprintf("row %d has the keys %v", i, k))
		}
		events, _ := it["last"].([]any)
		for j, e := range events {
			m, _ := e.(map[string]any)
			if k := keysOf(m); !reflect.DeepEqual(k, runtimeEventKeys) {
				out = append(out, fmt.Sprintf("event %d of row %d has the keys %v", j, i, k))
			}
		}
	}
	return out
}

func (c runtimeCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	region := cc.Regions[0]
	ns := "cmp-gate-" + strings.ToLower(NewRunID(time.Now()))
	streamCtx, closeStream := context.WithCancel(ctx)
	defer closeStream()
	var cluster string
	var frames <-chan string

	if !checkStep(rec, runtimeID, 1, "the API names its own cluster and the compliance stream is open (GET .../compliance/posture and .../stream)", func(ev Evidence) error {
		var p posturePosture
		if _, err := cc.API.Get(ctx, base+"/posture", &p); err != nil {
			return err
		}
		if cluster = p.Cluster; cluster == "" {
			return errors.New("the Sovereign posture names no cluster")
		}
		ev["cluster"] = cluster
		frames, err = openStream(streamCtx, cc.API, base+"/stream")
		return err
	}) {
		return nil
	}
	created, listed := false, false // the namespace is created; R13 listed the finding
	ok := checkStep(rec, runtimeID, 2, "the Pod "+runtimeTrigger+", which reads /etc/shadow with the sensor's image, starts in region "+region.ID, func(ev Evidence) error {
		out, err := c.kubectl(region, ctx, nil, "-n", runtimeSensorNS, "get", "daemonset", runtimeSensorDS,
			"-o", `jsonpath={.spec.template.spec.containers[?(@.name=="falco")].image}`)
		image := strings.TrimSpace(string(out))
		if err == nil && image == "" {
			err = errors.New("the DaemonSet " + runtimeSensorNS + "/" + runtimeSensorDS + " has no container falco: the trigger has no image")
		}
		if err != nil {
			return err
		}
		ev["namespace"], ev["image"] = ns, image
		if _, err := c.kubectl(region, ctx, nil, "create", "namespace", ns); err != nil {
			return err
		}
		created = true
		_, err = c.kubectl(region, ctx, strings.NewReader(fmt.Sprintf(runtimeManifest, ns, image)), "-n", ns, "apply", "-f", "-")
		return err
	})
	var answer runtimeAnswer
	ok = ok && checkStep(rec, runtimeID, 3, fmt.Sprintf("within %s a change frame of kind runtime arrives and R13 lists an open finding of the rule %q on the Pod", c.wait, runtimeRule), func(ev Evidence) error {
		start, pushed := time.Now(), false
		n, err := onFrames(frames, c.wait, false, func(frame string) (bool, string, error) {
			pushed = pushed || isRuntimeChange(frame)
			a, err := readRuntime(ctx, cc.API, base)
			if err != nil {
				return false, "", err
			}
			answer = a
			row := triggerRow(a, cluster, ns)
			if row != nil {
				ev["row"], listed = row, true
			}
			known := *a.Known
			return pushed && known && row != nil, fmt.Sprintf("a change frame of kind runtime arrived: %t; R13 lists the finding: %t (%d rows); the findings are known: %t %s", pushed, row != nil, len(a.Items), known, a.Reason), nil
		})
		ev["frames_read"], ev["waited_seconds"] = n, math.Round(time.Since(start).Seconds()*10)/10
		return err
	})
	ok = ok && checkStep(rec, runtimeID, 4, "no row of R13 has a key other than those of a runtime row", func(ev Evidence) error {
		// Step 5 runs only on a run of two regions or more with the capability multi-region.
		ev["rows"], ev["multi_region"] = len(answer.Items), cc.Caps[runtimeMultiCap] && len(cc.Regions) > 1
		if stray := strayKeys(answer); len(stray) > 0 {
			return errors.New(strings.Join(stray, "; "))
		}
		return nil
	})
	if ok && cc.Caps[runtimeMultiCap] && len(cc.Regions) > 1 {
		checkStep(rec, runtimeID, 5, "R13 lists every other cluster as not delivered, and the posture of each answers with no number for the axis runtime, its detections not delivered", func(ev Evidence) error {
			others := []string{}
			for _, x := range answer.NotDelivered {
				if x == cluster {
					return fmt.Errorf("R13 lists the API's own cluster %s as not delivered", cluster)
				}
				others = append(others, x)
			}
			ev["not_delivered"] = others
			if len(others) < len(cc.Regions)-1 {
				return fmt.Errorf("R13 lists %d clusters as not delivered (%v) on a run of %d regions", len(others), others, len(cc.Regions))
			}
			for _, x := range others {
				v, reason, err := runtimeAxisValue(ctx, cc.API, base+"/posture?region="+url.QueryEscape(x))
				switch {
				case err != nil:
					return err
				case v != nil:
					return fmt.Errorf("the posture of %s gives the axis runtime the number %v: a region not delivered is counted", x, v)
				case reason != runtimeNotDelivered:
					return fmt.Errorf("the posture of %s gives the axis runtime no number with the reason %q, not %q", x, reason, runtimeNotDelivered)
				}
			}
			return nil
		})
	}
	if created {
		checkStep(rec, runtimeID, 6, "the namespace of the Pod is deleted, and after a change frame of kind runtime R13 lists no finding of it", func(ev Evidence) error {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			defer cancel()
			if _, err := c.kubectl(region, cleanup, nil, "delete", "namespace", ns, "--ignore-not-found", "--timeout=90s"); err != nil || !listed {
				return err // a finding that never arrived is dropped when it does: its namespace no longer exists
			}
			n, err := onFrames(frames, c.wait, false, func(frame string) (bool, string, error) {
				a, err := readRuntime(cleanup, cc.API, base)
				if err != nil {
					return false, "", err
				}
				left := 0
				for _, it := range a.Items {
					if s, _ := it["subject"].(map[string]any); s["cluster"] == cluster && s["namespace"] == ns {
						left++
					}
				}
				return isRuntimeChange(frame) && left == 0, fmt.Sprintf("R13 lists %d findings of the deleted namespace %s", left, ns), nil
			})
			ev["frames_read"] = n
			return err
		})
	}
	return nil
}

// runtimeAxisValue reads a posture and returns the value and the reason of
// its axis runtime. Only the product's own answer counts: a refused request
// (any status but 200) is an error, never "no number".
func runtimeAxisValue(ctx context.Context, c *api.Client, path string) (any, string, error) {
	var p struct {
		Axes []struct {
			ID     string `json:"id"`
			Value  any    `json:"value"`
			Reason string `json:"reason"`
		} `json:"axes"`
	}
	if _, err := c.Get(ctx, path, &p); err != nil {
		return nil, "", err
	}
	for _, a := range p.Axes {
		if a.ID == runtimeAxis {
			return a.Value, a.Reason, nil
		}
	}
	return nil, "", fmt.Errorf("GET %s: the posture has no axis %s", path, runtimeAxis)
}
