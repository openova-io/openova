package suite

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check ACC-G03, no standing credential (ADR-0033 decision A8; ACC-104), in the
// primary region and a namespace of its own (acc-g03-<run>); the four steps
// name what they assert. The target and the grant are the fixtures of ACC-G13.
const (
	accG03ID      = "ACC-G03"
	accG03Pod     = "tests/acceptance/sovereign/fixtures/access/g03/conformance-pod.yaml"
	accG03Session = "tests/acceptance/sovereign/fixtures/access/g03/session.yaml"
)

// accG03Key is a PEM private key of any kind: its first line, header lines where it has them, and the start of its
// body. kubectl prints a line end inside a value as \n, inside a value that is JSON itself as \\n. The first line alone
// is no key: the ConfigMap access-review-rules holds the pattern by which the session review finds a printed key.
var accG03Key = regexp.MustCompile(`-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----` +
	`(?:(?:\\+[nrt]|\s)+[A-Za-z-]+: [^\\\n]*)*(?:\\+[nrt]|\s)*[A-Za-z0-9+/]{16}`)

type accG03Check struct {
	kubectl kubectlFunc
	now     func() time.Time
	sleep   func(ctx context.Context, d time.Duration) error
}

func init() {
	RegisterCheck(accG03Check{kubectl: kube.Region.Run, now: time.Now, sleep: func(ctx context.Context, d time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
			return nil
		}
	}})
}

func (accG03Check) ID() string { return accG03ID }

func (c accG03Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region, fx := cc.Regions[0], map[string]string{}
	for name, path := range map[string]string{"target": accG13Fixtures + "/target.yaml", "grant": accG13Fixtures + "/grant-approved.yaml", "pod": accG03Pod, "session": accG03Session} {
		b, err := os.ReadFile(filepath.Clean(filepath.Join(cc.RepoRoot, filepath.FromSlash(path))))
		if err != nil {
			return fmt.Errorf("read the fixture %s: %w", path, err)
		}
		fx[name] = string(b)
	}
	run := strings.ToLower(NewRunID(c.now()))
	ns, name, t := "acc-g03-"+run, "s-"+run[len(run)-10:], c.now().UTC().Truncate(time.Second)
	vars := map[string]string{"NAMESPACE": ns, "NAME": "g03-grant", "GRANT": "g03-grant", "IMAGE": secProbeImage, "NOT_BEFORE": t.Add(-time.Minute).Format(time.RFC3339),
		"NOT_AFTER": t.Add(10 * time.Minute).Format(time.RFC3339), "APPROVED_AT": t.Add(-2 * time.Minute).Format(time.RFC3339)}
	var objects []string // the session's pod, mount class and policy, each access-<session UID>
	as := "--as=" + accG14Controller
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	defer func() {
		_, _ = c.kubectl(region, cleanup, nil, as, "-n", ns, "delete", "accesssession", name, "--wait=false", "--ignore-not-found")
		_, _ = c.kubectl(region, cleanup, nil, "delete", "namespace", ns, "--wait=false", "--ignore-not-found")
	}()
	apply := func(fixture string, args ...string) error {
		manifest, err := accG13Fill(fx[fixture], vars)
		if err == nil {
			_, err = c.kubectl(region, ctx, strings.NewReader(manifest), append(args, "-f", "-")...)
		}
		return err
	}
	var before map[string]string
	if !checkStep(rec, accG03ID, 1, "a target of kind pod and an approved grant, applied as the Flux account, are Ready and Active, and a pod the target selects is Ready", func(ev Evidence) error {
		if err := (accG15Check{kubectl: c.kubectl, now: c.now, sleep: c.sleep}).account(ctx, region, ns, fx["target"], ev); err != nil {
			return err
		}
		if err := apply("pod", "create"); err != nil {
			return err
		}
		if err := apply("grant", accG13Apply...); err != nil {
			return err
		}
		return c.until(ctx, 60*time.Second, ev, func() (bool, error) {
			pod, grant := c.read(ctx, region, ev, "pod", "acc-g03", "-n", ns), c.read(ctx, region, ev, "accessgrant", "g03-grant", "-n", ns)
			status, _, _, _ := pod.Condition("Ready")
			return status == "True" && grant.Str("status", "phase") == "Active", nil
		})
	}) {
		return nil
	}
	if !checkStep(rec, accG03ID, 2, "a session created as the access controller has, within 90 seconds, its policy, its mount class with no secretObjects, its pod Running with no service-account token in namespace guacamole, phase Active and a credential", func(ev Evidence) error {
		var err error
		if before, err = (accG14Check{kubectl: c.kubectl}).secrets(ctx, region, ns); err != nil {
			return err
		}
		vars["NAME"], vars["NOT_AFTER"] = name, t.Add(9*time.Minute).Format(time.RFC3339)
		if err := apply("session", as, "create"); err != nil {
			return fmt.Errorf("create the session as the controller: %w", err)
		}
		return c.until(ctx, 90*time.Second, ev, func() (bool, error) {
			s := c.read(ctx, region, ev, "accesssession", name, "-n", ns)
			uid := s.Str("metadata", "uid")
			if uid == "" {
				return false, nil
			}
			objects = []string{"pod/access-" + uid, "secretproviderclass/access-" + uid, "ciliumnetworkpolicy/access-" + uid}
			pod, class := c.read(ctx, region, ev, objects[0], "-n", accG14NS), c.read(ctx, region, ev, objects[1], "-n", accG14NS)
			policy := c.read(ctx, region, ev, objects[2], "-n", accG14NS)
			if class.Get("spec", "secretObjects") != nil {
				return false, errors.New("the mount class sets secretObjects")
			}
			for _, v := range pod.Objects("spec", "volumes") {
				if v.Get("projected") != nil && strings.Contains(fmt.Sprint(v.Get("projected")), "serviceAccountToken") || strings.HasPrefix(v.Str("name"), "kube-api-access") {
					return false, fmt.Errorf("the session pod mounts a service-account token (volume %s)", v.Str("name"))
				}
			}
			return policy.Name() != "" && class.Name() != "" && pod.Str("status", "phase") == "Running" && pod.Get("spec", "automountServiceAccountToken") == false &&
				s.Str("status", "phase") == "Active" && s.Str("status", "credentialID") != "", nil
		})
	}) {
		return nil
	}
	checkStep(rec, accG03ID, 3, "no Secret was created in guacamole or in the check's namespace, and no ConfigMap, pod annotation or session there holds a private key", func(ev Evidence) error {
		after, err := (accG14Check{kubectl: c.kubectl}).secrets(ctx, region, ns)
		if err != nil {
			return err
		}
		ev["secretsBefore"], ev["secretsAfter"] = len(before), len(after)
		if !maps.Equal(before, after) {
			return fmt.Errorf("the Secrets changed: before %v, after %v", before, after)
		}
		for _, n := range []string{accG14NS, ns} {
			for _, args := range [][]string{{"configmaps,pods", "-o", `jsonpath={range .items[*]}{.kind}/{.metadata.name} {.metadata.annotations} {.data} {.spec}{"\n"}{end}`},
				{"accesssessions", "-o", "json"}} {
				out, err := c.kubectl(region, ctx, nil, append([]string{"-n", n, "get"}, args...)...)
				if err != nil {
					return err
				}
				if accG03Key.Match(out) {
					return fmt.Errorf("a %s of namespace %s holds a private key", args[0], n)
				}
			}
		}
		return nil
	})
	checkStep(rec, accG03ID, 4, "once the session is deleted as the controller, its pod, mount class and policy are gone within 60 seconds", func(ev Evidence) error {
		if _, err := c.kubectl(region, ctx, nil, as, "-n", ns, "delete", "accesssession", name, "--wait=false"); err != nil {
			return fmt.Errorf("delete the session as the controller: %w", err)
		}
		return c.until(ctx, 60*time.Second, ev, func() (bool, error) {
			left := []string{}
			for _, o := range objects {
				if !c.gone(ctx, region, ev, o) {
					left = append(left, o)
				}
			}
			ev["left"] = left
			return len(left) == 0, nil
		})
	})
	return nil
}

// read reads one object as JSON; an object that cannot be read is empty, and
// the reason is in the evidence.
func (c accG03Check) read(ctx context.Context, region kube.Region, ev Evidence, args ...string) kube.Object {
	var o kube.Object
	if err := (accG13Check{kubectl: c.kubectl}).get(ctx, region, &o, args...); err != nil {
		ev["read "+args[0]] = lastLine(err.Error())
	}
	return o
}

// gone tells whether one object of the session is gone from guacamole: only a
// read that succeeds and prints nothing (--ignore-not-found) is gone; a read
// that fails (Forbidden, a timeout, no such kind) is not, and the reason is in
// the evidence.
func (c accG03Check) gone(ctx context.Context, region kube.Region, ev Evidence, object string) bool {
	out, err := c.kubectl(region, ctx, nil, "get", object, "-n", accG14NS, "--ignore-not-found", "-o", "name")
	if err != nil {
		ev["read "+object] = lastLine(err.Error())
		return false
	}
	return strings.TrimSpace(string(out)) == ""
}

// until runs done once a second until it holds, fails, or within has passed.
func (c accG03Check) until(ctx context.Context, within time.Duration, ev Evidence, done func() (bool, error)) error {
	for deadline := c.now().Add(within); ; {
		ok, err := done()
		if ok || err != nil {
			return err
		}
		if !c.now().Before(deadline) {
			return fmt.Errorf("not within %s: %v", within, ev)
		}
		if err := c.sleep(ctx, time.Second); err != nil {
			return err
		}
	}
}
