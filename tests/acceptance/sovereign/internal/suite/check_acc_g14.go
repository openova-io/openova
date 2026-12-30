package suite

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check ACC-G14, credential issue is bound to the session identity (ADR-0033
// decision A8; the OpenBao roles of ACC-105). In the primary region:
//
//  1. a target of kind pod applied as the Flux account in a namespace of the
//     check's own (acc-g14-<run>) is Ready, so the service account
//     access-session that the controller makes exists in namespace guacamole
//     (as in ACC-G15);
//  2. in namespace guacamole, with one mount class that asks
//     pki/issue/access-exec for the URI name
//     urn:openova:access:exec:acc-conformance:acc-conformance:main (role
//     access-session-platform, fixtures/access/g14/class.yaml), a session pod
//     as the controller builds it, with service account access-session,
//     created as the access controller, is Running within 60 seconds;
//  3. a pod with the same mount and service account default, created as the
//     suite, is not Running after 60 seconds and has a FailedMount event;
//  4. the same session pod in the check's namespace, created as the access
//     controller with the class copied there and a service account
//     access-session that the controller account made there, is not Running
//     after 60 seconds and has a FailedMount event;
//  5. no Secret object was created in namespace guacamole or in the check's
//     namespace: the Secrets of both, read before step 2 and after the 60
//     seconds, by UID.
//
// Steps 3 to 5 are measured only when step 2 passed: a mount refused to the
// other identities proves nothing while the session identity is refused too.
// The admission policy access-session-pods lets the controller create only the
// session pod of its own shape, with the images its chart names and a mount
// class of the pod's name. So the session pods have that shape
// (fixtures/access/g14/pod-session.yaml), the check reads the two images from
// the Deployment of the controller, and the class has the name that the session
// pod has in both namespaces. The session pods name the pull secret ghcr-pull,
// and the check fails unless the Deployment hands the controller that name for
// the pods it builds: a pod that pulls with a login the real session pods lack
// would prove nothing about them. The pod of step 3 runs the dial image of the
// network checks with sleep. For its run the check binds the controller, in
// each of the two namespaces, to a Role that creates pods and nothing else
// (fixtures/access/g14/rbac.yaml), and waits until kubectl auth can-i answers
// yes. Every object the check creates carries the label acc-check: acc-g14 and
// is deleted at its end.
const (
	accG14ID         = "ACC-G14"
	accG14Fixtures   = "tests/acceptance/sovereign/fixtures/access/g14"
	accG14NS         = "guacamole"
	accG14Controller = "system:serviceaccount:guacamole:access-controller"
	accG14Account    = "access-session" // the service account of a session pod (decision A8)
	accG14PullSecret = "ghcr-pull"      // the pull secret of the fixture's session pod
	accG14Within     = 60 * time.Second
	accG14Grant      = 10 * time.Second // the longest wait for the API server to apply the Role
)

type accG14Check struct {
	kubectl kubectlFunc
	now     func() time.Time
	sleep   func(ctx context.Context, d time.Duration) error
	uid     func() (string, error)
}

func init() {
	RegisterCheck(accG14Check{kubectl: kube.Region.Run, now: time.Now, uid: accG15UID, sleep: func(ctx context.Context, d time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
			return nil
		}
	}})
}

func (accG14Check) ID() string { return accG14ID }

// accG14Pod is one pod of the check and what the reads of it gave.
type accG14Pod struct {
	ns, name, fixture string
	as                string // the identity that creates it; "" is the suite
	created           time.Time
	Phase             string   `json:"phase"`
	Running           int      `json:"readsRunning"`
	Reads             int      `json:"reads"`
	FailedMount       []string `json:"failedMount"`
}

func (c accG14Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region, fx := cc.Regions[0], map[string]string{}
	for name, path := range map[string]string{"target": accG13Fixtures + "/target.yaml", "class": accG14Fixtures + "/class.yaml",
		"session": accG14Fixtures + "/pod-session.yaml", "other": accG14Fixtures + "/pod-other-account.yaml", "rbac": accG14Fixtures + "/rbac.yaml"} {
		b, err := os.ReadFile(filepath.Clean(filepath.Join(cc.RepoRoot, filepath.FromSlash(path))))
		if err != nil {
			return fmt.Errorf("read the fixture %s: %w", path, err)
		}
		fx[name] = string(b)
	}
	uid, err := c.uid()
	if err != nil {
		return err
	}
	ns := "acc-g14-" + strings.ToLower(NewRunID(c.now()))
	// The session pod has the same name in both namespaces: it names the class.
	vars := map[string]string{"NAME": ns, "UID": uid, "CLASS": ns + "-session", "IMAGE": secProbeImage}
	session := &accG14Pod{ns: accG14NS, name: ns + "-session", fixture: "session", as: accG14Controller}
	other := &accG14Pod{ns: accG14NS, name: ns + "-default", fixture: "other"}
	away := &accG14Pod{ns: ns, name: ns + "-session", fixture: "session", as: accG14Controller}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	defer func() {
		for _, kind := range []string{"pod/" + session.name, "pod/" + other.name, "secretproviderclass/" + vars["CLASS"], "rolebinding/" + ns, "role/" + ns} {
			_, _ = c.kubectl(region, cleanup, nil, "-n", accG14NS, "delete", kind, "--wait=false", "--ignore-not-found")
		}
		_, _ = c.kubectl(region, cleanup, nil, "delete", "namespace", ns, "--wait=false", "--ignore-not-found")
	}()
	if !checkStep(rec, accG14ID, 1, "a target of kind pod applied as the Flux account is Ready, so the service account access-session exists in namespace guacamole", func(ev Evidence) error {
		return accG15Check{kubectl: c.kubectl, now: c.now, sleep: c.sleep}.account(ctx, region, ns, fx["target"], ev)
	}) {
		return nil
	}
	var before map[string]string
	if !checkStep(rec, accG14ID, 2, "in namespace guacamole a session pod with service account access-session, created as the access controller, mounts pki/issue/access-exec and is Running within 60 seconds", func(ev Evidence) error {
		if before, err = c.secrets(ctx, region, ns); err != nil {
			return err
		}
		if err := c.images(ctx, region, vars, ev); err != nil {
			return err
		}
		if err := c.prepare(ctx, region, ns, fx, vars, ev); err != nil {
			return err
		}
		if err := c.create(ctx, region, session, fx, vars); err != nil {
			return err
		}
		return c.running(ctx, region, session, ev)
	}) {
		return nil
	}
	watchErr := errors.New("the pods were not watched")
	checkStep(rec, accG14ID, 3, "a pod with the same mount and service account default, created as the suite, is not Running after 60 seconds and has a FailedMount event", func(ev Evidence) error {
		if watchErr = c.watch(ctx, region, []*accG14Pod{other, away}, fx, vars); watchErr != nil {
			return watchErr
		}
		return accG14Refused(other, ev)
	})
	checkStep(rec, accG14ID, 4, "the session pod in the check's namespace, created as the access controller with the class copied there, is not Running after 60 seconds and has a FailedMount event", func(ev Evidence) error {
		if watchErr != nil {
			return fmt.Errorf("the pods were not watched: %w", watchErr)
		}
		return accG14Refused(away, ev)
	})
	checkStep(rec, accG14ID, 5, "no Secret object was created in namespace guacamole or in the check's namespace", func(ev Evidence) error {
		after, err := c.secrets(ctx, region, ns)
		if err != nil {
			return err
		}
		created := []string{}
		for id, name := range after {
			if _, ok := before[id]; !ok {
				created = append(created, name)
			}
		}
		slices.Sort(created)
		ev["before"], ev["after"], ev["created"] = len(before), len(after), created
		if len(created) > 0 {
			return fmt.Errorf("%d Secret objects were created while the check ran: %s", len(created), strings.Join(created, ", "))
		}
		return nil
	})
	return nil
}

// secrets reads the Secrets of namespace guacamole and of ns: UID to
// <namespace>/<name>. It reads no value.
func (c accG14Check) secrets(ctx context.Context, region kube.Region, ns string) (map[string]string, error) {
	out := map[string]string{}
	for _, n := range []string{accG14NS, ns} {
		b, err := c.kubectl(region, ctx, nil, "-n", n, "get", "secrets", "-o", `jsonpath={range .items[*]}{.metadata.uid}{" "}{.metadata.name}{"\n"}{end}`)
		if err != nil {
			return nil, fmt.Errorf("read the Secrets of namespace %s: %w", n, err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if id, name, ok := strings.Cut(line, " "); ok {
				out[id] = n + "/" + name
			}
		}
	}
	return out, nil
}

// images reads the images of a session pod from the Deployment of the access
// controller into vars: the same values that the chart gives to the policy. It
// fails when the controller is not given the pull secret of the fixture's pod.
func (c accG14Check) images(ctx context.Context, region kube.Region, vars map[string]string, ev Evidence) error {
	var d struct {
		Spec struct {
			Template struct {
				Spec struct {
					Containers []struct {
						Name string `json:"name"`
						Env  []struct {
							Name  string `json:"name"`
							Value string `json:"value"`
						} `json:"env"`
					} `json:"containers"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	if err := (accG13Check{kubectl: c.kubectl}).get(ctx, region, &d, "deployment", "access-controller", "-n", accG14NS); err != nil {
		return err
	}
	for name, env := range map[string]string{"IMAGE_GUACD": "ACCESS_IMAGE_GUACD", "IMAGE_AGENT": "ACCESS_IMAGE_AGENT"} {
		for _, k := range d.Spec.Template.Spec.Containers {
			for _, e := range k.Env {
				if k.Name == "controller" && e.Name == env {
					vars[name] = e.Value
				}
			}
		}
		if vars[name] == "" {
			return fmt.Errorf("the container controller of the Deployment %s/access-controller has no %s: it can start no session pod", accG14NS, env)
		}
		ev[env] = vars[name]
	}
	pull := []string{}
	for _, k := range d.Spec.Template.Spec.Containers {
		for _, e := range k.Env {
			if k.Name == "controller" && e.Name == "ACCESS_SESSION_PULL_SECRETS" {
				pull = strings.Split(e.Value, ",")
			}
		}
	}
	ev["ACCESS_SESSION_PULL_SECRETS"] = pull
	if !slices.Contains(pull, accG14PullSecret) {
		return fmt.Errorf("the container controller of the Deployment %s/access-controller has ACCESS_SESSION_PULL_SECRETS %q, without %s: its session pods do not name the pull secret of this check's pod",
			accG14NS, pull, accG14PullSecret)
	}
	return nil
}

// prepare makes, in the check's namespace, the service account access-session
// as the controller; in both namespaces the Role that lets the controller
// create pods, and the mount class; then waits until the controller may create
// pods in both.
func (c accG14Check) prepare(ctx context.Context, region kube.Region, ns string, fx, vars map[string]string, ev Evidence) error {
	if _, err := c.kubectl(region, ctx, nil, "--as="+accG14Controller, "-n", ns, "create", "serviceaccount", accG14Account); err != nil {
		return fmt.Errorf("create the service account %s/%s as the controller: %w", ns, accG14Account, err)
	}
	for _, n := range []string{accG14NS, ns} {
		for f, name := range map[string]string{"rbac": vars["NAME"], "class": vars["CLASS"]} {
			manifest, err := accG13Fill(fx[f], map[string]string{"NAMESPACE": n, "NAME": name, "UID": vars["UID"]})
			if err == nil {
				_, err = c.kubectl(region, ctx, strings.NewReader(manifest), "create", "-f", "-")
			}
			if err != nil {
				return fmt.Errorf("create the %s objects in namespace %s: %w", f, n, err)
			}
		}
	}
	answers := map[string]string{}
	ev["canCreatePods"] = answers
	for _, n := range []string{accG14NS, ns} {
		for deadline := c.now().Add(accG14Grant); ; {
			// can-i exits 1 when it prints no; the printed word is the answer.
			out, _ := c.kubectl(region, ctx, nil, "auth", "can-i", "create", "pods", "--as="+accG14Controller, "-n", n)
			if answers[n] = strings.TrimSpace(string(out)); answers[n] == "yes" {
				break
			}
			if !c.now().Before(deadline) {
				return fmt.Errorf("the controller may not create pods in namespace %s %s after the Role was bound (can-i: %q)", n, accG14Grant, answers[n])
			}
			if err := c.sleep(ctx, time.Second); err != nil {
				return err
			}
		}
	}
	return nil
}

// create creates the pod from its fixture as its identity.
func (c accG14Check) create(ctx context.Context, region kube.Region, p *accG14Pod, fx, vars map[string]string) error {
	manifest, err := accG13Fill(fx[p.fixture], map[string]string{"NAMESPACE": p.ns, "NAME": p.name, "UID": vars["UID"],
		"CLASS": vars["CLASS"], "IMAGE": vars["IMAGE"], "IMAGE_GUACD": vars["IMAGE_GUACD"], "IMAGE_AGENT": vars["IMAGE_AGENT"]})
	if err != nil {
		return err
	}
	args, who := []string{"create", "-f", "-"}, "the suite"
	if p.as != "" {
		args, who = append([]string{"--as=" + p.as}, args...), p.as
	}
	p.created = c.now()
	if _, err := c.kubectl(region, ctx, strings.NewReader(manifest), args...); err != nil {
		return fmt.Errorf("create the pod %s/%s as %s: %w", p.ns, p.name, who, err)
	}
	return nil
}

// read reads the phase of the pod once.
func (c accG14Check) read(ctx context.Context, region kube.Region, p *accG14Pod) error {
	var o kube.Object
	if err := (accG13Check{kubectl: c.kubectl}).get(ctx, region, &o, "pod", p.name, "-n", p.ns); err != nil {
		return err
	}
	p.Phase, p.Reads = o.Str("status", "phase"), p.Reads+1
	if p.Phase == "Running" {
		p.Running++
	}
	return nil
}

// running waits until the pod is Running, at most 60 seconds after its create.
func (c accG14Check) running(ctx context.Context, region kube.Region, p *accG14Pod, ev Evidence) error {
	ev["pod"] = p
	for {
		if err := c.read(ctx, region, p); err != nil {
			return err
		}
		ev["secondsAfterCreate"] = c.now().Sub(p.created).Seconds()
		switch {
		case p.Phase == "Running":
			return nil
		case p.Phase == "Failed" || p.Phase == "Succeeded":
			return fmt.Errorf("the pod %s/%s ended (%s) and never ran", p.ns, p.name, p.Phase)
		case c.now().Sub(p.created) >= accG14Within:
			events, _ := c.failedMount(ctx, region, p)
			return fmt.Errorf("the pod %s/%s is %s, not Running, %s after its create (FailedMount: %v)", p.ns, p.name, p.Phase, accG14Within, events)
		}
		if err := c.sleep(ctx, time.Second); err != nil {
			return err
		}
	}
}

// watch creates the pods and reads each once a second until 60 seconds after
// the create of the last; then it reads their FailedMount events.
func (c accG14Check) watch(ctx context.Context, region kube.Region, pods []*accG14Pod, fx, vars map[string]string) error {
	for _, p := range pods {
		if err := c.create(ctx, region, p, fx, vars); err != nil {
			return err
		}
	}
	for end := pods[len(pods)-1].created.Add(accG14Within); ; {
		for _, p := range pods {
			if err := c.read(ctx, region, p); err != nil {
				return err
			}
		}
		if !c.now().Before(end) {
			break
		}
		if err := c.sleep(ctx, time.Second); err != nil {
			return err
		}
	}
	for _, p := range pods {
		events, err := c.failedMount(ctx, region, p)
		if err != nil {
			return err
		}
		p.FailedMount = events
	}
	return nil
}

// failedMount reads the messages of the FailedMount events of the pod.
func (c accG14Check) failedMount(ctx context.Context, region kube.Region, p *accG14Pod) ([]string, error) {
	var list kube.List
	if err := (accG13Check{kubectl: c.kubectl}).get(ctx, region, &list, "events", "-n", p.ns,
		"--field-selector", "involvedObject.kind=Pod,involvedObject.name="+p.name+",reason=FailedMount"); err != nil {
		return nil, err
	}
	out := []string{}
	for _, e := range list.Items {
		if e.Str("reason") == "FailedMount" && e.Str("involvedObject", "name") == p.name {
			out = append(out, lastLine(e.Str("message")))
		}
	}
	return out, nil
}

// accG14Refused wants a pod that watch read, never Running, and that has a
// FailedMount event.
func accG14Refused(p *accG14Pod, ev Evidence) error {
	ev["pod"], ev["namespace"], ev["name"] = p, p.ns, p.name
	switch {
	case p.Reads == 0:
		return fmt.Errorf("the pod %s/%s was never read", p.ns, p.name)
	case p.Running > 0:
		return fmt.Errorf("the pod %s/%s was Running in %d of %d reads", p.ns, p.name, p.Running, p.Reads)
	case len(p.FailedMount) == 0:
		return fmt.Errorf("the pod %s/%s is %s with no FailedMount event", p.ns, p.name, p.Phase)
	}
	return nil
}
