package suite

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check ACC-G25, a session in the second region (ACC-250): the access
// controller runs in every region and opens the sessions of the targets whose
// pods its own cluster runs, and no other. The check runs in a namespace of its
// own (acc-g25-<run>) in the first two regions of the run, with the grant, the
// pod and the session of ACC-G13 and ACC-G03 and a target that names the second
// region; the four steps name what they assert. It reads the clusters only:
// the broker's answer for a target of another region (421 and the address of
// that region's broker) is asserted by the broker's tests, not here.
const (
	accG25ID     = "ACC-G25"
	accG25Target = "tests/acceptance/sovereign/fixtures/access/g25/target.yaml"
	accG25Grant  = "g25-grant"
)

type accG25Check struct {
	kubectl kubectlFunc
	now     func() time.Time
	sleep   func(ctx context.Context, d time.Duration) error
}

func init() {
	RegisterCheck(accG25Check{kubectl: kube.Region.Run, now: time.Now, sleep: func(ctx context.Context, d time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
			return nil
		}
	}})
}

func (accG25Check) ID() string { return accG25ID }

func (c accG25Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) < 2 {
		return fmt.Errorf("check %s runs in two regions, and the run has %d", accG25ID, len(cc.Regions))
	}
	first, second, fx := cc.Regions[0], cc.Regions[1], map[string]string{}
	for name, path := range map[string]string{"target": accG25Target, "grant": accG13Fixtures + "/grant-approved.yaml", "pod": accG03Pod, "session": accG03Session} {
		b, err := os.ReadFile(filepath.Clean(filepath.Join(cc.RepoRoot, filepath.FromSlash(path))))
		if err != nil {
			return fmt.Errorf("read the fixture %s: %w", path, err)
		}
		fx[name] = string(b)
	}
	fx["target"] = strings.ReplaceAll(fx["target"], "${REGION}", second.ID) // the target's pods run in the second region
	run := strings.ToLower(NewRunID(c.now()))
	ns, name, t := "acc-g25-"+run, "s-"+run[len(run)-10:], c.now().UTC().Truncate(time.Second)
	vars := map[string]map[string]string{
		"pod": {"NAMESPACE": ns, "IMAGE": secProbeImage},
		"grant": {"NAMESPACE": ns, "NAME": accG25Grant, "NOT_BEFORE": t.Add(-time.Minute).Format(time.RFC3339),
			"NOT_AFTER": t.Add(15 * time.Minute).Format(time.RFC3339), "APPROVED_AT": t.Add(-2 * time.Minute).Format(time.RFC3339)},
		"session": {"NAMESPACE": ns, "NAME": name, "GRANT": accG25Grant, "NOT_AFTER": t.Add(14 * time.Minute).Format(time.RFC3339)},
	}
	as, g := "--as="+accG14Controller, accG03Check(c)
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	defer func() {
		for _, r := range []kube.Region{first, second} {
			_, _ = c.kubectl(r, cleanup, nil, as, "-n", ns, "delete", "accesssession", name, "--wait=false", "--ignore-not-found")
			_, _ = c.kubectl(r, cleanup, nil, "delete", "namespace", ns, "--wait=false", "--ignore-not-found")
		}
	}()
	apply := func(r kube.Region, fixture string, args ...string) error {
		manifest, err := accG13Fill(fx[fixture], vars[fixture])
		if err == nil {
			_, err = c.kubectl(r, ctx, strings.NewReader(manifest), append(args, "-f", "-")...)
		}
		return err
	}
	// prepare gives a region all a session needs to start but the region: the
	// target Ready, a pod it selects Ready and the grant Active.
	prepare := func(r kube.Region, ev Evidence) error {
		ev["region"], ev["targetRegion"] = r.ID, second.ID
		if err := (accG15Check{kubectl: c.kubectl, now: c.now, sleep: c.sleep}).account(ctx, r, ns, fx["target"], ev); err != nil {
			return err
		}
		if err := apply(r, "pod", "create"); err != nil {
			return err
		}
		if err := apply(r, "grant", accG13Apply...); err != nil {
			return err
		}
		return g.until(ctx, 60*time.Second, ev, func() (bool, error) {
			pod, grant := g.read(ctx, r, ev, "pod", "acc-g03", "-n", ns), g.read(ctx, r, ev, "accessgrant", accG25Grant, "-n", ns)
			status, _, _, _ := pod.Condition("Ready")
			return status == "True" && grant.Str("status", "phase") == "Active", nil
		})
	}
	var objects []string // the second region's session pod, mount class and policy
	if !checkStep(rec, accG25ID, 1, "in the second region, a target that names it, applied as the Flux account, is Ready, a pod it selects is Ready and an approved grant Active", func(ev Evidence) error {
		return prepare(second, ev)
	}) {
		return nil
	}
	if !checkStep(rec, accG25ID, 2, "a session created there as the access controller is Active within 90 seconds, with a credential, its pod Running and its mount class and policy in namespace guacamole", func(ev Evidence) error {
		if err := apply(second, "session", as, "create"); err != nil {
			return fmt.Errorf("create the session as the controller: %w", err)
		}
		return g.until(ctx, 90*time.Second, ev, func() (bool, error) {
			s := g.read(ctx, second, ev, "accesssession", name, "-n", ns)
			if s.Str("metadata", "uid") == "" {
				return false, nil
			}
			objects = accG25Objects(s.Str("metadata", "uid"))
			pod, class, policy := g.read(ctx, second, ev, objects[0], "-n", accG14NS), g.read(ctx, second, ev, objects[1], "-n", accG14NS), g.read(ctx, second, ev, objects[2], "-n", accG14NS)
			ev["phase"] = s.Str("status", "phase")
			return pod.Str("status", "phase") == "Running" && class.Name() != "" && policy.Name() != "" &&
				s.Str("status", "phase") == "Active" && s.Str("status", "credentialID") != "", nil
		})
	}) {
		return nil
	}
	checkStep(rec, accG25ID, 3, "in the first region, with the same target Ready, pod Ready and grant Active, a session created as the access controller ends start-failed within 60 seconds, never Active, and has no pod, mount class or policy in namespace guacamole", func(ev Evidence) error {
		if err := prepare(first, ev); err != nil {
			return err
		}
		if err := apply(first, "session", as, "create"); err != nil {
			return fmt.Errorf("create the session as the controller: %w", err)
		}
		var uid string
		if err := g.until(ctx, 60*time.Second, ev, func() (bool, error) {
			s := g.read(ctx, first, ev, "accesssession", name, "-n", ns)
			uid = s.Str("metadata", "uid")
			phase, reason := s.Str("status", "phase"), s.Str("status", "endReason")
			ev["phase"], ev["endReason"] = phase, reason
			if phase == "Active" || s.Str("status", "credentialID") != "" {
				return false, errors.New("the first region's controller started a session on a target of the second region")
			}
			return uid != "" && reason == "start-failed" && (phase == "Closing" || phase == "Closed"), nil
		}); err != nil {
			return err
		}
		left := []string{}
		for _, o := range accG25Objects(uid) {
			if !g.gone(ctx, first, ev, o) {
				left = append(left, o)
			}
		}
		if len(left) > 0 {
			return fmt.Errorf("the first region holds %v of the session it refused", left)
		}
		return nil
	})
	checkStep(rec, accG25ID, 4, "once both sessions are deleted as the controller, the second region's session pod, mount class and policy are gone within 60 seconds", func(ev Evidence) error {
		for _, r := range []kube.Region{second, first} {
			if _, err := c.kubectl(r, ctx, nil, as, "-n", ns, "delete", "accesssession", name, "--wait=false", "--ignore-not-found"); err != nil {
				return fmt.Errorf("delete the session in %s as the controller: %w", r.ID, err)
			}
		}
		return g.until(ctx, 60*time.Second, ev, func() (bool, error) {
			left := []string{}
			for _, o := range objects {
				if !g.gone(ctx, second, ev, o) {
					left = append(left, o)
				}
			}
			ev["left"] = left
			return len(left) == 0, nil
		})
	})
	return nil
}

// accG25Objects names a session's pod, mount class and policy in namespace
// guacamole: each access-<session UID>.
func accG25Objects(uid string) []string {
	return []string{"pod/access-" + uid, "secretproviderclass/access-" + uid, "ciliumnetworkpolicy/access-" + uid}
}
