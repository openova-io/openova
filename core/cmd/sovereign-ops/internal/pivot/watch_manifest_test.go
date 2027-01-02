package pivot

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/cloudwatch"
)

// asked writes down what a watch asks of the API server and of OpenBao, and
// answers the API server's refusal to what is not among the rights may.
type asked struct {
	*watchWorld
	api, bao, may map[string]bool
}

func (a asked) ask(right string) error {
	a.api[right] = true
	if !a.may[right] {
		return errors.New(right + ": HTTP 403 forbidden")
	}
	return nil
}

func (a asked) configMap(ctx context.Context, ns, name string) (map[string]string, error) {
	if err := a.ask("get configmaps " + ns + "/" + name); err != nil {
		return nil, err
	}
	return a.world.configMap(ctx, ns, name)
}

func (a asked) patchConfigMap(ctx context.Context, ns, name string, data map[string]string) error {
	if err := a.ask("patch configmaps " + ns + "/" + name); err != nil {
		return err
	}
	return a.world.patchConfigMap(ctx, ns, name, data)
}

func (a asked) secret(ctx context.Context, ns, name, key string) (string, error) {
	if err := a.ask("get secrets " + ns + "/" + name); err != nil {
		return "", err
	}
	return a.world.secret(ctx, ns, name, key)
}

func (a asked) getLease(ctx context.Context, ns, name string) (*lease, error) {
	if err := a.ask("get leases " + ns + "/" + name); err != nil {
		return nil, err
	}
	return a.watchWorld.getLease(ctx, ns, name)
}

func (a asked) putLease(ctx context.Context, ns, name string, l lease) (string, error) {
	if err := a.ask("update leases " + ns + "/" + name); err != nil {
		return "", err
	}
	return a.watchWorld.putLease(ctx, ns, name, l)
}

func (a asked) get(ctx context.Context, path string) (map[string]interface{}, error) {
	a.bao[path] = true
	return a.world.get(ctx, path)
}

// watchManifest is the infrastructure layer's file of the watch.
type watchManifest struct {
	job            jobSpec
	text, schedule string
	config         string
	rights         map[string]bool
	created        map[string]bool
}

func readWatchManifest(t *testing.T) watchManifest {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot, "clusters/_template/infrastructure/base/cloud-watch.yaml"))
	must(t, err)
	m := watchManifest{text: string(b), rights: map[string]bool{}, created: map[string]bool{}}
	for _, doc := range strings.Split(m.text, "\n---\n") {
		var o struct {
			Kind     string
			Metadata struct {
				Name, Namespace string
				Annotations     map[string]string
			}
			Data  map[string]string
			Rules []struct{ Resources, ResourceNames, Verbs []string }
			Spec  struct {
				Schedule, ConcurrencyPolicy string
				JobTemplate                 jobSpec
			}
			RoleRef  struct{ Kind, Name string }
			Subjects []struct{ Kind, Name, Namespace string }
		}
		must(t, yaml.Unmarshal([]byte(doc), &o))
		switch o.Kind {
		case "CronJob":
			m.job, m.schedule = o.Spec.JobTemplate, o.Spec.Schedule
			if o.Spec.ConcurrencyPolicy != "Forbid" {
				t.Errorf("the CronJob starts a run beside a run: %q", o.Spec.ConcurrencyPolicy)
			}
		case "ConfigMap", "Lease":
			if o.Data != nil {
				m.config = o.Data[".tofurc"]
				continue
			}
			if o.Metadata.Annotations["kustomize.toolkit.fluxcd.io/ssa"] != "IfNotPresent" {
				t.Errorf("Flux writes over the %s %s the watch keeps", o.Kind, o.Metadata.Name)
			}
			m.created[o.Kind+" "+o.Metadata.Namespace+"/"+o.Metadata.Name] = true
		case "Role":
			for _, r := range o.Rules {
				if len(r.ResourceNames) == 0 {
					t.Errorf("the Role in %s names no object for %v", o.Metadata.Namespace, r.Resources)
				}
				for _, res := range r.Resources {
					for _, n := range r.ResourceNames {
						for _, v := range r.Verbs {
							m.rights[v+" "+res+" "+o.Metadata.Namespace+"/"+n] = true
						}
					}
				}
			}
		case "RoleBinding":
			if len(o.Subjects) != 1 || o.Subjects[0].Name != "cloud-watch" || o.Subjects[0].Namespace != "catalyst" || o.RoleRef.Name != "cloud-watch" {
				t.Errorf("the RoleBinding in %s binds %v to %v", o.Metadata.Namespace, o.Subjects, o.RoleRef)
			}
		case "ClusterRole", "ClusterRoleBinding":
			t.Errorf("the watch has a right in the whole cluster: %s %s", o.Kind, o.Metadata.Name)
		}
	}
	return m
}

// The CronJob passes the flags of the plan, holds no kubeconfig and no key in
// its environment, runs as often as the readers of the record take it to, and
// its CLI configuration names the Sovereign's own mirror.
func TestWatchManifest(t *testing.T) {
	m := readWatchManifest(t)
	m.job.planFolders(t, "the CronJob cloud-watch")
	pod := m.job.Spec.Template.Spec
	if pod.ServiceAccountName != "cloud-watch" || pod.Containers[0].Args[0] != "watch-clouds" {
		t.Errorf("the CronJob runs %q as %s", pod.Containers[0].Args[0], pod.ServiceAccountName)
	}
	for _, e := range pod.Containers[0].Env {
		if credentialName.MatchString(e.Name) || e.ValueFrom != nil {
			t.Errorf("the CronJob has the environment variable %s", e.Name)
		}
	}
	if len(pod.Containers[0].EnvFrom) != 0 || strings.Contains(m.text, "secondary-kubeconfigs") {
		t.Error("the CronJob takes an environment or a kubeconfig of a further region")
	}
	if m.job.Metadata.Labels["app.kubernetes.io/managed-by"] != "flux" || m.job.Spec.Template.Metadata.Labels["app.kubernetes.io/name"] != "cloud-watch" {
		t.Errorf("the labels of the Job and its Pods are %v and %v", m.job.Metadata.Labels, m.job.Spec.Template.Metadata.Labels)
	}
	// A run looks each half hour which cloud is due; the gate waits that long for
	// the first plan after the cutover.
	if m.schedule != "17,47 * * * *" || watchAgain < 30*time.Minute || cloudwatch.Every < watchAgain {
		t.Errorf("the schedule is %q: a cloud is due after %s or %s", m.schedule, watchAgain, cloudwatch.Every)
	}
	if !m.created["ConfigMap "+cloudwatch.Namespace+"/"+cloudwatch.Name] || !m.created["Lease catalyst/"+watchLease] {
		t.Errorf("the layer creates %v: the watch may create neither its record nor its Lease", m.created)
	}
	path := filepath.Join(t.TempDir(), ".tofurc")
	must(t, os.WriteFile(path, []byte(substituteHost(t, m.config, mirrorFix)), 0o600))
	w := newWorld(t, "huawei", "supplied")
	w.flip(mirrorFix, "")
	w.cfg.cliConfig = path
	p := &pivot{cfg: w.cfg, d: deps{cluster: w}}
	if host, err := p.ownMirror(context.Background()); err != nil || host != mirrorFix {
		t.Errorf("the manifest's CLI configuration is refused: %q, %v", host, err)
	}
}

// What the service account may do is what the runs with the arguments of the
// CronJob do on each kind of kit, and nothing more; so too in OpenBao. The kit of
// a given server keeps the states in its own store, with their own key pair.
func TestTheRightsOfTheWatch(t *testing.T) {
	m := readWatchManifest(t)
	cfg := config{}
	fs, _, _ := flags(&cfg, io.Discard)
	must(t, fs.Parse(m.job.Spec.Template.Spec.Containers[0].Args[1:]))

	a := asked{api: map[string]bool{}, bao: map[string]bool{}, may: m.rights}
	for _, k := range []struct {
		name  string
		world func(t *testing.T) *world
		own   bool // the states have a key pair of their own
		cloud []string
	}{
		{"one key pair, two clouds", twoClouds, false, []string{cloudwatch.First, "r1"}},
		{"the state's own key pair, two clouds", twoClouds, true, []string{cloudwatch.First, "r1"}},
		{"a given server", func(t *testing.T) *world { return newWorld(t, "given-server", "supplied") }, true, []string{cloudwatch.First}},
	} {
		t.Run(k.name, func(t *testing.T) {
			first := k.world(t)
			first.setOwnKey(ownKeyFix)
			pair, err := readCreds(context.Background(), first, "", "", first.cfg.bucketCreds, nil, []string{"access-key", "secret-key"})
			must(t, err)
			if first.secrets == nil {
				first.secrets = map[string]map[string]string{}
			}
			first.secrets["flux-system/object-storage"] = map[string]string{"s3-access-key": pair["access-key"], "s3-secret-key": pair["secret-key"]}
			if k.own {
				delete(first.secrets, "flux-system/object-storage")
				vars := first.cms["flux-system/sovereign-variables"]
				vars["STATE_BACKEND_BUCKET"], vars["STATE_BACKEND_SECRET"] = "kit-infrastructure-state", "object-storage-infrastructure-state"
				first.secrets["crossplane-system/object-storage-infrastructure-state"] = pair
			}
			w := watchedWorld(t, first)
			w.cfg.bucketSecret, w.cfg.statusName = cfg.bucketSecret, cfg.statusName
			a := asked{w, a.api, a.bao, a.may}
			w.wrap = func(d deps) deps {
				login := d.login
				d.cluster, d.leases = a, a
				d.login = func(ctx context.Context) (store, string, error) {
					_, token, err := login(ctx)
					return a, token, err
				}
				return d
			}
			_, err = w.watch()
			must(t, err)
			for _, cloud := range k.cloud {
				w.want(cloud, cloudwatch.NoChange, "")
			}
		})
	}

	// The tree is fetched by a stand-in, so its login is taken from the flag.
	token := strings.Split(cfg.gitTokenSecret, "/")
	a.api["get secrets "+token[0]+"/"+token[1]] = true
	if got, want := slices.Sorted(maps.Keys(m.rights)), slices.Sorted(maps.Keys(a.api)); !slices.Equal(got, want) {
		t.Errorf("the rights of the watch are\n%s\nand the runs use\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	if cfg.baoRole != "cloud-watch" {
		t.Errorf("the watch logs in to OpenBao as %s", cfg.baoRole)
	}
	raw, err := os.ReadFile(filepath.Join(repoRoot, "platform/openbao/chart/templates/_config.tpl"))
	must(t, err)
	_, policy, _ := strings.Cut(string(raw), `{{- define "openbao.policy.cloud-watch" -}}`)
	policy, _, _ = strings.Cut(policy, "{{ end -}}")
	used := map[string]bool{}
	rules := regexp.MustCompile(`(?s)path "([^"]+)" \{\s+capabilities = (\[[^\]]*\])`).FindAllStringSubmatch(policy, -1)
	covers := func(path string) bool {
		found := false
		for _, r := range rules {
			form := strings.NewReplacer("{{ .kv }}/data/", "", "{{ .apps }}", "openova/apps").Replace(r[1])
			re := "^" + strings.ReplaceAll(strings.ReplaceAll(regexp.QuoteMeta(form), `\+`, `[^/]+`), `\*`, `.*`) + "$"
			if regexp.MustCompile(re).MatchString(path) {
				used[r[1]], found = true, true
			}
		}
		return found
	}
	for path := range a.bao {
		if !covers(path) {
			t.Errorf("the policy cloud-watch does not let a run read %s", path)
		}
	}
	for _, r := range rules {
		if r[2] != `["read"]` || !used[r[1]] {
			t.Errorf("the policy cloud-watch gives %s on %s, which a run does not need", r[2], r[1])
		}
	}
	if len(rules) != 3 {
		t.Errorf("the policy cloud-watch has %d rules, want 3", len(rules))
	}
	for _, sfx := range []string{"-previous", "-minted", "-next"} {
		if covers("catalyst/cloud/aws/sovereign" + sfx) {
			t.Errorf("the policy cloud-watch lets a run read the entry sovereign%s", sfx)
		}
	}
}
