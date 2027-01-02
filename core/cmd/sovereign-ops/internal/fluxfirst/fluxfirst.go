// Package fluxfirst brings an installation's Flux to the version its release
// needs before the kit of that release is applied (CTL-833), and takes its own
// account away when it has (SEC-656).
//
// The kit may use a field that an older Flux does not declare, and an older
// Flux refuses the whole kit for it, bp-flux included. So the step runs from
// bootstrap-secrets, on which bootstrap-kit depends: until the Job of this
// command is complete, Flux applies no kit entry of the new release.
//
// It is a level-based convergence, safe to run again at any point. With the
// controllers at Minimum or newer it moves nothing. Otherwise it moves the
// stored Flux objects to their storage version (the newer Flux no longer
// serves the old ones, and the API server refuses its definitions while an old
// version is recorded), gives the HelmRelease bp-flux the spec of the release
// and waits until the new controllers run. Then, in both cases, it takes the Job
// and its account out of what Flux applies (leave), as its last act: a run that
// was cut off anywhere before it leaves everything the next run needs.
package fluxfirst

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// The oldest Flux the kit may be applied by, and the oldest Flux this step can
// move from in one step. The guard kit-flux-schema reads both lines and holds
// the kit against the fields of these versions.
const (
	Minimum = "2.8.0"
	Floor   = "2.7.0"
)

// releaseFile is the release's own bp-flux slot, mounted from the ConfigMap
// that the folder clusters/_template/flux-first generates from the kit.
const releaseFile = "/etc/flux-first/03-flux.yaml"

const (
	bpFlux   = "/apis/helm.toolkit.fluxcd.io/v2/namespaces/flux-system/helmreleases/bp-flux"
	crds     = "/apis/apiextensions.k8s.io/v1/customresourcedefinitions/"
	merge    = "application/merge-patch+json"
	pageSize = 20
	runbook  = "runbooks, section 2.7.1"
	// own is the Kustomization that applies the Job and its account; its name
	// ends with Minimum, so that a newer Minimum is another object and runs again.
	own = "/apis/kustomize.toolkit.fluxcd.io/v1/namespaces/flux-system/kustomizations/flux-first-2-8-0"
	// moved is the component of that folder which takes both out of it.
	moved = "moved"
)

// controllers are the three that read the kit, with their version in Minimum
// and in Floor.
var controllers = []struct {
	name           string
	minimum, floor version
}{
	{"source-controller", version{1, 8, 0}, version{1, 7, 0}},
	{"kustomize-controller", version{1, 8, 0}, version{1, 7, 0}},
	{"helm-controller", version{1, 5, 0}, version{1, 4, 0}},
}

// definitions are the kinds Flux 2.7 stores. The Job's right to patch a
// definition's status names the same ones.
var definitions = []string{
	"alerts.notification.toolkit.fluxcd.io",
	"buckets.source.toolkit.fluxcd.io",
	"externalartifacts.source.toolkit.fluxcd.io",
	"gitrepositories.source.toolkit.fluxcd.io",
	"helmcharts.source.toolkit.fluxcd.io",
	"helmreleases.helm.toolkit.fluxcd.io",
	"helmrepositories.source.toolkit.fluxcd.io",
	"imagepolicies.image.toolkit.fluxcd.io",
	"imagerepositories.image.toolkit.fluxcd.io",
	"imageupdateautomations.image.toolkit.fluxcd.io",
	"kustomizations.kustomize.toolkit.fluxcd.io",
	"ocirepositories.source.toolkit.fluxcd.io",
	"providers.notification.toolkit.fluxcd.io",
	"receivers.notification.toolkit.fluxcd.io",
}

type version [3]int

func (v version) less(o version) bool {
	for i := range v {
		if v[i] != o[i] {
			return v[i] < o[i]
		}
	}
	return false
}

func (v version) String() string { return fmt.Sprintf("v%d.%d.%d", v[0], v[1], v[2]) }

var tagRE = regexp.MustCompile(`:v(\d+)\.(\d+)\.(\d+)(?:[-+][^/:@]*)?(?:@sha256:[0-9a-f]+)?$`)

func imageVersion(image string) (version, error) {
	m := tagRE.FindStringSubmatch(image)
	if m == nil {
		return version{}, fmt.Errorf("the image %q carries no version tag, so the version of Flux is unknown (%s)", image, runbook)
	}
	var v version
	for i := range v {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return version{}, fmt.Errorf("the image %q: %w", image, err)
		}
		v[i] = n
	}
	return v, nil
}

// step is one run against one API server.
type step struct {
	api      *apiServer
	log      io.Writer
	interval time.Duration
	limit    time.Duration
}

// Main runs flux-first against the cluster the Pod runs in.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	if len(args) != 0 {
		return nil, errors.New("usage: flux-first")
	}
	api, err := inCluster()
	if err != nil {
		return nil, err
	}
	release, err := os.ReadFile(releaseFile)
	if err != nil {
		return nil, fmt.Errorf("the bp-flux slot of the release: %w", err)
	}
	s := &step{api: api, log: stderr, interval: 5 * time.Second, limit: 15 * time.Minute}
	return s.run(ctx, release)
}

func (s *step) run(ctx context.Context, release []byte) ([]string, error) {
	spec, chart, err := releaseSpec(release)
	if err != nil {
		return nil, err
	}
	old, _, err := s.controllers(ctx)
	if err != nil {
		return nil, err
	}
	if old {
		if err := s.kubernetes(ctx); err != nil {
			return nil, err
		}
		if err := s.release(ctx, spec, chart, false); err != nil {
			return nil, err
		}
		if err := s.migrate(ctx); err != nil {
			return nil, err
		}
	}
	evidence, err := s.converge(ctx, old, spec, chart)
	if err != nil {
		return nil, err
	}
	if err := s.leave(ctx); err != nil {
		return nil, err
	}
	return append(evidence, "the Job and its account are taken out of what Flux applies"), nil
}

// leave ends the account's life: with the component, the folder of the Job
// builds neither the Job nor its account, and Flux prunes both. The manifest in
// Git does not state the field, so Flux leaves the written value alone.
func (s *step) leave(ctx context.Context) error {
	_, err := s.api.patch(ctx, own, map[string]any{"spec": map[string]any{"components": []string{moved}}})
	return err
}

// converge waits until the controllers of the release run. When it moves
// Flux it also keeps bp-flux at the release's spec: the kit that wrote the
// object before may write it once more until it sees the new release.
func (s *step) converge(ctx context.Context, move bool, spec map[string]any, chart string) ([]string, error) {
	end, state := time.Now().Add(s.limit), ""
	for {
		if move {
			if err := s.release(ctx, spec, chart, true); err != nil {
				return nil, err
			}
		}
		old, now, err := s.controllers(ctx)
		if err != nil {
			return nil, err
		}
		waits := now
		if waits == "" && move {
			if waits, err = s.releaseReady(ctx, chart); err != nil {
				return nil, err
			}
		}
		if !old && waits == "" {
			if move {
				return []string{"Flux moved to the version of the release: bp-flux " + chart}, nil
			}
			return []string{"Flux is at " + Minimum + " or newer: nothing to move"}, nil
		}
		if waits != state {
			state = waits
			_, _ = fmt.Fprintln(s.log, "waiting:", waits)
		}
		if time.Now().After(end) {
			return nil, ops.Transient(fmt.Errorf("after %s still waiting: %s", s.limit, waits))
		}
		select {
		case <-ctx.Done():
			return nil, ops.Transient(ctx.Err())
		case <-time.After(s.interval):
		}
	}
}

// releaseSpec returns the spec of the HelmRelease bp-flux of the release and
// its chart version.
func releaseSpec(text []byte) (map[string]any, string, error) {
	for _, doc := range strings.Split("\n"+string(text), "\n---") {
		var o struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec map[string]any `json:"spec"`
		}
		if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
			return nil, "", fmt.Errorf("the bp-flux slot of the release: %w", err)
		}
		if o.Kind != "HelmRelease" || o.Metadata.Name != "bp-flux" {
			continue
		}
		if v := chartVersion(o.Spec); v != "" {
			return o.Spec, v, nil
		}
	}
	return nil, "", errors.New("the bp-flux slot of the release names no HelmRelease bp-flux with a chart version")
}

func chartVersion(spec map[string]any) string {
	chart, _ := spec["chart"].(map[string]any)
	inner, _ := chart["spec"].(map[string]any)
	v, _ := inner["version"].(string)
	return v
}

// controllers says whether one of the controllers is older than Minimum, and
// what is still to wait for ("" = all run at their recorded version). One
// below Floor is a failure: no single step moves that Flux.
func (s *step) controllers(ctx context.Context) (old bool, waits string, err error) {
	for _, c := range controllers {
		var d struct {
			Metadata struct {
				Generation int64 `json:"generation"`
			} `json:"metadata"`
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Name  string `json:"name"`
							Image string `json:"image"`
						} `json:"containers"`
					} `json:"spec"`
				} `json:"template"`
			} `json:"spec"`
			Status struct {
				ObservedGeneration int64 `json:"observedGeneration"`
				Replicas           int   `json:"replicas"`
				UpdatedReplicas    int   `json:"updatedReplicas"`
				AvailableReplicas  int   `json:"availableReplicas"`
			} `json:"status"`
		}
		found, err := s.api.get(ctx, "/apis/apps/v1/namespaces/flux-system/deployments/"+c.name, &d)
		if err != nil {
			return false, "", err
		}
		if !found {
			waits = c.name + " does not exist"
			continue
		}
		image := ""
		for _, k := range d.Spec.Template.Spec.Containers {
			if k.Name == "manager" {
				image = k.Image
			}
		}
		v, err := imageVersion(image)
		if err != nil {
			return false, "", fmt.Errorf("%s: %w", c.name, err)
		}
		if v.less(c.floor) {
			return false, "", fmt.Errorf("%s runs %s, older than Flux %s: this release cannot move that Flux in one step; do steps 1 to 5 of the %s, by hand; the next run of the Job flux-first then finds the newer Flux; do step 6 once the kit is applied", c.name, v, Floor, runbook)
		}
		st := d.Status
		switch {
		case v.less(c.minimum):
			old = true
			waits = fmt.Sprintf("%s runs %s, the release needs %s", c.name, v, c.minimum)
		case st.ObservedGeneration < d.Metadata.Generation || st.AvailableReplicas < 1 ||
			st.UpdatedReplicas != st.Replicas || st.AvailableReplicas != st.Replicas:
			waits = c.name + " " + v.String() + " is still rolling out"
		}
	}
	return old, waits, nil
}

// kubernetes refuses the move below the server version Flux 2.8 needs.
func (s *step) kubernetes(ctx context.Context) error {
	var v struct {
		Major string `json:"major"`
		Minor string `json:"minor"`
	}
	if _, err := s.api.get(ctx, "/version", &v); err != nil {
		return err
	}
	minor, err := strconv.Atoi(strings.TrimRight(v.Minor, "+"))
	if err != nil || v.Major != "1" || minor < 33 {
		return fmt.Errorf("kubernetes %s.%s: the Flux of this release needs 1.33 or newer (%s)", v.Major, v.Minor, runbook)
	}
	return nil
}

// helmRelease is what the step reads of the running bp-flux.
type helmRelease struct {
	Metadata struct {
		Generation int64 `json:"generation"`
	} `json:"metadata"`
	Spec   map[string]any `json:"spec"`
	Status struct {
		ObservedGeneration int64 `json:"observedGeneration"`
		Conditions         []struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"conditions"`
	} `json:"status"`
}

// release checks that bp-flux can be moved, and with write gives it the
// release's spec where it carries another chart version.
func (s *step) release(ctx context.Context, spec map[string]any, chart string, write bool) error {
	var hr helmRelease
	found, err := s.api.get(ctx, bpFlux, &hr)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("the HelmRelease flux-system/bp-flux does not exist, so nothing here owns the older Flux (%s)", runbook)
	}
	if held, _ := hr.Spec["suspend"].(bool); held {
		return fmt.Errorf("the HelmRelease flux-system/bp-flux is suspended: if the steps by hand (%s) are under way, go on with step 5, otherwise resume it; the next run of the Job flux-first goes on from there", runbook)
	}
	if !write || chartVersion(hr.Spec) == chart {
		return nil
	}
	_, _ = fmt.Fprintf(s.log, "bp-flux: chart %s -> %s\n", chartVersion(hr.Spec), chart)
	_, err = s.api.patch(ctx, bpFlux, map[string]any{"spec": spec})
	return err
}

// releaseReady says what bp-flux still waits for, "" when it is Ready at the
// release's chart version.
func (s *step) releaseReady(ctx context.Context, chart string) (string, error) {
	var hr helmRelease
	if _, err := s.api.get(ctx, bpFlux, &hr); err != nil {
		return "", err
	}
	if hr.Status.ObservedGeneration == hr.Metadata.Generation && chartVersion(hr.Spec) == chart {
		for _, c := range hr.Status.Conditions {
			if c.Type != "Ready" {
				continue
			}
			if c.Status == "True" {
				return "", nil
			}
			return "bp-flux " + chart + " is not ready: " + c.Reason, nil
		}
	}
	return "bp-flux " + chart + " is not reconciled yet", nil
}

type definition struct {
	Spec struct {
		Group string `json:"group"`
		Names struct {
			Plural string `json:"plural"`
		} `json:"names"`
		Versions []struct {
			Name    string `json:"name"`
			Storage bool   `json:"storage"`
		} `json:"versions"`
	} `json:"spec"`
	Status struct {
		StoredVersions []string `json:"storedVersions"`
	} `json:"status"`
}

// object is the metadata of one Flux object. No other part of it is read or
// printed: a HelmRelease may hold values that are nobody's to see.
type object struct {
	Metadata struct {
		Name            string           `json:"name"`
		Namespace       string           `json:"namespace"`
		ResourceVersion string           `json:"resourceVersion"`
		ManagedFields   []map[string]any `json:"managedFields"`
	} `json:"metadata"`
}

// migrate brings every Flux object to the storage version of its kind and
// records that version as the only stored one: what "flux migrate" does.
func (s *step) migrate(ctx context.Context) error {
	for _, name := range definitions {
		var d definition
		found, err := s.api.get(ctx, crds+name, &d)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		storage := ""
		for _, v := range d.Spec.Versions {
			if v.Storage {
				storage = v.Name
			}
		}
		if storage == "" {
			return fmt.Errorf("the definition %s names no storage version", name)
		}
		mixed := len(d.Status.StoredVersions) != 1 || d.Status.StoredVersions[0] != storage
		n, err := s.migrateObjects(ctx, d, storage, mixed)
		if err != nil {
			return err
		}
		if mixed {
			body := map[string]any{"status": map[string]any{"storedVersions": []string{storage}}}
			if _, err := s.api.patch(ctx, crds+name+"/status", body); err != nil {
				return err
			}
		}
		if n > 0 || mixed {
			_, _ = fmt.Fprintf(s.log, "%s: %d objects at %s\n", name, n, storage)
		}
	}
	return nil
}

func (s *step) migrateObjects(ctx context.Context, d definition, storage string, all bool) (int, error) {
	api := "/apis/" + d.Spec.Group + "/" + storage
	n, next := 0, ""
	for {
		q := url.Values{"limit": {strconv.Itoa(pageSize)}}
		if next != "" {
			q.Set("continue", next)
		}
		var list struct {
			Metadata struct {
				Continue string `json:"continue"`
			} `json:"metadata"`
			Items []object `json:"items"`
		}
		if _, err := s.api.get(ctx, api+"/"+d.Spec.Names.Plural+"?"+q.Encode(), &list); err != nil {
			return n, err
		}
		for _, o := range list.Items {
			path := api + "/namespaces/" + o.Metadata.Namespace + "/" + d.Spec.Names.Plural + "/" + o.Metadata.Name
			wrote, err := s.migrateObject(ctx, path, d.Spec.Group+"/"+storage, o, all)
			if err != nil {
				return n, err
			}
			if wrote {
				n++
			}
		}
		if next = list.Metadata.Continue; next == "" {
			return n, nil
		}
	}
}

// migrateObject writes one object back unchanged but for the API version its
// field managers are recorded under. The API server stores what it writes at
// the storage version. The resourceVersion makes the write conditional: a
// controller that wrote in between wins, and the object is read again.
func (s *step) migrateObject(ctx context.Context, path, apiVersion string, o object, all bool) (bool, error) {
	for try := 0; try < 5; try++ {
		stale := false
		for _, f := range o.Metadata.ManagedFields {
			if f["apiVersion"] != apiVersion {
				f["apiVersion"], stale = apiVersion, true
			}
		}
		if !stale && !all {
			return false, nil
		}
		meta := map[string]any{"resourceVersion": o.Metadata.ResourceVersion}
		if stale {
			meta["managedFields"] = o.Metadata.ManagedFields
		}
		code, err := s.api.patch(ctx, path, map[string]any{"metadata": meta})
		if code == http.StatusNotFound {
			return false, nil
		}
		if code != http.StatusConflict {
			return err == nil, err
		}
		o = object{}
		if found, err := s.api.get(ctx, path, &o); err != nil || !found {
			return false, err
		}
	}
	return false, ops.Transient(fmt.Errorf("%s changed at every try", path))
}

// patch sends body as a merge patch and returns the answer's code.
func (a *apiServer) patch(ctx context.Context, path string, body map[string]any) (int, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	code, out, err := a.do(ctx, http.MethodPatch, path+"?fieldManager=flux-first", merge, raw)
	if err != nil {
		return code, err
	}
	return code, status(http.MethodPatch, path, code, out)
}
