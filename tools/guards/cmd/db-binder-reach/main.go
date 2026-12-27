// Command db-binder-reach holds that OpenBao can reach every database the kit
// binds to it, and that no binding Job of the kit gives up.
//
// The one binder of platform/secrets-lib (openova.dbBinder) writes the
// connection db/config/<namespace>.<cluster>; OpenBao logs in to the database
// at that moment, from its own server pods, on port 5432. In a namespace with
// a default deny (kit slot 26, enforcedNamespaces) that flow needs a rule. The
// rule was each calling chart's duty, and the chargeback chart did not have
// one: on a fresh install the network agent dropped the flow, the write timed
// out, the Job used up its 10 attempts and nothing ran it again, and the
// service waited for a database user that could never come, while its release
// was Ready. The library now renders the rule beside the Job; this guard holds
// it for every release of the kit, also for a Job somebody writes by hand.
//
// Input: a render of the kit, written by
//
//	KIT_RENDER_DIR=<dir> bash scripts/check-freshprov-image-registry.sh --list-images
//
// one file <n>.<chart>.<namespace>.jsonl a release, one JSON object a line.
//
// For every Job labelled app.kubernetes.io/name: openbao-db-binder the guard
// asks two things; a missing one is a finding (exit 1):
//
//	R1  a CiliumNetworkPolicy of the same release and namespace selects the
//	    instances of the Cluster the Job names (label
//	    secrets.openova.io/db-cluster), admits the OpenBao server pods on
//	    5432 TCP and starts no default deny of its own
//	    (enableDefaultDeny.ingress false);
//	R2  the Job never gives up: restartPolicy OnFailure and the largest
//	    backoffLimit.
//
// It stops (exit 2) when the render cannot be read or holds no binding Job: a
// render that judged nothing is not a pass.
//
// Not covered, by design: a chart the kit does not install
// (platform/wordpress-tenant; the library's own test holds the same two things
// for every caller) and the sending side (whether the namespace of OpenBao may
// open the flow).
//
// Usage, from tools/guards:
//
//	go run ./cmd/db-binder-reach -render <dir>
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

const (
	binderName   = "openbao-db-binder"
	clusterLabel = "secrets.openova.io/db-cluster"
	databasePort = "5432"
	neverGivesUp = math.MaxInt32
)

// serverPod is what a rule must admit: the labels of an OpenBao server pod as
// the network agent sees them.
var serverPod = map[string]string{
	"io.kubernetes.pod.namespace": "openbao",
	"app.kubernetes.io/name":      "openbao",
	"component":                   "server",
}

type selector struct {
	MatchLabels      map[string]string `json:"matchLabels"`
	MatchExpressions []json.RawMessage `json:"matchExpressions"`
}

type ingressRule struct {
	FromEndpoints []selector `json:"fromEndpoints"`
	ToPorts       []struct {
		Ports []struct {
			Port     string `json:"port"`
			Protocol string `json:"protocol"`
		} `json:"ports"`
	} `json:"toPorts"`
}

type policySpec struct {
	EndpointSelector  *selector `json:"endpointSelector"`
	EnableDefaultDeny struct {
		Ingress *bool `json:"ingress"`
	} `json:"enableDefaultDeny"`
	Ingress []ingressRule `json:"ingress"`
}

type jobSpec struct {
	BackoffLimit *int64 `json:"backoffLimit"`
	Template     struct {
		Spec struct {
			RestartPolicy string `json:"restartPolicy"`
		} `json:"spec"`
	} `json:"template"`
}

type object struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name      string            `json:"name"`
		Namespace string            `json:"namespace"`
		Labels    map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec json.RawMessage `json:"spec"`
}

type job struct {
	chart, namespace, name, cluster string
	spec                            jobSpec
}

func (j job) String() string { return fmt.Sprintf("%s Job %s/%s", j.chart, j.namespace, j.name) }

// release is what one file of the render holds.
type release struct {
	jobs     []job
	policies map[string][]policySpec // by namespace
}

func readRelease(f string) (*release, error) {
	parts := strings.Split(strings.TrimSuffix(filepath.Base(f), ".jsonl"), ".")
	if len(parts) < 3 {
		return nil, fmt.Errorf("%s: the name is not <n>.<chart>.<namespace>.jsonl", f)
	}
	chart, releaseNS := strings.Join(parts[1:len(parts)-1], "."), parts[len(parts)-1]
	fh, err := os.Open(f) // #nosec G304 -- the path is the guard's own input
	if err != nil {
		return nil, err
	}
	defer func() { _ = fh.Close() }()
	r := &release{policies: map[string][]policySpec{}}
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line == "null" {
			continue
		}
		var o object
		if err := json.Unmarshal([]byte(line), &o); err != nil {
			return nil, fmt.Errorf("%s:%d: not a JSON object: %v", f, n, err)
		}
		ns := o.Metadata.Namespace
		if ns == "" {
			ns = releaseNS
		}
		switch {
		case o.Kind == "Job" && o.Metadata.Labels["app.kubernetes.io/name"] == binderName:
			j := job{chart: chart, namespace: ns, name: o.Metadata.Name, cluster: o.Metadata.Labels[clusterLabel]}
			if err := json.Unmarshal(o.Spec, &j.spec); err != nil {
				return nil, fmt.Errorf("%s:%d: %s: %v", f, n, j, err)
			}
			r.jobs = append(r.jobs, j)
		case o.Kind == "CiliumNetworkPolicy" && len(o.Spec) > 0:
			var p policySpec
			if err := json.Unmarshal(o.Spec, &p); err != nil {
				return nil, fmt.Errorf("%s:%d: CiliumNetworkPolicy %s/%s: %v", f, n, ns, o.Metadata.Name, err)
			}
			r.policies[ns] = append(r.policies[ns], p)
		}
	}
	return r, sc.Err()
}

// matches: every label the selector asks for is on the pod, whatever source
// prefix the policy writes (k8s: or any:). A selector with expressions is not
// judged, so it never counts.
func (s *selector) matches(pod map[string]string) bool {
	if s == nil || len(s.MatchLabels) == 0 || len(s.MatchExpressions) > 0 {
		return false
	}
	for k, v := range s.MatchLabels {
		k = strings.TrimPrefix(strings.TrimPrefix(k, "k8s:"), "any:")
		if got, ok := pod[k]; !ok || got != v {
			return false
		}
	}
	return true
}

func (r ingressRule) admits() bool {
	from := false
	for i := range r.FromEndpoints {
		from = from || r.FromEndpoints[i].matches(serverPod)
	}
	if !from {
		return false
	}
	for _, to := range r.ToPorts {
		for _, p := range to.Ports {
			if p.Port == databasePort && p.Protocol == "TCP" {
				return true
			}
		}
	}
	return false
}

func (p policySpec) admits(cluster string) bool {
	instance := map[string]string{"cnpg.io/cluster": cluster, "cnpg.io/podRole": "instance"}
	if p.EnableDefaultDeny.Ingress == nil || *p.EnableDefaultDeny.Ingress || !p.EndpointSelector.matches(instance) {
		return false
	}
	for _, r := range p.Ingress {
		if r.admits() {
			return true
		}
	}
	return false
}

// judge returns the findings of one release.
func (r *release) judge() []string {
	var out []string
	for _, j := range r.jobs {
		if j.cluster == "" {
			out = append(out, fmt.Sprintf("%s has no label %s: nobody can tell which database it binds", j, clusterLabel))
			continue
		}
		reached := false
		for _, p := range r.policies[j.namespace] {
			reached = reached || p.admits(j.cluster)
		}
		if !reached {
			out = append(out, fmt.Sprintf("%s: no CiliumNetworkPolicy of its release lets the OpenBao server pods reach the instances of Cluster %s on 5432 (with enableDefaultDeny.ingress false): under a default deny OpenBao cannot check its login and the binding never succeeds; render the Job with openova.dbBinder of platform/secrets-lib, which brings the rule", j, j.cluster))
		}
		if j.spec.Template.Spec.RestartPolicy != "OnFailure" || j.spec.BackoffLimit == nil || *j.spec.BackoffLimit != neverGivesUp {
			out = append(out, fmt.Sprintf("%s gives up: nothing runs it again after its last attempt, so a first boot that is slower than its attempts stays broken; it needs restartPolicy OnFailure and backoffLimit %d", j, neverGivesUp))
		}
	}
	return out
}

func check(dir string) (jobs int, findings []string, err error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return 0, nil, err
	}
	if len(files) == 0 {
		return 0, nil, fmt.Errorf("%s holds no release render (*.jsonl)", dir)
	}
	sort.Strings(files)
	for _, f := range files {
		r, err := readRelease(f)
		if err != nil {
			return 0, nil, err
		}
		jobs += len(r.jobs)
		findings = append(findings, r.judge()...)
	}
	if jobs == 0 {
		return 0, nil, errors.New("the render holds no database-binding Job (label app.kubernetes.io/name: " + binderName + "): nothing was judged")
	}
	return jobs, findings, nil
}

func say(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format+"\n", a...) }

func run(args []string, out, errw io.Writer) int {
	fs := flag.NewFlagSet("db-binder-reach", flag.ContinueOnError)
	fs.SetOutput(errw)
	dir := fs.String("render", "", "directory of the kit's render (KIT_RENDER_DIR of scripts/check-freshprov-image-registry.sh)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *dir == "" || fs.NArg() > 0 {
		say(errw, "usage: db-binder-reach -render <dir>")
		return 2
	}
	jobs, findings, err := check(*dir)
	if err != nil {
		say(errw, "db-binder-reach: %v", err)
		return 2
	}
	for _, f := range findings {
		say(out, "FAIL %s", f)
	}
	if len(findings) > 0 {
		return 1
	}
	say(out, "PASS db-binder-reach: OpenBao reaches the database of each of the %d database-binding Jobs of the kit on 5432, and none of them gives up", jobs)
	return 0
}
