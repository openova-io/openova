package suite

// SOV-G15, the child walk (Journey L2): an Independent Sovereign, the parent,
// runs in mothership mode with every company host denied to its Pods, creates
// a child Sovereign through its own API and the child walks on its own. The
// walk:
//
//  1. reads the parent's FQDN and the fleet folder of every region, finds the
//     parent Independent with its cutover complete and, for a request that
//     names no regions, reads the shape of the child from the parent;
//  2. sets mothership mode through the parent's own fleet repository and waits
//     until the cluster and the API run it;
//  3. denies every company host (github.com, ghcr.io, harbor.openova.io, the
//     company's web and console, the public registries) to every Pod of the
//     parent with a cluster-wide Cilium policy committed through the fleet, and
//     proves from a Pod on every node that each host is closed while the
//     cluster's API server stays open;
//  4. asks the parent's API for a child with the body of the file that
//     ACCEPT_CHILD_REQUEST names (the gate's is
//     tests/acceptance/sovereign/fixtures/child-request.json); the parent
//     refuses a request whose orgEmail is not the e-mail of the session that
//     sends it, so a body without orgEmail takes the e-mail of the owner's
//     session and a committed body names no person; a body without regions
//     asks for the regions of the parent, in their order: the provider, the
//     sizes and the workers of the parent's own list and the cloud region of
//     each region's base inputs, so the body names no cloud and no region of
//     an installation; a region the body does name without cloudRegion takes
//     the cloud region of the parent's region at the same place; a body
//     without sovereignFQDN names the child <sovereignSubdomain>.<the parent's
//     FQDN>, inside the parent's own zone, so the create needs no pool
//     manager (the gate's body is byo with a label only);
//  5. reads the child's kubeconfig from the parent and waits until the child is
//     Independent with its cutover complete;
//  6. checks that the child names the parent, signs the owner in to the child,
//     reads the parent's custody report and runs the born-local, parent holds
//     nothing and parent silent checks against the child;
//  7. stops the parent's API and has the child install an Application;
//  8. has the child add a node to one of its node pools and waits until the
//     node joins Ready.
//
// Only the first region of a parent, its writer, holds the hand-over status
// record, runs catalyst-api and takes commits: stage 1 reads the status there,
// every read and commit of the fleet goes through its catalyst-api, and stage 7
// stops catalyst-api in each region that runs one. What each region holds
// stays per region: the folder of its fleet, the variables file and the policy
// file in it, the ConfigMap that shows the mode, the policy the cluster
// applies and the probe on each of its nodes.
//
// A step that fails skips the stages after it. The walk always puts back what
// it changed on the parent and the child's pool size; the child itself stays,
// for diagnosis.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/session"
)

const (
	childWalkID       = "SOV-G15"
	childWalkRequest  = "ACCEPT_CHILD_REQUEST"
	childWalkPolicy   = "gate-sov-g15-egress"
	childWalkRoot     = "platform/root/"
	childWalkEntry    = childWalkPolicy + ".yaml" // the policy's entry in the resources of the folder
	childWalkPolicyAt = childWalkRoot + childWalkEntry
	childWalkVarsAt   = childWalkRoot + "sovereign-variables.yaml"
	// childWalkListAt lists the resources Flux applies from the folder: a
	// file it does not list is never applied.
	childWalkListAt  = childWalkRoot + "kustomization.yaml"
	childWalkCCNP    = "ciliumclusterwidenetworkpolicies.cilium.io"
	childWalkApp     = "bp-wordpress-tenant"
	childWalkControl = "kubernetes.default.svc"
	childWalkFailed  = "an earlier step of the child walk failed"

	// childWalkPod is the probe Pod: name, namespace, node and image.
	childWalkPod = `{"apiVersion":"v1","kind":"Pod","metadata":{"name":%q,"namespace":%q,"labels":{"app.kubernetes.io/name":"gate-sov-g15-probe"}},` +
		`"spec":{"nodeName":%q,"restartPolicy":"Never","automountServiceAccountToken":false,"tolerations":[{"operator":"Exists"}],` +
		`"securityContext":{"runAsNonRoot":true,"runAsUser":65534,"runAsGroup":65534,"seccompProfile":{"type":"RuntimeDefault"}},` +
		`"containers":[{"name":"probe","image":%q,"command":["sleep","900"],` +
		`"securityContext":{"allowPrivilegeEscalation":false,"readOnlyRootFilesystem":true,"capabilities":{"drop":["ALL"]}},` +
		`"resources":{"requests":{"cpu":"10m","memory":"16Mi"},"limits":{"cpu":"100m","memory":"64Mi"}}}]}}`

	// childWalkScript runs as sh -s -- /host egress <host>...: it opens TCP
	// port 443 of every host and prints open=, closed= or unresolved=.
	childWalkScript = `shift 2
command -v nc >/dev/null 2>&1 || { echo nc=missing; exit 0; }
for h in "$@"; do
  out=$(nc -z -w 5 "$h" 443 2>&1 </dev/null)
  case $? in
    0) echo "open=$h" ;;
    *) case $out in *"bad address"*) echo "unresolved=$h" ;; *) echo "closed=$h" ;; esac ;;
  esac
done
`
)

var (
	// childWalkHosts are the company hosts the parent must not need.
	childWalkHosts = []string{"github.com", "ghcr.io", "harbor.openova.io", "openova.io", "console.openova.io",
		"registry-1.docker.io", "quay.io", "registry.k8s.io"}
	childWalkMode = regexp.MustCompile(`(?m)^([ \t]*)SOVEREIGN_MODE:(.*)$`)
	childWalkData = regexp.MustCompile(`(?m)^data:[ \t]*$`)
	// childWalkIndent finds the indent of the first key after data:.
	childWalkIndent  = regexp.MustCompile(`^\n(?:[ \t]*\n)*([ \t]+)\S`)
	childWalkComment = regexp.MustCompile(`[ \t]#`)
	// childWalkLabel is one DNS label: the child's name inside the parent's
	// zone when the request names no FQDN.
	childWalkLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

type childWalkCheck struct {
	kubectl     kubectlFunc
	now         func() time.Time
	sleep       func(ctx context.Context, d time.Duration) error
	applied     time.Duration // a commit of the fleet reaches the cluster
	born        time.Duration // the parent serves the child's kubeconfig
	independent time.Duration // the child is Independent, counted from the request
	joined      time.Duration // the node a grown pool adds joins Ready
	every       time.Duration
	cleanup     time.Duration // bounds each step of the cleanup
	env         func(string) string
	read        func(string) ([]byte, error)
	lookup      func(ctx context.Context, host string) ([]string, error)
	newAPI      func(base, session string) *api.Client
	child       []Check
	install     func(ctx context.Context, cc *CheckContext, org, app string) error
}

func init() {
	RegisterCheck(childWalkCheck{kubectl: kube.Region.Run, now: time.Now, sleep: zeroTouchHandoverSleep,
		applied: 15 * time.Minute, born: 2 * time.Hour, independent: 4 * time.Hour, joined: cldG04Wait, every: 30 * time.Second,
		cleanup: 30 * time.Minute, env: os.Getenv, read: os.ReadFile, lookup: net.DefaultResolver.LookupHost,
		newAPI: api.New, install: childWalkInstall,
		child: []Check{
			bornLocalCheck{kubectl: kube.Region.Run, get: kube.Region.GetList, settle: bornLocalSettle, every: bornLocalEvery},
			parentHoldsNothingCheck{kubectl: kube.Region.Run},
			parentSilentCheck{kubectl: kube.Region.Run, now: time.Now},
		}})
}

// childWalkInstall installs the Blueprint of the walk in a new Organization.
func childWalkInstall(ctx context.Context, cc *CheckContext, org, app string) error {
	if err := EnsureOrganization(ctx, cc, org); err != nil {
		return err
	}
	return InstallBlueprint(ctx, cc, org, childWalkApp, app, nil)
}

func (childWalkCheck) ID() string { return childWalkID }

// childWalkRec numbers the steps of the walk and of the checks it runs on the
// child in one sequence and notes a step that does not pass.
type childWalkRec struct {
	rec    StepRecorder
	n      *int
	bad    *bool
	prefix string
}

func (w childWalkRec) Step(_, name string, fn func(ev Evidence) error) {
	*w.n++
	passed := false
	w.rec.Step(fmt.Sprintf("%s.%d", childWalkID, *w.n), w.prefix+name, func(ev Evidence) error {
		err := fn(ev)
		passed = err == nil
		return err
	})
	if !passed {
		*w.bad = true
	}
}

func (w childWalkRec) Skip(_, name, reason string) {
	*w.n++
	w.rec.Skip(fmt.Sprintf("%s.%d", childWalkID, *w.n), w.prefix+name, reason)
}

type childWalkFile struct{ sha, content string }

// childWalkVars is what the walk changed in the variables file of a region:
// the file before and after its commit, the SOVEREIGN_MODE line before it
// (empty when there was none) and the mode that line set.
type childWalkVars struct{ old, wrote, line, mode string }

type childWalkPool struct {
	Region   string `json:"region"`
	Name     string `json:"name"`
	Replicas int    `json:"replicas"`
	Error    string `json:"error"`
}

// childWalk is the state of one walk.
type childWalk struct {
	c          childWalkCheck
	cc         *CheckContext
	rec        childWalkRec
	body       []byte
	shape      []any // the regions of the request, when it names none
	fqdn       string
	folder     map[string]string
	vars       map[string]*childWalkVars
	policy     map[string]bool
	replicas   map[string]string
	deployment string
	created    time.Time
	kubeconfig string
	child      kube.Region
	childFQDN  string
	childAPI   *api.Client
	custody    *ParentCustody
	pool       *childWalkPool
}

func (c childWalkCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	if cc.API == nil {
		return errors.New("the child walk needs the session of the parent's owner (--session)")
	}
	at := strings.TrimSpace(c.env(childWalkRequest))
	if at == "" {
		return fmt.Errorf("%s names no file with the body of the request for the child", childWalkRequest)
	}
	raw, err := c.read(at)
	if err != nil {
		return fmt.Errorf("%s: %w", childWalkRequest, err)
	}
	var body map[string]any
	if json.Unmarshal(raw, &body) != nil || body == nil {
		return fmt.Errorf("%s: %s is not a JSON object", childWalkRequest, at)
	}
	if s, _ := body["orgEmail"].(string); strings.TrimSpace(s) == "" {
		_, email, err := sessionClaims(cc.API.SessionValue())
		if err != nil {
			return fmt.Errorf("%s: %s names no orgEmail, and the e-mail of the owner's session cannot be read: %v", childWalkRequest, at, err)
		}
		body["orgEmail"] = email
		if raw, err = json.Marshal(body); err != nil {
			return err
		}
	}
	n, bad := 0, false
	w := &childWalk{c: c, cc: cc, rec: childWalkRec{rec: rec, n: &n, bad: &bad}, body: raw,
		folder: map[string]string{}, vars: map[string]*childWalkVars{}, policy: map[string]bool{}, replicas: map[string]string{}}
	stages := []struct {
		name string
		run  func(context.Context)
	}{
		{"the parent is Independent", w.parent},
		{"the parent runs in mothership mode", w.mode},
		{"the company hosts are closed to the parent", w.block},
		{"the parent creates the child", w.create},
		{"the child is born and Independent", w.born},
		{"the child walks its own checks", w.walk},
		{"the child installs an Application with the parent's API stopped", w.alone},
		{"the child adds a node to a node pool", w.scale},
	}
	for i, s := range stages {
		if bad {
			var names []string
			for _, r := range stages[i:] {
				names = append(names, r.name)
			}
			w.rec.Skip("", "not run: "+strings.Join(names, "; "), childWalkFailed)
			break
		}
		s.run(ctx)
	}
	w.restore(ctx)
	return nil
}

func (w *childWalk) failed() bool { return *w.rec.bad }

func (w *childWalk) git() cldG04Check { return cldG04Check{kubectl: w.c.kubectl} }

// parent is stage 1.
func (w *childWalk) parent(ctx context.Context) {
	w.rec.Step("", "the parent names its FQDN and the fleet folder of every region", func(ev Evidence) error {
		vars, err := w.git().data(ctx, w.cc.Regions[0], "flux-system", "sovereign-variables")
		if err != nil {
			return err
		}
		w.fqdn = vars["SOVEREIGN_FQDN"]
		ev["fqdn"] = w.fqdn
		if !cldG04FQDN.MatchString(w.fqdn) {
			return fmt.Errorf("the parent's SOVEREIGN_FQDN %q is not a domain name", w.fqdn)
		}
		for _, r := range w.cc.Regions {
			folder, _, _, err := w.folderOf(ctx, r, w.fqdn)
			if err != nil {
				return err
			}
			w.folder[r.ID] = folder
		}
		ev["folders"] = w.folder
		return nil
	})
	if w.failed() {
		return
	}
	// The hand-over status record is the writer's: a second region holds none.
	w.rec.Step("", "the parent is Independent with its cutover complete", func(ev Evidence) error {
		ev["region"] = w.writer().ID
		return w.independentNow(ctx, w.writer(), ev)
	})
	if w.failed() || !w.shapeless() {
		return
	}
	w.rec.Step("", "the parent's own list of regions gives the shape of the child", func(ev Evidence) error {
		return w.shapeOfParent(ctx, ev)
	})
}

// shapeless says whether the request names no regions, so that the child
// takes those of the parent.
func (w *childWalk) shapeless() bool {
	var body struct {
		Regions any `json:"regions"`
	}
	if json.Unmarshal(w.body, &body) != nil {
		return false
	}
	list, ok := body.Regions.([]any)
	return body.Regions == nil || ok && len(list) == 0
}

// childWalkShape holds the keys a region of the child takes from the parent's
// own list as they stand there. Its cloudRegion is not one of them: the list
// holds a canonical name there, the base inputs the cloud's own.
var childWalkShape = []string{"provider", "controlPlaneSize", "workerSize", "workerCount"}

// shapeOfParent builds the regions of the request from the parent: one for
// each of its regions, in the same order. It runs before the first change on
// the parent and names the region it refuses.
func (w *childWalk) shapeOfParent(ctx context.Context, ev Evidence) error {
	list, err := w.regionList(ctx)
	if err != nil {
		return err
	}
	if len(list) != len(w.cc.Regions) {
		return fmt.Errorf("the parent's own list names %d regions, the run %d", len(list), len(w.cc.Regions))
	}
	var shape []any
	var providers, clouds []string
	nth := map[string]int{} // the regions of each provider so far
	for i, r := range w.cc.Regions {
		vars, err := w.git().data(ctx, r, "flux-system", "sovereign-variables")
		if err != nil {
			return fmt.Errorf("region %d (%s): %w", i, r.ID, err)
		}
		provider, _ := list[i]["provider"].(string)
		if provider == "" || provider != vars["PROVIDER"] {
			return fmt.Errorf("region %d (%s): the parent's own list names the provider %q, the region itself %q", i, r.ID, provider, vars["PROVIDER"])
		}
		inputs, err := w.git().document(ctx, r, "sovereign-base-inputs", "inputs.auto.tfvars.json")
		if err != nil {
			return fmt.Errorf("region %d (%s): the base inputs cannot be read: %w", i, r.ID, err)
		}
		// The base inputs of a region hold the regions of its provider alone,
		// in the order of the list.
		_, own := regionAddCodes(inputs)
		at := nth[provider]
		nth[provider]++
		if at >= len(own) || strings.TrimSpace(own[at]) == "" {
			return fmt.Errorf("region %d (%s): its base inputs hold no cloud region for it: %q", i, r.ID, own)
		}
		region := map[string]any{"cloudRegion": own[at]}
		for _, k := range childWalkShape {
			if v, ok := list[i][k]; ok {
				region[k] = v
			}
		}
		shape, providers, clouds = append(shape, region), append(providers, provider), append(clouds, own[at])
	}
	ev["parent_providers"], ev["parent_cloud_regions"] = providers, clouds
	w.shape = shape
	return nil
}

// regionList is the list of regions the parent holds of itself, as its API
// reads it: a JSON array, or a JSON string that holds the array.
func (w *childWalk) regionList(ctx context.Context) ([]map[string]any, error) {
	const at = "catalyst-system/sovereign-fqdn regionsJson"
	d, err := w.git().data(ctx, w.writer(), "catalyst-system", "sovereign-fqdn")
	if err != nil {
		return nil, err
	}
	raw := strings.TrimSpace(d["regionsJson"])
	var inner string
	if json.Unmarshal([]byte(raw), &inner) == nil {
		raw = strings.TrimSpace(inner)
	}
	if raw == "" {
		return nil, fmt.Errorf("the parent holds no list of its regions (%s of region %s)", at, w.writer().ID)
	}
	var list []map[string]any
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, fmt.Errorf("the parent's list of its regions (%s of region %s): %w", at, w.writer().ID, err)
	}
	return list, nil
}

// writer is the first region of the parent: the one that holds the hand-over
// status record, runs catalyst-api and takes the commits of every region's
// fleet folder.
func (w *childWalk) writer() kube.Region { return w.cc.Regions[0] }

// folderOf is the fleet folder, FQDN and region id of the Kustomization that
// applies region; fqdn, when given, must match.
func (w *childWalk) folderOf(ctx context.Context, r kube.Region, fqdn string) (folder, owner, id string, err error) {
	o, err := w.git().object(ctx, r, "get", cldG04Kustom, "sovereign-region", "-n", "flux-system", "-o", "json")
	if err != nil {
		return "", "", "", err
	}
	if o == nil {
		return "", "", "", fmt.Errorf("region %s has no Kustomization flux-system/sovereign-region", r.ID)
	}
	path := o.Str("spec", "path")
	m := cldG04Folder.FindStringSubmatch(path)
	if m == nil || (fqdn != "" && m[1] != fqdn) {
		return "", "", "", fmt.Errorf("the Kustomization sovereign-region of region %s applies %q, not a region folder of %s", r.ID, path, nonEmpty(fqdn, "a Sovereign"))
	}
	return strings.TrimPrefix(path, "./"), m[1], m[2], nil
}

func (w *childWalk) independentNow(ctx context.Context, r kube.Region, ev Evidence) error {
	s, err := parentHoldsNothingCheck{kubectl: w.c.kubectl}.status(ctx, r)
	if err != nil {
		return err
	}
	ev["phase"], ev["cutover_complete"] = s["phase"], s["cutoverComplete"]
	if s["phase"] != zeroTouchHandoverIndependent || s["cutoverComplete"] != "true" {
		return fmt.Errorf("region %s is in phase %q with cutoverComplete %q, want %s and true", r.ID, s["phase"], s["cutoverComplete"], zeroTouchHandoverIndependent)
	}
	return nil
}

// mode is stage 2.
func (w *childWalk) mode(ctx context.Context) {
	for _, r := range w.cc.Regions {
		at := w.folder[r.ID] + "/" + childWalkVarsAt
		w.rec.Step("", "the fleet of region "+r.ID+" sets mothership mode", func(ev Evidence) error {
			ev["path"] = at
			f, err := w.file(ctx, at)
			if err != nil {
				return err
			}
			if f == nil {
				return fmt.Errorf("the fleet holds no %s", at)
			}
			was, _ := childWalkModeOf(f.content)
			ev["mode_before"] = was
			if was == "mothership" {
				ev["action"] = "none: the file sets mothership mode already"
				return nil
			}
			next, err := childWalkMothership(f.content)
			if err != nil {
				return fmt.Errorf("%s: %w", at, err)
			}
			// Noted before the commit: a commit whose answer is lost may
			// still land, and the cleanup reads the file to tell.
			w.vars[r.ID] = &childWalkVars{old: f.content, wrote: next, line: childWalkMode.FindString(f.content), mode: was}
			ev["action"] = "commit"
			return w.commit(ctx, []map[string]string{childWalkChange("update", at, next, f.sha)},
				"Run the parent in mothership mode for the child walk", ev)
		})
	}
	if w.failed() {
		return
	}
	for _, r := range w.cc.Regions {
		w.rec.Step("", "region "+r.ID+" of the parent applies mothership mode", func(ev Evidence) error {
			return w.await(ctx, w.c.applied, func() (bool, string, error) {
				d, err := w.git().data(ctx, r, "flux-system", "sovereign-variables")
				if err != nil {
					return false, err.Error(), nil
				}
				ev["mode"] = d["SOVEREIGN_MODE"]
				return d["SOVEREIGN_MODE"] == "mothership", "SOVEREIGN_MODE " + strconv.Quote(d["SOVEREIGN_MODE"]), nil
			})
		})
	}
	if w.failed() {
		return
	}
	w.rec.Step("", "the parent's API answers that it runs in mothership mode", func(ev Evidence) error {
		return w.await(ctx, w.c.applied, func() (bool, string, error) {
			var self struct {
				Mode string `json:"mode"`
			}
			if _, err := w.cc.API.Get(ctx, "/api/v1/sovereign/self", &self); err != nil {
				return false, err.Error(), nil
			}
			ev["mode"] = self.Mode
			return self.Mode == "mothership", "mode " + strconv.Quote(self.Mode), nil
		})
	})
}

// childWalkMothership sets SOVEREIGN_MODE to mothership in a variables file;
// a new line takes the indent of the first key of data:.
func childWalkMothership(s string) (string, error) {
	if m := childWalkMode.FindStringSubmatchIndex(s); m != nil {
		return s[:m[0]] + s[m[2]:m[3]] + `SOVEREIGN_MODE: "mothership"` + s[m[1]:], nil
	}
	loc := childWalkData.FindStringIndex(s)
	if loc == nil {
		return "", errors.New("the variables file has no data: block")
	}
	indent := "  "
	if m := childWalkIndent.FindStringSubmatch(s[loc[1]:]); m != nil {
		indent = m[1]
	}
	return s[:loc[1]] + "\n" + indent + `SOVEREIGN_MODE: "mothership"` + s[loc[1]:], nil
}

// childWalkModeOf is the value SOVEREIGN_MODE has in a variables file, quoted
// or not; false when the file sets none.
func childWalkModeOf(s string) (string, bool) {
	m := childWalkMode.FindStringSubmatch(s)
	if m == nil {
		return "", false
	}
	return childWalkScalar(m[2]), true
}

// childWalkPutMode puts line in place of the SOVEREIGN_MODE line of s, or
// removes that line when line is empty.
func childWalkPutMode(s, line string) string {
	m := childWalkMode.FindStringIndex(s)
	if m == nil {
		return s
	}
	if line != "" {
		return s[:m[0]] + line + s[m[1]:]
	}
	end := m[1]
	if end < len(s) && s[end] == '\n' {
		end++
	}
	return s[:m[0]] + s[end:]
}

// childWalkScalar is the value of a plain or quoted YAML scalar, without a
// comment after it.
func childWalkScalar(v string) string {
	v = strings.TrimSpace(v)
	if v != "" && (v[0] == '"' || v[0] == '\'') {
		if i := strings.IndexByte(v[1:], v[0]); i >= 0 {
			return v[1 : i+1]
		}
		return v[1:]
	}
	if strings.HasPrefix(v, "#") {
		return ""
	}
	if loc := childWalkComment.FindStringIndex(v); loc != nil {
		v = v[:loc[0]]
	}
	return strings.TrimSpace(v)
}

// childWalkListed adds name to, or removes it from, the top-level block list
// resources of a kustomization.yaml; s comes back unchanged when there is
// nothing to do.
func childWalkListed(s, name string, add bool) (string, error) {
	lines := strings.SplitAfter(s, "\n")
	key := -1
	for i, l := range lines {
		if strings.HasPrefix(l, "resources:") {
			if childWalkScalar(strings.TrimPrefix(l, "resources:")) != "" {
				return "", errors.New("resources is not a block list")
			}
			key = i
			break
		}
	}
	if key < 0 {
		if !add {
			return s, nil
		}
		if s != "" && !strings.HasSuffix(s, "\n") {
			s += "\n"
		}
		return s + "resources:\n- " + name + "\n", nil
	}
	indent, last, seen := "", key, false
	var drop []int
	for j := key + 1; j < len(lines); j++ {
		l := strings.TrimRight(lines[j], "\r\n")
		body := strings.TrimLeft(l, " \t")
		if body == "" || body[0] == '#' {
			continue
		}
		if body != "-" && !strings.HasPrefix(body, "- ") {
			if len(body) == len(l) {
				break // a key at the top ends the list
			}
			continue // a line inside an item
		}
		pad := l[:len(l)-len(body)]
		if !seen {
			indent, seen = pad, true
		} else if pad != indent {
			continue // an item of a list inside an item
		}
		last = j
		if strings.TrimPrefix(childWalkScalar(body[1:]), "./") == name {
			drop = append(drop, j)
		}
	}
	if add {
		if len(drop) > 0 {
			return s, nil
		}
		if !strings.HasSuffix(lines[last], "\n") {
			lines[last] += "\n"
		}
		lines[last] += indent + "- " + name + "\n"
		return strings.Join(lines, ""), nil
	}
	for i := len(drop) - 1; i >= 0; i-- {
		lines = append(lines[:drop[i]], lines[drop[i]+1:]...)
	}
	return strings.Join(lines, ""), nil
}

// block is stage 3.
func (w *childWalk) block(ctx context.Context) {
	var cidrs []string
	w.rec.Step("", "every company host resolves to an address a policy can deny", func(ev Evidence) error {
		seen, have := map[string][]string{}, map[string]bool{}
		for _, h := range childWalkHosts {
			addrs, err := w.c.lookup(ctx, h)
			if err != nil {
				return fmt.Errorf("%s does not resolve: %w", h, err)
			}
			if len(addrs) == 0 {
				return fmt.Errorf("%s resolves to no address", h)
			}
			seen[h] = addrs
			for _, a := range addrs {
				ip := net.ParseIP(a)
				var c string
				switch {
				case ip == nil:
					return fmt.Errorf("%s resolves to %q, not an address", h, a)
				case ip.To4() != nil:
					c = ip.String() + "/32"
				default:
					c = ip.String() + "/128"
				}
				if !have[c] {
					have[c] = true
					cidrs = append(cidrs, c)
				}
			}
		}
		ev["addresses"] = seen
		return nil
	})
	if w.failed() {
		return
	}
	policy := childWalkPolicyDoc(cidrs)
	for _, r := range w.cc.Regions {
		at, listAt := w.folder[r.ID]+"/"+childWalkPolicyAt, w.folder[r.ID]+"/"+childWalkListAt
		w.rec.Step("", "the fleet of region "+r.ID+" holds and lists the egress policy", func(ev Evidence) error {
			ev["path"], ev["cidrs"] = at, cidrs
			f, err := w.file(ctx, at)
			if err != nil {
				return err
			}
			list, err := w.file(ctx, listAt)
			if err != nil {
				return err
			}
			if list == nil {
				return fmt.Errorf("the fleet holds no %s", listAt)
			}
			listed, err := childWalkListed(list.content, childWalkEntry, true)
			if err != nil {
				return fmt.Errorf("%s: %w", listAt, err)
			}
			// Flux applies only the files the kustomization lists: the
			// policy and its entry go in one commit.
			var changes []map[string]string
			switch {
			case f == nil:
				changes = append(changes, childWalkChange("create", at, policy, ""))
			case f.content != policy:
				changes = append(changes, childWalkChange("update", at, policy, f.sha))
			}
			if listed != list.content {
				changes = append(changes, childWalkChange("update", listAt, listed, list.sha))
			}
			// The policy is the walk's own: the cleanup removes it even when
			// an earlier walk left it behind.
			w.policy[r.ID] = true
			if len(changes) == 0 {
				ev["action"] = "none: the fleet holds and lists the policy already"
				return nil
			}
			ev["action"] = "commit"
			return w.commit(ctx, changes, "Close the company hosts to the parent for the child walk", ev)
		})
	}
	if w.failed() {
		return
	}
	for _, r := range w.cc.Regions {
		w.rec.Step("", "region "+r.ID+" of the parent applies the egress policy", func(ev Evidence) error {
			return w.await(ctx, w.c.applied, func() (bool, string, error) {
				o, err := w.git().object(ctx, r, "get", childWalkCCNP, childWalkPolicy, "--ignore-not-found", "-o", "json")
				if err != nil {
					return false, err.Error(), nil
				}
				ev["applied"] = o != nil
				return o != nil, "no " + childWalkCCNP + " " + childWalkPolicy, nil
			})
		})
	}
	if w.failed() {
		return
	}
	probe := secProbe{id: childWalkID, prefix: "gate-sov-g15", mode: "egress",
		what: "the company hosts are closed and the API server is open from a Pod", pod: childWalkPod,
		script: childWalkScript, selector: "kubernetes.io/os=linux", kubectl: w.c.kubectl,
		setup: func(context.Context, kube.Region, string) ([]string, error) {
			return append([]string{childWalkControl}, childWalkHosts...), nil
		},
		judge: childWalkJudge}
	if err := probe.run(ctx, w.cc, w.rec); err != nil {
		w.rec.Step("", "the probe of the company hosts runs", func(Evidence) error { return err })
	}
}

// childWalkPolicyDoc is the cluster-wide policy that denies egress to cidrs.
func childWalkPolicyDoc(cidrs []string) string {
	var b strings.Builder
	b.WriteString("apiVersion: cilium.io/v2\nkind: CiliumClusterwideNetworkPolicy\nmetadata:\n  name: " + childWalkPolicy +
		"\n  labels:\n    app.kubernetes.io/managed-by: flux\nspec:\n  endpointSelector: {}\n" +
		"  enableDefaultDeny:\n    egress: false\n    ingress: false\n  egressDeny:\n    - toCIDRSet:\n")
	for _, c := range cidrs {
		b.WriteString("        - cidr: " + c + "\n")
	}
	return b.String()
}

// childWalkJudge passes when the API server is open and every company host is
// closed; a host the probe did not report is not measured and fails.
func childWalkJudge(v probeValues, ev Evidence) error {
	ev["open"], ev["closed"], ev["unresolved"] = v["open"], v["closed"], v["unresolved"]
	if len(v["nc"]) > 0 {
		return errors.New("the probe image has no nc: nothing was measured")
	}
	state := map[string]string{}
	for _, k := range []string{"open", "closed", "unresolved"} {
		for _, h := range v[k] {
			state[h] = k
		}
	}
	if state[childWalkControl] != "open" {
		return fmt.Errorf("the API server %s is %s from the Pod, want open: the probe cannot tell a closed host from a broken network",
			childWalkControl, nonEmpty(state[childWalkControl], "not measured"))
	}
	var open []string
	for _, h := range childWalkHosts {
		if state[h] != "closed" {
			open = append(open, h+" "+nonEmpty(state[h], "not measured"))
		}
	}
	if len(open) > 0 {
		return fmt.Errorf("company hosts not closed from the Pod: %s", strings.Join(open, ", "))
	}
	return nil
}

// create is stage 4.
func (w *childWalk) create(ctx context.Context) {
	w.rec.Step("", "the parent's API accepts the request for a child", func(ev Evidence) error {
		body, err := w.placed(ctx, ev)
		if err != nil {
			return err
		}
		ev["action"] = "POST /api/v1/deployments"
		resp, err := w.cc.API.Do(ctx, http.MethodPost, "/api/v1/deployments", json.RawMessage(body))
		if err != nil {
			return err
		}
		ev["status"] = resp.Status
		if resp.Status != http.StatusCreated {
			return fmt.Errorf("the parent answers %d to the request for a child, want 201: %s", resp.Status, api.Snippet(resp.Body))
		}
		var d struct {
			ID string `json:"id"`
		}
		if err := resp.JSON(&d); err != nil || d.ID == "" {
			return fmt.Errorf("the parent's answer names no deployment: %s", api.Snippet(resp.Body))
		}
		w.deployment, w.created = d.ID, w.c.now()
		ev["deployment"] = d.ID
		return nil
	})
}

// placed is the body of the request. A body that names no regions takes the
// shape of the parent, and the provider of its first region where it names no
// provider. Each region a body does name without cloudRegion is placed in the cloud region of the parent's region at the same
// place (the base inputs of the writer): the child lives in the parent's cloud
// account, and a committed body names no region of an installation. A body
// that names no sovereignFQDN takes the name <sovereignSubdomain>.<the
// parent's FQDN>: a name inside the parent's own zone, which the parent's DNS
// delegates itself, so no pool manager, registrar or company host is asked.
func (w *childWalk) placed(ctx context.Context, ev Evidence) ([]byte, error) {
	var body map[string]any
	if err := json.Unmarshal(w.body, &body); err != nil {
		return nil, err
	}
	named := false
	if s, _ := body["sovereignFQDN"].(string); strings.TrimSpace(s) == "" {
		label, _ := body["sovereignSubdomain"].(string)
		if !childWalkLabel.MatchString(label) {
			return nil, fmt.Errorf("the request names no sovereignFQDN, and its sovereignSubdomain %q is not a DNS label to name the child inside the parent's zone", label)
		}
		body["sovereignFQDN"] = label + "." + w.fqdn
		ev["child_fqdn"], named = body["sovereignFQDN"], true
	}
	if len(w.shape) > 0 {
		var providers, clouds []string
		for _, x := range w.shape {
			r := x.(map[string]any)
			providers, clouds = append(providers, r["provider"].(string)), append(clouds, r["cloudRegion"].(string))
		}
		body["regions"], named = w.shape, true
		if s, _ := body["provider"].(string); strings.TrimSpace(s) == "" {
			body["provider"] = providers[0]
		}
		ev["child_providers"], ev["parent_cloud_regions"] = providers, clouds
	}
	regions, _ := body["regions"].([]any)
	var open []int
	for i, x := range regions {
		r, ok := x.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("region %d of the request is not an object", i)
		}
		if s, _ := r["cloudRegion"].(string); strings.TrimSpace(s) == "" {
			open = append(open, i)
		}
	}
	if len(open) == 0 {
		if named {
			return json.Marshal(body)
		}
		return w.body, nil
	}
	inputs, err := w.git().document(ctx, w.writer(), "sovereign-base-inputs", "inputs.auto.tfvars.json")
	if err != nil {
		return nil, err
	}
	_, clouds := regionAddCodes(inputs)
	ev["parent_cloud_regions"] = clouds
	for _, i := range open {
		if i >= len(clouds) || clouds[i] == "" {
			return nil, fmt.Errorf("region %d of the request names no cloudRegion, and the parent's base inputs give no cloud region at that place: %q", i, clouds)
		}
		regions[i].(map[string]any)["cloudRegion"] = clouds[i]
	}
	return json.Marshal(body)
}

// born is stage 5.
func (w *childWalk) born(ctx context.Context) {
	dep := "/api/v1/deployments/" + url.PathEscape(w.deployment)
	w.rec.Step("", "the parent serves the child's kubeconfig", func(ev Evidence) error {
		var cfg []byte
		err := w.await(ctx, w.c.born, func() (bool, string, error) {
			var d struct {
				Status string `json:"status"`
			}
			if _, err := w.cc.API.Get(ctx, dep, &d); err != nil {
				return false, err.Error(), nil
			}
			ev["deployment_status"] = d.Status
			if d.Status == "failed" {
				return false, "", fmt.Errorf("the deployment %s of the child failed", w.deployment)
			}
			resp, err := w.cc.API.Do(ctx, http.MethodGet, dep+"/kubeconfig", nil)
			if err != nil {
				return false, err.Error(), nil
			}
			if resp.Status != http.StatusOK || len(resp.Body) == 0 {
				return false, fmt.Sprintf("deployment %s, kubeconfig answer %d", d.Status, resp.Status), nil
			}
			cfg = resp.Body
			return true, "", nil
		})
		if err != nil {
			return err
		}
		f, err := os.CreateTemp("", "sov-g15-*.kubeconfig")
		if err != nil {
			return err
		}
		w.kubeconfig = f.Name()
		_, err = f.Write(cfg)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		ev["kubeconfig_bytes"] = len(cfg)
		return err
	})
	if w.failed() {
		return
	}
	w.rec.Step("", "the child names its FQDN and region", func(ev Evidence) error {
		w.child = kube.Region{ID: "child", Kubeconfig: w.kubeconfig, Kubectl: w.cc.Regions[0].Kubectl, Retry: w.cc.Regions[0].Retry}
		_, fqdn, id, err := w.folderOf(ctx, w.child, "")
		if err != nil {
			return err
		}
		ev["fqdn"], ev["region"] = fqdn, id
		if fqdn == w.fqdn {
			return fmt.Errorf("the kubeconfig the parent serves for %s reaches the parent %s", w.deployment, fqdn)
		}
		w.child.ID, w.childFQDN = id, fqdn
		return nil
	})
	if w.failed() {
		return
	}
	w.rec.Step("", "the child is Independent with its cutover complete", func(ev Evidence) error {
		left := w.c.independent - w.c.now().Sub(w.created)
		return w.await(ctx, left, func() (bool, string, error) {
			if err := w.independentNow(ctx, w.child, ev); err != nil {
				return false, err.Error(), nil
			}
			return true, "", nil
		})
	})
}

// walk is stage 6.
func (w *childWalk) walk(ctx context.Context) {
	w.rec.Step("", "the child names the parent", func(ev Evidence) error {
		d, err := w.git().data(ctx, w.child, "flux-system", "sovereign-variables")
		if err != nil {
			return err
		}
		ev["origin_parent_fqdn"] = d["ORIGIN_PARENT_FQDN"]
		if d["ORIGIN_PARENT_FQDN"] != w.fqdn {
			return fmt.Errorf("the child names the parent %q, want %s", d["ORIGIN_PARENT_FQDN"], w.fqdn)
		}
		return nil
	})
	w.rec.Step("", "the owner signs in to the child", func(ev Evidence) error {
		_, email, err := sessionClaims(w.cc.API.SessionValue())
		if err != nil {
			return err
		}
		key, err := signerKey(ctx, w.child, w.c.kubectl)
		if err != nil {
			return err
		}
		out, err := w.c.kubectl(w.child, ctx, nil, "-n", "catalyst-system", "get", "deploy", "catalyst-api", "-o",
			`jsonpath={.spec.template.spec.containers[*].env[?(@.name=="CATALYST_PIN_ISSUER")].value}`)
		if err != nil {
			return err
		}
		issuer := nonEmpty(strings.TrimSpace(string(out)), "https://console."+w.childFQDN)
		tok, err := session.Mint(key, session.Claims{Issuer: issuer, Email: email, TTL: renewTTL, Now: w.c.now()})
		if err != nil {
			return err
		}
		w.childAPI = w.c.newAPI("https://console."+w.childFQDN, tok)
		var who struct {
			Email string `json:"email"`
		}
		if _, err := w.childAPI.Get(ctx, "/api/v1/whoami", &who); err != nil {
			return err
		}
		ev["issuer"], ev["email"] = issuer, who.Email
		if who.Email != email {
			return fmt.Errorf("the child knows the session as %q, want %s", who.Email, email)
		}
		return nil
	})
	w.rec.Step("", "the parent reports what it holds of the child", func(ev Evidence) error {
		resp, err := w.cc.API.Do(ctx, http.MethodGet, "/api/v1/deployments/"+url.PathEscape(w.deployment)+"/custody", nil)
		if err != nil {
			return err
		}
		if resp.Status != http.StatusOK {
			return fmt.Errorf("the parent answers %d to the custody report, want 200: %s", resp.Status, api.Snippet(resp.Body))
		}
		var c ParentCustody
		var all struct {
			Holds map[string]any `json:"holds"`
		}
		if resp.JSON(&c) != nil || resp.JSON(&all) != nil {
			return fmt.Errorf("the custody report is not JSON: %s", api.Snippet(resp.Body))
		}
		c.AllHolds = all.Holds
		ev["deployment"], ev["state"] = c.DeploymentID, c.State
		if c.DeploymentID != w.deployment {
			return fmt.Errorf("the custody report is of %q, want %s", c.DeploymentID, w.deployment)
		}
		w.custody = &c
		return nil
	})
	if w.failed() {
		return
	}
	cc := w.childCC()
	for _, ch := range w.c.child {
		sub := w.rec
		sub.prefix = "on the child, " + ch.ID() + ": "
		if err := ch.Run(ctx, cc, sub); err != nil {
			sub.Step("", "the check runs", func(Evidence) error { return err })
		}
	}
}

func (w *childWalk) childCC() *CheckContext {
	return &CheckContext{RunIn: w.cc.RunIn, Regions: []kube.Region{w.child}, API: w.childAPI, Candidate: w.cc.Candidate,
		RepoRoot: w.cc.RepoRoot, Caps: w.cc.Caps, Deploy: &DeploymentInfo{ID: w.deployment, ParentCustody: w.custody}}
}

// alone is stage 7.
func (w *childWalk) alone(ctx context.Context) {
	// catalyst-api runs where the parent takes writes, the first region; a
	// region that runs none has nothing to stop.
	w.rec.Step("", "the parent's API is stopped in every region that runs it", func(ev Evidence) error {
		for _, r := range w.cc.Regions {
			out, err := w.c.kubectl(r, ctx, nil, "-n", "catalyst-system", "get", "deploy", "catalyst-api", "--ignore-not-found", "-o", "jsonpath={.spec.replicas}")
			if err != nil {
				return err
			}
			n := strings.TrimSpace(string(out))
			if n == "" {
				ev[r.ID] = "runs no catalyst-api"
				continue
			}
			if _, err := strconv.Atoi(n); err != nil {
				return fmt.Errorf("the Deployment catalyst-system/catalyst-api of region %s has replicas %q", r.ID, n)
			}
			w.replicas[r.ID] = n
			ev[r.ID] = "scale deploy/catalyst-api from " + n + " to 0 replicas"
			if _, err := w.c.kubectl(r, ctx, nil, "-n", "catalyst-system", "scale", "deploy/catalyst-api", "--replicas=0"); err != nil {
				return err
			}
		}
		if len(w.replicas) == 0 {
			return errors.New("no region of the parent runs the Deployment catalyst-system/catalyst-api")
		}
		return nil
	})
	if w.failed() {
		return
	}
	w.rec.Step("", "the parent's API does not answer", func(ev Evidence) error {
		probe := w.c.newAPI(w.cc.API.Base, w.cc.API.SessionValue())
		return w.await(ctx, w.c.applied, func() (bool, string, error) {
			resp, err := probe.Do(ctx, http.MethodGet, "/api/v1/sovereign/self", nil)
			if err != nil {
				ev["answer"] = err.Error()
				return true, "", nil
			}
			ev["answer"] = resp.Status
			switch resp.Status {
			case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
				return true, "", nil
			}
			return false, fmt.Sprintf("it answers %d", resp.Status), nil
		})
	})
	if w.failed() {
		return
	}
	w.rec.Step("", "the child installs "+childWalkApp+" while the parent's API is stopped", func(ev Evidence) error {
		org := "gate-l2-" + strings.ToLower(NewRunID(w.c.now()))
		ev["organization"], ev["application"], ev["action"] = org, "l2-site", "install "+childWalkApp
		return w.c.install(ctx, w.childCC(), org, "l2-site")
	})
}

// scale is stage 8.
func (w *childWalk) scale(ctx context.Context) {
	w.rec.Step("", "the child adds a node to a node pool", func(ev Evidence) error {
		pools, most, err := w.pools(ctx)
		if err != nil {
			return err
		}
		// The API names maxReplicas only when it has a pool template; without
		// one it refuses every resize.
		if most == nil {
			return errors.New("the child's list of node pools names no maxReplicas: it offers no pool template, so no pool can grow")
		}
		ev["max_replicas"] = *most
		for _, p := range pools {
			if p.Error == "" && p.Replicas+1 <= *most {
				p := p
				w.pool = &p
				break
			}
		}
		if w.pool == nil {
			return fmt.Errorf("the child lists no node pool it can grow: %v", pools)
		}
		ev["pool"], ev["replicas_before"], ev["action"] = w.pool.Region+"/"+w.pool.Name, w.pool.Replicas, "PUT replicas"
		return w.resize(ctx, *w.pool, w.pool.Replicas+1, ev)
	})
	if w.failed() {
		return
	}
	w.rec.Step("", "the child's node pool shows the new size", func(ev Evidence) error {
		return w.await(ctx, w.c.applied, func() (bool, string, error) {
			pools, _, err := w.pools(ctx)
			if err != nil {
				return false, err.Error(), nil
			}
			for _, p := range pools {
				if p.Region == w.pool.Region && p.Name == w.pool.Name {
					ev["replicas"] = p.Replicas
					return p.Replicas == w.pool.Replicas+1, fmt.Sprintf("replicas %d", p.Replicas), nil
				}
			}
			return false, "the pool is not listed", nil
		})
	})
	if w.failed() {
		return
	}
	// The count is the walk's own write; the pool has grown only when the
	// node it adds has joined the child Ready (the observation of SOV-G10).
	want := w.pool.Replicas + 1
	w.rec.Step("", fmt.Sprintf("the child's node pool shows %d Ready nodes", want), func(ev Evidence) error {
		return w.await(ctx, w.c.joined, func() (bool, string, error) {
			_, _, nodes, err := w.git().observe(ctx, w.child, w.pool.Name)
			if err != nil {
				return false, "a read failed: " + err.Error(), nil
			}
			ready := []string{}
			for _, n := range nodes {
				if n.pool == w.pool.Name && n.ready {
					ready = append(ready, n.name)
				}
			}
			ev["ready_nodes"] = ready
			return len(ready) == want, fmt.Sprintf("%d Ready nodes with %s=%s %v", len(ready), cldG04PoolLabel, w.pool.Name, ready), nil
		})
	})
}

// pools is the child's list of node pools and its maxReplicas, nil when the
// list names none.
func (w *childWalk) pools(ctx context.Context) ([]childWalkPool, *int, error) {
	var l struct {
		Pools       []childWalkPool `json:"pools"`
		MaxReplicas *int            `json:"maxReplicas"`
	}
	if _, err := w.childAPI.Get(ctx, "/api/v1/sovereign/pools", &l); err != nil {
		return nil, nil, err
	}
	return l.Pools, l.MaxReplicas, nil
}

func (w *childWalk) resize(ctx context.Context, p childWalkPool, n int, ev Evidence) error {
	resp, err := w.childAPI.Do(ctx, http.MethodPut, "/api/v1/sovereign/pools/"+url.PathEscape(p.Region)+"/"+url.PathEscape(p.Name),
		map[string]int{"replicas": n})
	if err != nil {
		return err
	}
	ev["status"] = resp.Status
	if resp.Status != http.StatusAccepted {
		return fmt.Errorf("the child answers %d to %d replicas of pool %s/%s, want 202: %s", resp.Status, n, p.Region, p.Name, api.Snippet(resp.Body))
	}
	return nil
}

// restore puts back what the walk changed: the child's pool size, the
// parent's API, the egress policy and the mode. A failure fails the check.
func (w *childWalk) restore(ctx context.Context) {
	base := context.WithoutCancel(ctx)
	defer func() {
		if w.kubeconfig != "" {
			_ = os.Remove(w.kubeconfig)
		}
	}()
	rec := w.rec
	rec.prefix, rec.bad = "cleanup: ", new(bool)
	// Each step has its own time: a step that hangs does not take the time
	// of the steps after it.
	step := func(name string, fn func(ctx context.Context, ev Evidence) error) {
		rec.Step("", name, func(ev Evidence) error {
			ctx, cancel := context.WithTimeout(base, w.c.cleanup)
			defer cancel()
			return fn(ctx, ev)
		})
	}
	if w.pool != nil {
		step(fmt.Sprintf("the child's pool %s/%s is back to %d nodes", w.pool.Region, w.pool.Name, w.pool.Replicas), func(ctx context.Context, ev Evidence) error {
			return w.resize(ctx, *w.pool, w.pool.Replicas, ev)
		})
	}
	for _, r := range w.cc.Regions {
		n, ok := w.replicas[r.ID]
		if !ok {
			continue
		}
		step("the parent's API runs again in region "+r.ID, func(ctx context.Context, ev Evidence) error {
			ev["action"] = "scale deploy/catalyst-api --replicas=" + n
			if _, err := w.c.kubectl(r, ctx, nil, "-n", "catalyst-system", "scale", "deploy/catalyst-api", "--replicas="+n); err != nil {
				return err
			}
			_, err := w.c.kubectl(r, ctx, nil, "-n", "catalyst-system", "rollout", "status", "deploy/catalyst-api", "--timeout=10m")
			return err
		})
	}
	for _, r := range w.cc.Regions {
		if !w.policy[r.ID] {
			continue
		}
		at, listAt := w.folder[r.ID]+"/"+childWalkPolicyAt, w.folder[r.ID]+"/"+childWalkListAt
		step("the egress policy leaves the fleet of region "+r.ID, func(ctx context.Context, ev Evidence) error {
			f, err := w.file(ctx, at)
			if err != nil {
				return err
			}
			list, err := w.file(ctx, listAt)
			if err != nil {
				return err
			}
			var changes []map[string]string
			if f != nil {
				changes = append(changes, childWalkChange("delete", at, "", f.sha))
			}
			if list != nil {
				unlisted, err := childWalkListed(list.content, childWalkEntry, false)
				if err != nil {
					return fmt.Errorf("%s: %w", listAt, err)
				}
				if unlisted != list.content {
					changes = append(changes, childWalkChange("update", listAt, unlisted, list.sha))
				}
			}
			if len(changes) == 0 {
				ev["action"] = "none: the fleet neither holds nor lists the policy"
				return nil
			}
			ev["action"] = "commit"
			return w.commit(ctx, changes, "Open the company hosts again after the child walk", ev)
		})
		step("region "+r.ID+" of the parent drops the egress policy", func(ctx context.Context, ev Evidence) error {
			return w.await(ctx, w.c.applied, func() (bool, string, error) {
				o, err := w.git().object(ctx, r, "get", childWalkCCNP, childWalkPolicy, "--ignore-not-found", "-o", "json")
				if err != nil {
					return false, err.Error(), nil
				}
				return o == nil, "the policy is still applied", nil
			})
		})
	}
	for _, r := range w.cc.Regions {
		v := w.vars[r.ID]
		if v == nil {
			continue
		}
		at, want := w.folder[r.ID]+"/"+childWalkVarsAt, v.mode
		step("the fleet of region "+r.ID+" holds its variables as before the walk", func(ctx context.Context, ev Evidence) error {
			f, err := w.file(ctx, at)
			if err != nil {
				return err
			}
			if f == nil {
				return fmt.Errorf("the fleet holds no %s", at)
			}
			// Only the mode line is the walk's: what others changed in the
			// file during the walk stays.
			next := v.old
			if f.content != v.wrote {
				if now, _ := childWalkModeOf(f.content); now != "mothership" {
					want = now
					ev["action"] = "none: the file no longer sets mothership mode"
					return nil
				}
				next = childWalkPutMode(f.content, v.line)
			}
			ev["action"] = "commit"
			return w.commit(ctx, []map[string]string{childWalkChange("update", at, next, f.sha)},
				"Put the mode back after the child walk", ev)
		})
		// The mode before the walk was not mothership, or the walk would not
		// have changed it: the wait is for that mode itself.
		step("region "+r.ID+" of the parent leaves mothership mode", func(ctx context.Context, ev Evidence) error {
			ev["want"] = want
			return w.await(ctx, w.c.applied, func() (bool, string, error) {
				d, err := w.git().data(ctx, r, "flux-system", "sovereign-variables")
				if err != nil {
					return false, err.Error(), nil
				}
				ev["mode"] = d["SOVEREIGN_MODE"]
				return d["SOVEREIGN_MODE"] == want, "SOVEREIGN_MODE " + strconv.Quote(d["SOVEREIGN_MODE"]), nil
			})
		})
	}
}

// file reads a file of the fleet repository through the writer's catalyst-api;
// nil when it is absent.
func (w *childWalk) file(ctx context.Context, path string) (*childWalkFile, error) {
	out, err := w.c.kubectl(w.writer(), ctx, nil, "-n", "catalyst-system", "exec", "deploy/catalyst-api", "--", "sh", "-c", cldG04Read, "sh", path)
	if err != nil {
		return nil, err
	}
	body, status := cldG04Status(out)
	switch status {
	case "404":
		return nil, nil
	case "200":
	default:
		return nil, fmt.Errorf("the Git host answers %s to the read of %s: %s", status, path, cldG04Short(body))
	}
	var f struct {
		SHA     string `json:"sha"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(body, &f); err != nil || f.SHA == "" {
		return nil, fmt.Errorf("the Git host's answer for %s names no file: %s", path, cldG04Short(body))
	}
	content, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(f.Content, "\n", ""))
	if err != nil {
		return nil, fmt.Errorf("the content of %s is not base64: %v", path, err)
	}
	return &childWalkFile{sha: f.SHA, content: string(content)}, nil
}

// childWalkChange is one change of one file for commit; sha names the file
// as it was read and is empty for a create.
func childWalkChange(op, path, content, sha string) map[string]string {
	change := map[string]string{"operation": op, "path": path}
	if op != "delete" {
		change["content"] = base64.StdEncoding.EncodeToString([]byte(content))
	}
	if sha != "" {
		change["sha"] = sha
	}
	return change
}

// commit sends changes to the change-files route as ONE commit, in the form
// of the commit library (contract C4); a status other than 201 is an error
// with the Git host's words. The commit goes through the writer's
// catalyst-api, whatever region's folder it changes.
func (w *childWalk) commit(ctx context.Context, changes []map[string]string, summary string, ev Evidence) error {
	message := summary + "\n\nChange-Id: " + cldG04ChangeID(w.c.now()) + "\nRequested-By: " + cldG04Robot + "\nRequested-Via: api\n"
	body, err := json.Marshal(map[string]any{"branch": "main", "files": changes, "message": message})
	if err != nil {
		return err
	}
	what := make([]string, 0, len(changes))
	for _, c := range changes {
		what = append(what, c["operation"]+" "+c["path"])
	}
	ev["changes"], ev["through"] = what, w.writer().ID
	out, err := w.c.kubectl(w.writer(), ctx, bytes.NewReader(body), "-n", "catalyst-system", "exec", "-i", "deploy/catalyst-api", "--", "sh", "-c", cldG04Write)
	if err != nil {
		return err
	}
	answer, status := cldG04Status(out)
	ev["status"] = status
	if status != "201" {
		return fmt.Errorf("the Git host answers %s to the commit of %s, want 201: %s", status, strings.Join(what, ", "), cldG04Short(answer))
	}
	var done struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(answer, &done); err != nil || done.Commit.SHA == "" {
		return fmt.Errorf("the Git host answers 201 to the commit of %s but names no commit: %s", strings.Join(what, ", "), cldG04Short(answer))
	}
	ev["commit"] = done.Commit.SHA
	return nil
}

// await calls f until it is done, it fails or limit passes.
func (w *childWalk) await(ctx context.Context, limit time.Duration, f func() (bool, string, error)) error {
	start := w.c.now()
	for {
		done, state, err := f()
		if err != nil {
			return err
		}
		if done {
			return nil
		}
		if w.c.now().Sub(start) >= limit {
			return fmt.Errorf("not within %s; last seen: %s", limit, state)
		}
		if err := w.c.sleep(ctx, w.c.every); err != nil {
			return err
		}
	}
}
