package bootstrapkit

// The switch of the model plane's transcription (PRD-306): kit slot 85 installs
// bp-speech and slot 81 holds the back end transcription of the model gateway
// with the alias transcribe-default. Both read one kit key,
// MODEL_PLANE_TRANSCRIPTION of the region's variables document ("true" or
// "false", default false), and slot 85 serves only in the region of the model
// plane: home is SECONDARY_EDGE_SUSPEND, "true" where slot 81 runs the gateway
// (SECONDARY_HR_SUSPEND "false"), as for slot 42.
//
// One row per region and value of the key renders both slots together, as Flux
// substitutes them and as helm renders their charts (the helpers of
// model_plane_embeddings_prd208_test.go). Each row states what renders:
// bp-speech's server or nothing, the alias or not, or both renders refused with
// their sentences. Every row also holds the rule the table exists for: the
// gateway renders the alias and the meter's back end transcription only where
// bp-speech serves, the back end's url is the Service bp-speech renders, and
// the alias asks for the model name bp-speech serves; and bp-speech renders no
// Service but ClusterIP, no node port, every image through a Harbor proxy, no
// NetworkPolicy and no Namespace of its own (the allow file of slot 26 and the
// release of slot 42 are their one writers), and a server with requests and
// limits. Every row holds the slot itself too: it depends on bp-bge and
// storage-ready, is never suspended and runs the chart's function test after
// each install and upgrade (test.enable true); and slot 81 gives
// transcribe-default 120 seconds to the first byte and 120 to the whole
// request, the deadline the gateway renders for the back end transcription
// wherever it serves the alias. Where bp-speech serves, it renders one
// Deployment whose every container runs the chart's image by the same digest
// through the Harbor proxy, with the plan's requests and limits, and the
// model copied out of its image, by digest, into a volume of 10Gi that lives
// and ends with the Pod.

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

const (
	mptSlot85  = "clusters/_template/bootstrap-kit/85-bp-speech.yaml"
	mptSpeech  = "platform/speech/chart"
	mptKey     = "MODEL_PLANE_TRANSCRIPTION"
	mptAlias   = "transcribe-default"
	mptBackend = "transcription"
)

// mptResources are the server's requests and limits of the plan (the chart's
// values): 2 CPUs and 3Gi, at most 4 CPUs and 5Gi.
var mptResources = map[string]map[string]string{
	"requests": {"cpu": "2", "memory": "3Gi"},
	"limits":   {"cpu": "4", "memory": "5Gi"},
}

// mptModelImage is a model image of the release, by digest.
var mptModelImage = regexp.MustCompile(`^ghcr\.io/openova-io/openova/model-[a-z0-9.-]+@sha256:[0-9a-f]{64}$`)

// mptServer is what the render of bp-speech serves: its Service addresses, the
// model names of its alias file, its Deployments, the size limit of its models
// volume (empty where that is no emptyDir) and the problems of its exposure,
// policy, namespace, images, storage and resources.
type mptServer struct {
	addresses   map[string]bool
	served      []string
	deployments int
	modelsSize  string
	problems    []string
}

// mptChartImage is the image of the chart's values (ghcr.io/...@sha256:...)
// as slot 85 must pull it: through the Harbor proxy of ghcr.io, same digest.
func mptChartImage(t *testing.T, values string) string {
	t.Helper()
	var v struct {
		Image string `json:"image"`
	}
	if err := sigsyaml.Unmarshal([]byte(values), &v); err != nil {
		t.Fatalf("the chart's values.yaml: %v", err)
	}
	if !strings.HasPrefix(v.Image, "ghcr.io/") || !strings.Contains(v.Image, "@sha256:") {
		t.Fatalf("the chart's image is %q, want ghcr.io/...@sha256:...", v.Image)
	}
	return "harbor.openova.io/proxy-ghcr/" + strings.TrimPrefix(v.Image, "ghcr.io/")
}

// mptSpec reads the spec of the slot's HelmRelease as Flux applies it with
// vars: its dependsOn as namespace/name, whether it holds suspend, and its
// test.enable (nil where it holds none).
func mptSpec(t *testing.T, text string, vars map[string]string) (dependsOn []string, suspend bool, testEnable any) {
	t.Helper()
	for _, part := range regexp.MustCompile(`(?m)^---[ \t]*$`).Split(text, -1) {
		if !regexp.MustCompile(`(?m)^kind: HelmRelease$`).MatchString(part) {
			continue
		}
		var hr struct {
			Spec map[string]any `json:"spec"`
		}
		if err := sigsyaml.Unmarshal([]byte(sdSubstitute(t, part, vars)), &hr); err != nil {
			t.Fatalf("the substituted HelmRelease does not parse: %v", err)
		}
		deps, _ := hr.Spec["dependsOn"].([]any)
		for i := range deps {
			dependsOn = append(dependsOn, fmt.Sprintf("%v/%v", mpeGet(deps[i], "namespace"), mpeGet(deps[i], "name")))
		}
		_, suspend = hr.Spec["suspend"]
		return dependsOn, suspend, mpeGet(hr.Spec, "test", "enable")
	}
	t.Fatal("the slot file holds no HelmRelease")
	return nil, false, nil
}

// mptTimeouts are the two time-outs slot 81 gives an alias in its values, as
// written ("<absent>" where the alias or the field is not there).
func mptTimeouts(values map[string]any, alias string) (firstByte, request string) {
	list, _ := values["aliases"].([]any)
	for _, a := range list {
		if mpeGet(a, "name") != alias {
			continue
		}
		get := func(f string) string {
			if v := mpeGet(a, f); v != nil {
				return fmt.Sprint(v)
			}
			return "<absent>"
		}
		return get("firstByteTimeoutSeconds"), get("requestTimeoutSeconds")
	}
	return "<absent>", "<absent>"
}

// mptDeadline is the request time-out of the gateway's policy
// backend-timeout-<backend>; ok is false where the render holds no such policy.
func mptDeadline(docs []map[string]any, backend string) (timeout string, ok bool) {
	for _, d := range docs {
		if d["kind"] == "AgentgatewayPolicy" && mpeGet(d, "metadata", "name") == "backend-timeout-"+backend {
			return fmt.Sprint(mpeGet(d, "spec", "backend", "http", "requestTimeout")), true
		}
	}
	return "", false
}

// mptServes reads the render of bp-speech: every container runs image but the
// one that copies the model, which runs modelImage.
func mptServes(t *testing.T, docs []map[string]any, image, modelImage string) mptServer {
	t.Helper()
	s := mptServer{addresses: map[string]bool{}}
	for _, d := range docs {
		switch d["kind"] {
		case "Service":
			if typ := mpeGet(d, "spec", "type"); typ != "ClusterIP" {
				s.problems = append(s.problems, fmt.Sprintf("%s has type %v, want ClusterIP", mpeName(d), typ))
			}
			ports, _ := mpeGet(d, "spec", "ports").([]any)
			for i := range ports {
				if np := mpeGet(ports[i], "nodePort"); np != nil {
					s.problems = append(s.problems, fmt.Sprintf("%s holds the node port %v", mpeName(d), np))
				}
				s.addresses[fmt.Sprintf("http://%v.%v.svc.cluster.local:%v", mpeGet(d, "metadata", "name"), mpeGet(d, "metadata", "namespace"), mpeGet(ports[i], "port"))] = true
			}
		case "ConfigMap":
			file, ok := mpeGet(d, "data", "model_aliases.json").(string)
			if !ok {
				continue
			}
			var names map[string]string
			if err := json.Unmarshal([]byte(file), &names); err != nil {
				t.Fatalf("model_aliases.json of %s: %v", mpeName(d), err)
			}
			for n := range names {
				s.served = append(s.served, n)
			}
			sort.Strings(s.served)
		case "Pod":
			s.problems = append(s.problems, mpeImageProblems(d, "spec")...)
		case "NetworkPolicy", "CiliumNetworkPolicy":
			s.problems = append(s.problems, fmt.Sprintf("bp-speech renders %s beside allow-model-serving of slot 26: two writers of the namespace's rules", mpeName(d)))
		case "Namespace":
			s.problems = append(s.problems, fmt.Sprintf("bp-speech renders %s, which the release of slot 42 owns: two writers of the namespace", mpeName(d)))
		case "PersistentVolumeClaim":
			s.problems = append(s.problems, fmt.Sprintf("bp-speech renders %s: the cutover's last step starts no Deployment again that holds a volume of one node", mpeName(d)))
		case "Deployment":
			s.deployments++
			pod := []any{"spec", "template", "spec"}
			s.problems = append(s.problems, mpeImageProblems(d, pod...)...)
			copies := 0
			for _, kind := range []string{"initContainers", "containers"} {
				list, _ := mpeGet(d, append(append([]any{}, pod...), kind)...).([]any)
				for i := range list {
					want := image
					if kind == "initContainers" && mpeGet(list[i], "name") == "model" {
						want = modelImage
						copies++
					}
					if img := fmt.Sprint(mpeGet(list[i], "image")); img != want {
						s.problems = append(s.problems, fmt.Sprintf("%s: %s %v runs %s, want %s", mpeName(d), kind, mpeGet(list[i], "name"), img, want))
					}
				}
			}
			if copies != 1 {
				s.problems = append(s.problems, fmt.Sprintf("%s: %d init containers copy the model, want 1", mpeName(d), copies))
			}
			for k, want := range mptResources {
				for r, w := range want {
					if got := fmt.Sprint(mpeGet(d, "spec", "template", "spec", "containers", 0, "resources", k, r)); got != w {
						s.problems = append(s.problems, fmt.Sprintf("%s: the server has %s.%s %s, want %s", mpeName(d), k, r, got, w))
					}
				}
			}
			vols, _ := mpeGet(d, append(append([]any{}, pod...), "volumes")...).([]any)
			for i := range vols {
				if mpeGet(vols[i], "name") == "models" {
					if c := mpeGet(vols[i], "emptyDir", "sizeLimit"); c != nil {
						s.modelsSize = fmt.Sprint(c)
					}
				}
			}
		}
	}
	return s
}

// mptModel is the gateway's model of an alias: its base URL and its first
// transformation, the field it sets and the expression it sets it to (a quoted
// model name); ok is false where the render holds no model of that name.
func mptModel(docs []map[string]any, alias string) (baseURL, field, expression string, ok bool) {
	for _, d := range docs {
		if d["kind"] != "AgentgatewayModel" || mpeGet(d, "metadata", "name") != alias {
			continue
		}
		tr := mpeGet(d, "spec", "policies", "transformations", 0)
		return fmt.Sprint(mpeGet(d, "spec", "baseURL")), fmt.Sprint(mpeGet(tr, "field")), fmt.Sprint(mpeGet(tr, "expression")), true
	}
	return "", "", "", false
}

func TestModelPlaneTranscription_Slots85And81(t *testing.T) {
	root := repoRoot(t)
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Fatalf("helm not on PATH (%v): the charts cannot be rendered", err)
	}
	read := func(f string) string {
		b, err := os.ReadFile(filepath.Join(root, f)) //nolint:gosec // a file of the repository, named by the test
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	slot85, slot81 := read(mptSlot85), read(mpeSlot81)
	speech, gateway := mpeChart(t, root, helmBin, mptSpeech), mpeChart(t, root, helmBin, mpeGateway)
	image := mptChartImage(t, read(mptSpeech+"/values.yaml"))

	const (
		refusedSpeech = "bp-speech: enabled must be true or false"
		refusedGw     = "backends.transcription.enabled must be true or false"
		meterURL      = "http://meter-transcription.model-gateway.svc.cluster.local:8080/v1"
		weights       = "10Gi"
	)
	dependsOn := []string{"flux-system/bp-bge", "flux-system/storage-ready", "flux-system/capability-images"}
	regions := []struct {
		name string
		vars map[string]string
	}{
		{"primary", map[string]string{"SECONDARY_HR_SUSPEND": "false", "SECONDARY_EDGE_SUSPEND": "true"}},
		{"secondary", map[string]string{"SECONDARY_HR_SUSPEND": "true", "SECONDARY_EDGE_SUSPEND": "false"}},
		{"region keys absent", map[string]string{}},
	}
	// The cells: serves (bp-speech renders its server), alias (the gateway
	// renders transcribe-default and the meter's back end transcription), or
	// refused (both renders fail, each naming its sentence). "yes" is a boolean
	// to Flux (YAML 1.1), "1" is not.
	type cell struct {
		serves, alias, refused bool
	}
	absent := "<absent>"
	table := map[string]map[string]cell{
		"primary": {
			"true": {serves: true, alias: true}, "false": {}, absent: {}, "": {},
			"yes": {serves: true, alias: true}, "1": {refused: true},
		},
		"secondary": {
			"true": {}, "false": {}, absent: {}, "": {},
			"yes": {}, "1": {refused: true},
		},
		"region keys absent": {
			"true": {serves: true, alias: true}, "false": {}, absent: {}, "": {},
			"yes": {serves: true, alias: true}, "1": {refused: true},
		},
	}
	values := []string{"true", "false", absent, "", "yes", "1"}
	for _, r := range regions {
		for _, v := range values {
			want := table[r.name][v]
			t.Run(fmt.Sprintf("%s/%s=%q", r.name, mptKey, v), func(t *testing.T) {
				vars := map[string]string{"SOVEREIGN_FQDN": "t1.example.org", "SOVEREIGN_REGION_KEY": "region-a"}
				for k, x := range r.vars {
					vars[k] = x
				}
				if v != absent {
					vars[mptKey] = v
				}
				if deps, suspend, test := mptSpec(t, slot85, vars); !reflect.DeepEqual(deps, dependsOn) || suspend || test != true {
					t.Errorf("slot 85 depends on %v, holds suspend %v and test.enable %v; want %v, no suspend and test.enable true", deps, suspend, test, dependsOn)
				}
				rs, rg := mpeSlot(t, slot85, vars), mpeSlot(t, slot81, vars)
				if fb, rq := mptTimeouts(rg.values, mptAlias); fb != "120" || rq != "120" {
					t.Errorf("slot 81 gives %s firstByteTimeoutSeconds %s and requestTimeoutSeconds %s; want 120 and 120", mptAlias, fb, rq)
				}
				sdocs, serr := mpeRender(t, helmBin, speech, rs)
				gdocs, gerr := mpeRender(t, helmBin, gateway, rg)
				if want.refused {
					if !strings.Contains(serr, refusedSpeech) || !strings.Contains(gerr, refusedGw) {
						t.Fatalf("want both renders refused: bp-speech %q, bp-model-gateway %q", serr, gerr)
					}
					return
				}
				if serr != "" || gerr != "" {
					t.Fatalf("a render is refused: bp-speech %q, bp-model-gateway %q", serr, gerr)
				}
				if rs.namespace != "model-serving" {
					t.Errorf("slot 85 installs into %q, want model-serving", rs.namespace)
				}
				modelImage := fmt.Sprint(mpeGet(rs.values, "model", "source"))
				if !mptModelImage.MatchString(modelImage) {
					t.Errorf("slot 85 takes its model from %q, want a model image of the release by digest", modelImage)
				}
				s := mptServes(t, sdocs, image, modelImage)
				var names []string
				for _, d := range sdocs {
					names = append(names, mpeName(d))
				}
				sort.Strings(names)
				serves := len(s.served) > 0
				if serves != want.serves || (!serves && len(names) != 0) {
					t.Errorf("bp-speech renders %v; want its server %v, else nothing", names, want.serves)
				}
				if want.serves && (s.deployments != 1 || s.modelsSize != weights) {
					t.Errorf("bp-speech renders %d Deployments, its models volume an emptyDir of %q; want one Deployment with one of %s", s.deployments, s.modelsSize, weights)
				}
				base, field, model, alias := mptModel(gdocs, mptAlias)
				_, backends := mpeAliases(t, gdocs)
				url, backend := backends[mptBackend]
				if alias != want.alias || backend != want.alias {
					t.Errorf("the gateway renders %s %v and the meter's back end %s %v; want %v", mptAlias, alias, mptBackend, backend, want.alias)
				}
				if alias {
					if base != meterURL {
						t.Errorf("%s goes to %q, want the meter of its back end, %s", mptAlias, base, meterURL)
					}
					if !s.addresses[url] {
						t.Errorf("%s: the back end %s is %q, which is no Service bp-speech renders here (%v)", mptAlias, mptBackend, url, s.addresses)
					}
					if len(s.served) != 1 || field != "model" || model != fmt.Sprintf("%q", s.served[0]) {
						t.Errorf("%s sets %s to %s; want model to the one name bp-speech serves, %v", mptAlias, field, model, s.served)
					}
				}
				if deadline, ok := mptDeadline(gdocs, mptBackend); ok != want.alias || (ok && deadline != "120s") {
					t.Errorf("the gateway renders backend-timeout-%s %v with requestTimeout %q; want %v, with 120s", mptBackend, ok, deadline, want.alias)
				}
				for _, p := range s.problems {
					t.Error(p)
				}
			})
		}
	}
}
