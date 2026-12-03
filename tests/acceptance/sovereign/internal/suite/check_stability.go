package suite

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CMP-G19, a crash-looping seed fails the stability check (CMP-114). In
// the first region, the region the API runs in:
//
//  1. The model default names the three checks of CMP-114: stable-7d,
//     certificate-valid and gitops-in-sync. The last two are proven by unit
//     tests only; the evidence of the check notes it.
//  2. The stream is open and the Sovereign posture names its cluster.
//  3. The seed cmp-crash is applied in a new namespace cmp-gate-<run id>: the
//     seed of CMP-G01 with one replica and the command /cmp-no-such-binary,
//     so its one container never starts and the kubelet holds it in a crash
//     loop.
//  4. Within 240 seconds the subject route of the Deployment cmp-crash
//     reports stable-7d fail, with a Pod of the seed as its evidence. The
//     check makes no request on a timer: it reads the route after a frame.
//  5. The namespace of the seed is deleted.
const stabilityID = "CMP-G19"

const (
	crashSeed   = "cmp-crash"
	crashWait   = 240 * time.Second
	checkStable = "stable-7d"
)

// stabilityChecks are the checks of CMP-114.
var stabilityChecks = []string{checkStable, "certificate-valid", "gitops-in-sync"}

// crashManifest is the seed of CMP-G01 renamed cmp-crash, with one replica
// and a command that is not in the image.
var crashManifest = strings.NewReplacer(`"cmp-bad"`, `"`+crashSeed+`"`, `"replicas": 0`, `"replicas": 1`,
	`{"name": "main", "image": %q,`, `{"name": "main", "image": %q, "command": ["/cmp-no-such-binary"],`).Replace(seedManifest)

type stabilityCheck struct {
	kubectl kubectlFunc
	wait    time.Duration // the longest wait for the verdict
}

func init() { RegisterCheck(stabilityCheck{kubectl: kube.Region.Run, wait: crashWait}) }

func (stabilityCheck) ID() string { return stabilityID }

// stableFinding is the row of stable-7d on the subject route of the seed.
type stableFinding struct {
	Check          string                                  `json:"check"`
	ReportedResult string                                  `json:"reportedResult"`
	Message        string                                  `json:"message"`
	Evidence       *struct{ Kind, Namespace, Name string } `json:"evidence"`
}

// crashFinding reads the row of stable-7d of the Deployment cmp-crash; found
// is false while the route answers 404 or lists no such row.
func crashFinding(ctx context.Context, c *api.Client, base, cluster, ns string) (found bool, row stableFinding, err error) {
	var body struct {
		Findings []stableFinding `json:"findings"`
	}
	p := base + "/subjects/" + url.PathEscape(cluster) + "/" + url.PathEscape(ns) + "/Deployment/" + crashSeed
	res, err := c.Get(ctx, p, &body)
	if res != nil && res.Status == http.StatusNotFound {
		return false, row, nil // the API has no finding of the seed yet
	}
	if err != nil {
		return false, row, err
	}
	for _, f := range body.Findings {
		if f.Check == checkStable {
			return true, f, nil
		}
	}
	return false, row, nil
}

func (c stabilityCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	base, err := complianceBase(cc)
	if err != nil {
		return err
	}
	region := cc.Regions[0]
	ns := "cmp-gate-" + strings.ToLower(NewRunID(time.Now()))
	streamCtx, closeStream := context.WithCancel(ctx)
	defer closeStream()
	var frames <-chan string
	var cluster string

	if !checkStep(rec, stabilityID, 1, "the model "+modelObject+" of region "+region.ID+" names stable-7d, certificate-valid and gitops-in-sync", func(ev Evidence) error {
		m, err := (compliancePostureCheck{kubectl: c.kubectl}).readPostureModel(ctx, region)
		if err != nil {
			return err
		}
		for _, id := range stabilityChecks {
			if _, ok := m.checks[id]; !ok {
				return fmt.Errorf("the model of %s has no check %s", region.ID, id)
			}
		}
		ev["note"] = "certificate-valid and gitops-in-sync are proven by unit tests only"
		return nil
	}) {
		return nil
	}
	if !checkStep(rec, stabilityID, 2, "the stream is open and the Sovereign posture names its cluster (GET .../compliance/stream and .../posture)", func(ev Evidence) error {
		if frames, err = openStream(streamCtx, cc.API, base+"/stream"); err != nil {
			return err
		}
		var p posturePosture
		if _, err := cc.API.Get(ctx, base+"/posture", &p); err != nil {
			return err
		}
		if cluster = p.Cluster; cluster == "" {
			return errors.New("the Sovereign posture names no cluster")
		}
		ev["cluster"] = cluster
		return nil
	}) {
		return nil
	}
	created := false
	applied := checkStep(rec, stabilityID, 3, "the seed "+crashSeed+" is applied in region "+region.ID, func(ev Evidence) error {
		out, err := c.kubectl(region, ctx, nil, "-n", complianceEngine, "get", "deploy",
			"-o", "jsonpath={.items[0].spec.template.spec.containers[0].image}")
		image := strings.TrimSpace(string(out))
		if err == nil && image == "" {
			err = errors.New("namespace " + complianceEngine + " has no Deployment: the seed has no image")
		}
		if err != nil {
			return err
		}
		ev["namespace"], ev["image"] = ns, image
		if _, err := c.kubectl(region, ctx, nil, "create", "namespace", ns); err != nil {
			return err
		}
		created = true
		_, err = c.kubectl(region, ctx, strings.NewReader(fmt.Sprintf(crashManifest, ns, image)), "-n", ns, "apply", "-f", "-")
		return err
	})
	if applied {
		checkStep(rec, stabilityID, 4, "within 240 seconds stable-7d of the seed is fail, with a Pod of the seed as evidence", func(ev Evidence) error {
			start := time.Now()
			n, err := onFrames(frames, c.wait, false, func(string) (bool, string, error) {
				found, row, err := crashFinding(ctx, cc.API, base, cluster, ns)
				if err != nil || !found {
					return false, "the subject route lists no stable-7d row of the seed", err
				}
				ev["result"], ev["message"] = row.ReportedResult, row.Message
				pod := row.Evidence != nil && row.Evidence.Kind == "Pod" && row.Evidence.Namespace == ns && strings.HasPrefix(row.Evidence.Name, crashSeed+"-")
				return row.ReportedResult == "fail" && pod, fmt.Sprintf("stable-7d of the seed reports %q with the evidence %+v", row.ReportedResult, row.Evidence), nil
			})
			ev["frames_read"], ev["waited_seconds"] = n, math.Round(time.Since(start).Seconds()*10)/10
			return err
		})
	}
	if !created {
		return nil
	}
	checkStep(rec, stabilityID, 5, "the namespace of the seed is deleted", func(Evidence) error {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_, err := c.kubectl(region, cleanup, nil, "delete", "namespace", ns, "--wait=false", "--ignore-not-found")
		return err
	})
	return nil
}
