package suite

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// noOutsideFile is a registry file of a node after the pivot: every name lists
// the region's registry, once.
const noOutsideFile = `{"configs":{"harbor.t99.example.test":{"auth":{"password":"robot-secret","username":"robot$openova-bot"}}},` +
	`"mirrors":{"*":{"endpoint":["https://harbor.t99.example.test"]},"docker.io":{"endpoint":["https://harbor.t99.example.test"],` +
	`"rewrite":{"(.*)":"proxy-dockerhub/$1"}},"harbor.t99.example.test":{"endpoint":["https://harbor.t99.example.test"]}}}`

// noOutsideFake answers the pull of clause 1 with phase and delegates the
// node probe to probeFake.
type noOutsideFake struct {
	probe   *probeFake
	phase   string // the answer to get pod outside
	pulled  []string
	deleted []string
}

func (f *noOutsideFake) kubectl(region kube.Region, ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	ns := ""
	if len(args) > 2 && args[0] == "-n" {
		ns = args[1]
	} else if len(args) > 2 && (args[0] == "create" || args[0] == "delete") && args[1] == "namespace" {
		ns = args[2]
	}
	if !strings.HasPrefix(ns, "no-outside-pull-") {
		return f.probe.kubectl(region, ctx, stdin, args...)
	}
	switch {
	case args[0] == "delete":
		f.deleted = append(f.deleted, ns)
	case args[0] == "-n" && args[2] == "create":
		var o kube.Object
		b, _ := io.ReadAll(stdin)
		if err := json.Unmarshal(b, &o); err != nil || o.Namespace() != ns {
			f.probe.t.Errorf("the pull Pod is no object of its namespace %s: %s", ns, b)
		}
		c := o.Objects("spec", "containers")
		f.pulled = append(f.pulled, c[0].Str("image")+" "+c[0].Str("imagePullPolicy"))
	case args[0] == "-n" && args[2] == "get":
		return []byte(f.phase), nil
	}
	return nil, nil
}

// noOutsideProjects is REGISTRY_PROXY_PROJECTS_JSON as every Sovereign writes it
// (infra/providers/_shared/tests/render.tf, the Harbor chart's defaultProxyProjects).
const noOutsideProjects = `{"docker.io":"proxy-dockerhub","gcr.io":"proxy-gcr","ghcr.io":"proxy-ghcr","public.ecr.aws":"proxy-ecr",` +
	`"quay.io":"proxy-quay","registry-1.docker.io":"proxy-dockerhub","registry.k8s.io":"proxy-k8s","xpkg.upbound.io":"proxy-xpkg"}`

func noOutsideVars(projects string) func(context.Context, kube.Region) (map[string]string, error) {
	return func(context.Context, kube.Region) (map[string]string, error) {
		return map[string]string{"LOCAL_REGISTRY_HOST": "harbor.t99.example.test", "REGISTRY_PROXY_PROJECTS_JSON": projects}, nil
	}
}

func TestNoOutsideSourceCheck(t *testing.T) {
	if c, ok := registry[noOutsideID].(noOutsideCheck); !ok || noOutsideID != "SOV-G03" || c.kubectl == nil || c.vars == nil || c.settle != 3*time.Minute || c.every != 5*time.Second {
		t.Fatalf("the registry must hold %s with kubectl, the variables read and the pull waited for every 5s for up to 3m", noOutsideID)
	}
	var pod kube.Object
	if err := json.Unmarshal([]byte(strings.ReplaceAll(noOutsidePod, "%q", `"x"`)), &pod); err != nil || strings.Count(noOutsidePod, "%q") != 4 ||
		pod.Objects("spec", "containers")[0].Str("imagePullPolicy") != "Always" {
		t.Fatalf("the probe Pod must be the node probe's Pod that pulls its image on every start: %s", noOutsidePod)
	}
	projects := noOutsideProjects
	for name, c := range map[string]struct {
		file, projects, phase string
		want                  []string // the errors of the failed steps, in order; none: PASS
	}{
		"the region's registry only": {noOutsideFile, projects, "Pending ErrImagePull", nil},
		"the pull backs off":         {noOutsideFile, projects, "Pending ImagePullBackOff", nil},
		"the origin stays listed": {strings.Replace(noOutsideFile, `"docker.io":{"endpoint":["https://harbor.t99.example.test"]`,
			`"docker.io":{"endpoint":["https://harbor.t99.example.test","https://harbor.openova.io"]`, 1), projects, "Pending ErrImagePull",
			times4("the one endpoint is not https://harbor.t99.example.test for [docker.io]")},
		"the origin comes first": {strings.Replace(noOutsideFile, `"docker.io":{"endpoint":["https://harbor.t99.example.test"]`,
			`"docker.io":{"endpoint":["https://harbor.openova.io"]`, 1), projects, "Pending ErrImagePull",
			times4("the one endpoint is not https://harbor.t99.example.test for [docker.io]")},
		"no entry for every name": {strings.Replace(noOutsideFile, `"*":{"endpoint":["https://harbor.t99.example.test"]},`, "", 1), projects, "Pending ErrImagePull",
			times4(`the registry file has no entry "*"`)},
		"no registry file": {"", projects, "Pending ErrImagePull", times4("the node has no readable /etc/rancher/k3s/registries.yaml")},
		"the outside pull runs": {noOutsideFile, projects, "Running", []string{
			"region region-a pulled " + noOutsideImage + ", a name outside its registry file", "region region-b pulled"}},
		"the outside pull ran to its end": {noOutsideFile, projects, "Succeeded", []string{
			"region region-a pulled " + noOutsideImage + ", a name outside its registry file", "region region-b pulled"}},
		"the outside pull ran and failed": {noOutsideFile, projects, "Failed", []string{
			"region region-a pulled " + noOutsideImage + ", a name outside its registry file", "region region-b pulled"}},
		"the outside pull never ends": {noOutsideFile, projects, "Pending ContainerCreating", []string{"timed out after", "timed out after"}},
		"the outside name is listed": {noOutsideFile, strings.Replace(noOutsideProjects, "{", `{"mcr.microsoft.com":"proxy-mcr",`, 1), "Pending ErrImagePull", []string{
			"region region-a lists mcr.microsoft.com in its registry file", "region region-b lists mcr.microsoft.com"}},
		"no proxy projects": {noOutsideFile, "", "Pending ErrImagePull", []string{"has no REGISTRY_PROXY_PROJECTS_JSON", "has no REGISTRY_PROXY_PROJECTS_JSON"}},
		"no proxy project in the list": {noOutsideFile, "{}", "Pending ErrImagePull", []string{
			"has no REGISTRY_PROXY_PROJECTS_JSON", "has no REGISTRY_PROXY_PROJECTS_JSON"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := &noOutsideFake{probe: &probeFake{t: t, nodes: "node-1 node-2", host: bornLocalHost(c.file)}, phase: c.phase}
			check := noOutsideCheck{kubectl: f.kubectl, vars: noOutsideVars(c.projects), settle: 30 * time.Millisecond, every: 5 * time.Millisecond}
			r := runCheck(t, "born-local", check, &CheckContext{})
			got := failedSteps(r)
			ok := len(got) == len(c.want) && (r.run.Checks[0].Status == Pass) == (len(c.want) == 0)
			for i := 0; ok && i < len(got); i++ {
				ok = strings.Contains(got[i], c.want[i])
			}
			if !ok {
				t.Errorf("want the failed steps %q, got %q (status %s)", c.want, got, r.run.Checks[0].Status)
			}
			// Per region the pull, and the probe's start, one per node and its end.
			pulls := 2
			if strings.HasPrefix(name, "no proxy") || strings.HasSuffix(name, "is listed") {
				pulls = 0
			}
			if len(r.run.Steps) != 10 || len(f.pulled) != pulls || len(f.deleted) != pulls || strings.Join(f.probe.created, " ") != strings.Join(f.probe.deleted, " ") {
				t.Errorf("want 10 steps, %d pulls each deleted and the probe namespaces deleted, got %d steps, %v, %v, %v and %v",
					pulls, len(r.run.Steps), f.pulled, f.deleted, f.probe.created, f.probe.deleted)
			}
			for _, p := range f.pulled {
				if p != noOutsideImage+" Always" {
					t.Errorf("the pull Pod must pull %s every time, got %q", noOutsideImage, p)
				}
			}
		})
	}
}

func times4(s string) []string { return []string{s, s, s, s} }

func TestNoOutsideSourceEvidenceHoldsNoLogin(t *testing.T) {
	f := &noOutsideFake{probe: &probeFake{t: t, nodes: "node-1 node-2", host: bornLocalHost(noOutsideFile)}, phase: "Pending ErrImagePull"}
	r := runCheck(t, "born-local", noOutsideCheck{kubectl: f.kubectl, vars: noOutsideVars(noOutsideProjects), settle: time.Second, every: time.Millisecond}, &CheckContext{})
	b, err := json.Marshal(r.run.Steps)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "robot-secret") || strings.Contains(string(b), "configs") {
		t.Errorf("the evidence holds the configs of the registry file: %s", b)
	}
	if e, _ := json.Marshal(r.run.Steps[0].Evidence); !strings.Contains(string(e), `"observed":"Pending ErrImagePull"`) {
		t.Errorf("the evidence of the pull lacks what was observed: %s", e)
	}
}

// The region's own registry host is read, never assumed: without it each step
// of the region fails and names it, and when it is the outside name the pull
// tests nothing.
func TestNoOutsideSourceNeedsItsRegistryHost(t *testing.T) {
	for name, c := range map[string]struct {
		host, file   string
		pulls, steps int // the probe starts no Pod without the host: no step per node
		want         []string
	}{
		"no registry host": {"", noOutsideFile, 2, 6, []string{
			"region-a has no LOCAL_REGISTRY_HOST", "region-b has no LOCAL_REGISTRY_HOST"}},
		"the registry host is the outside name": {noOutsideName, strings.ReplaceAll(noOutsideFile, "harbor.t99.example.test", noOutsideName), 0, 10, []string{
			"region region-a lists " + noOutsideName + " in its registry file", "region region-b lists " + noOutsideName}},
	} {
		t.Run(name, func(t *testing.T) {
			f := &noOutsideFake{probe: &probeFake{t: t, nodes: "node-1 node-2", host: bornLocalHost(c.file)}, phase: "Pending ErrImagePull"}
			vars := func(context.Context, kube.Region) (map[string]string, error) {
				v := map[string]string{"REGISTRY_PROXY_PROJECTS_JSON": noOutsideProjects}
				if c.host != "" {
					v["LOCAL_REGISTRY_HOST"] = c.host
				}
				return v, nil
			}
			r := runCheck(t, "born-local", noOutsideCheck{kubectl: f.kubectl, vars: vars, settle: 30 * time.Millisecond, every: 5 * time.Millisecond}, &CheckContext{})
			got := failedSteps(r)
			ok := len(got) == len(c.want) && r.run.Checks[0].Status != Pass
			for i := 0; ok && i < len(got); i++ {
				ok = strings.Contains(got[i], c.want[i])
			}
			if !ok || len(f.pulled) != c.pulls || len(r.run.Steps) != c.steps {
				t.Errorf("want the failed steps %q and %d pulls in %d steps, got %q, %v in %d steps", c.want, c.pulls, c.steps, got, f.pulled, len(r.run.Steps))
			}
		})
	}
}

// What the probe printed is judged as it is: no output is a probe that did not
// finish, and a file with no name holds no name to the region's registry.
func TestNoOutsideSourceJudgesWhatTheProbePrinted(t *testing.T) {
	for name, c := range map[string]struct {
		registries []string
		want       string // the error; empty: none
	}{
		"the probe printed nothing":  {nil, "the probe did not finish"},
		"a file with no name":        {[]string{base64.StdEncoding.EncodeToString([]byte(`{"mirrors":{}}`))}, "the registry file lists no name"},
		"the region's registry only": {[]string{base64.StdEncoding.EncodeToString([]byte(noOutsideFile))}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			v := probeValues{"own": {"harbor.t99.example.test"}}
			if c.registries != nil {
				v["registries"] = c.registries
			}
			err := judgeNoOutsideRegistry(v, Evidence{})
			if got := fmt.Sprint(err); (c.want == "" && err != nil) || (c.want != "" && got != c.want) {
				t.Errorf("want %q, got %v", c.want, err)
			}
		})
	}
}

// A run with no region fails and records no step.
func TestNoOutsideSourceFailsWithNoRegion(t *testing.T) {
	rec := &prtRec{}
	if err := (noOutsideCheck{}).Run(context.Background(), &CheckContext{}, rec); err == nil || err.Error() != "the run has no region" || len(rec.names) != 0 {
		t.Errorf("want the error \"the run has no region\" and no step, got %v and the steps %q", err, rec.names)
	}
}

func TestNoOutsideSourceFailsWithoutVariables(t *testing.T) {
	f := &noOutsideFake{probe: &probeFake{t: t, nodes: "node-1", host: bornLocalHost(noOutsideFile)}, phase: "Pending ErrImagePull"}
	vars := func(context.Context, kube.Region) (map[string]string, error) { return nil, errors.New("no variables") }
	r := runCheck(t, "born-local", noOutsideCheck{kubectl: f.kubectl, vars: vars, settle: time.Second, every: time.Millisecond}, &CheckContext{})
	if got := failedSteps(r); len(got) != 4 || r.run.Checks[0].Status == Pass {
		t.Errorf("want the pull and the probe's start of both regions failed, got %q", got)
	}
}
