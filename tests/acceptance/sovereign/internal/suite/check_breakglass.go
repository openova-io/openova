package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CMP-G30, a break-glass write made through the API raises the
// region's count by push (CMP-152). The write is made in the first region of
// the run, the region the API runs in, whose cluster route R18 lists first:
//
//  1. Route R18 answers a number of break-glass uses for every region and
//     for the uses whose region is not known, and the time it counts them
//     from; a number not known fails with its reason.
//  2. The compliance stream is open.
//  3. A namespace of the check is created with kubectl, which is no use of
//     the API, and the API applies one ConfigMap in it with a break-glass
//     reason (POST .../k8s/apply): one break-glass write.
//  4. A frame of kind break-glass names the cluster of the region, with no
//     request made while waiting.
//  5. Route R18, read after a frame, counts one use more in that region,
//     never two: a write is one use, its intent and its result together.
//  6. The namespace is deleted.
//
// It makes no request on a timer.
const (
	breakGlassID     = "CMP-G30"
	breakGlassKind   = "break-glass" // the kind of the change frame of a use
	breakGlassMap    = "cmp-g30"
	breakGlassReason = "Acceptance check CMP-G30: one break-glass write of a ConfigMap in a namespace of its own"
	breakGlassWait   = 120 * time.Second
)

// breakGlassUses is a number of uses as route R18 answers it: null when not
// known, with the reason.
type breakGlassUses struct {
	Uses   *int   `json:"uses"`
	Reason string `json:"reason"`
}

// breakGlassAnswer is what the check reads of route R18.
type breakGlassAnswer struct {
	Items []struct {
		Cluster    string          `json:"cluster"`
		BreakGlass *breakGlassUses `json:"breakGlass"`
	} `json:"items"`
	BreakGlass *struct {
		Since          *time.Time     `json:"since"`
		RegionNotKnown breakGlassUses `json:"regionNotKnown"`
	} `json:"breakGlass"`
}

// known returns the uses of each region of the answer by its cluster, or why
// one of them, or the time they are counted from, is not known.
func (a breakGlassAnswer) known() (map[string]int, error) {
	if a.BreakGlass == nil {
		return nil, errors.New("R18 answers no break-glass uses")
	}
	if len(a.Items) == 0 {
		return nil, errors.New("R18 lists no region")
	}
	number := func(of string, u *breakGlassUses) (int, error) {
		switch {
		case u == nil:
			return 0, fmt.Errorf("R18 answers no break-glass uses of %s", of)
		case u.Uses == nil:
			return 0, fmt.Errorf("the break-glass uses of %s are not known: %s", of, u.Reason)
		case *u.Uses < 0 || u.Reason != "":
			return 0, fmt.Errorf("the break-glass uses of %s are %d with the reason %q", of, *u.Uses, u.Reason)
		}
		return *u.Uses, nil
	}
	uses := map[string]int{}
	for _, it := range a.Items {
		n, err := number("region "+it.Cluster, it.BreakGlass)
		if err != nil {
			return nil, err
		}
		uses[it.Cluster] = n
	}
	if _, err := number("no known region", &a.BreakGlass.RegionNotKnown); err != nil {
		return nil, err
	}
	if a.BreakGlass.Since == nil {
		return nil, errors.New("R18 counts the break-glass uses from a time it does not name")
	}
	return uses, nil
}

// breakGlassFrame reports whether the data of a frame of the compliance
// stream is a change of kind break-glass in cluster.
func breakGlassFrame(data, cluster string) bool {
	var f struct {
		Cluster string   `json:"cluster"`
		Kinds   []string `json:"kinds"`
	}
	return json.Unmarshal([]byte(data), &f) == nil && f.Cluster == cluster && slices.Contains(f.Kinds, breakGlassKind)
}

type breakGlassCheck struct {
	kubectl kubectlFunc
	wait    time.Duration // the longest wait for a frame
}

func init() { RegisterCheck(breakGlassCheck{kubectl: kube.Region.Run, wait: breakGlassWait}) }

func (breakGlassCheck) ID() string { return breakGlassID }

// readUses reads route R18 and returns its uses by cluster.
func readUses(ctx context.Context, c *api.Client, base string) (breakGlassAnswer, map[string]int, error) {
	var a breakGlassAnswer
	if _, err := c.Get(ctx, base+"/clusters", &a); err != nil {
		return a, nil, err
	}
	uses, err := a.known()
	return a, uses, err
}

func (c breakGlassCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	region := cc.Regions[0]
	ns := "cmp-g30-" + strings.ToLower(NewRunID(time.Now()))
	streamCtx, closeStream := context.WithCancel(ctx)
	defer closeStream()
	var cluster string
	var before int
	var frames <-chan string

	if !checkStep(rec, breakGlassID, 1, "route R18 answers a number of break-glass uses for every region and for no known region, and the time it counts from (GET .../compliance/clusters)", func(ev Evidence) error {
		a, uses, err := readUses(ctx, cc.API, base)
		if err != nil {
			return err
		}
		cluster, before = a.Items[0].Cluster, uses[a.Items[0].Cluster]
		ev["cluster"], ev["uses"], ev["since"] = cluster, uses, a.BreakGlass.Since
		return nil
	}) {
		return nil
	}
	if !checkStep(rec, breakGlassID, 2, "the compliance stream is open (GET .../compliance/stream)", func(Evidence) error {
		var err error
		frames, err = openStream(streamCtx, cc.API, base+"/stream")
		return err
	}) {
		return nil
	}
	created := false
	ok := checkStep(rec, breakGlassID, 3, "the API applies a ConfigMap in a namespace of the check with a break-glass reason (POST /api/v1/sovereigns/{id}/k8s/apply)", func(ev Evidence) error {
		if _, err := c.kubectl(region, ctx, nil, "create", "namespace", ns); err != nil {
			return err
		}
		created = true
		ev["namespace"] = ns
		path := strings.TrimSuffix(base, "/compliance") + "/k8s/apply"
		doc := fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s\n  namespace: %s\ndata:\n  check: %s\n", breakGlassMap, ns, breakGlassID)
		res, err := cc.API.Do(ctx, http.MethodPost, path, map[string]string{"yaml": doc, "reason": breakGlassReason})
		if err != nil {
			return err
		}
		if res.Status != http.StatusOK {
			return fmt.Errorf("POST %s: HTTP %d %s", path, res.Status, api.Snippet(res.Body))
		}
		return nil
	})
	ok = ok && checkStep(rec, breakGlassID, 4, "a frame of kind break-glass names the cluster "+cluster+", with no request made while waiting", func(ev Evidence) error {
		start := time.Now()
		n, err := onFrames(frames, c.wait, false, func(frame string) (bool, string, error) {
			return breakGlassFrame(frame, cluster), "no frame of kind break-glass named the cluster " + cluster, nil
		})
		ev["frames_read"], ev["waited_seconds"] = n, time.Since(start).Round(100*time.Millisecond).Seconds()
		return err
	})
	if ok {
		checkStep(rec, breakGlassID, 5, "route R18 counts one use more in the cluster "+cluster+", never two", func(ev Evidence) error {
			_, err := onFrames(frames, c.wait, true, func(string) (bool, string, error) {
				_, uses, err := readUses(ctx, cc.API, base)
				if err != nil {
					return false, "", err
				}
				after := uses[cluster]
				ev["before"], ev["after"] = before, after
				if after > before+1 {
					return false, "", fmt.Errorf("one break-glass write raised the uses of %s from %d to %d: a write is one use", cluster, before, after)
				}
				return after == before+1, fmt.Sprintf("the uses of %s are %d, %d before the write", cluster, after, before), nil
			})
			return err
		})
	}
	if !created {
		return nil
	}
	checkStep(rec, breakGlassID, 6, "the namespace of the check is deleted", func(Evidence) error {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_, err := c.kubectl(region, cleanup, nil, "delete", "namespace", ns, "--wait=false", "--ignore-not-found")
		return err
	})
	return nil
}
