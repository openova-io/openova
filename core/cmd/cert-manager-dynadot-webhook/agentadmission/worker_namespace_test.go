package agentadmission

// The rule on the namespace of the agent workers (SEC-636). What must run there
// is not written down here a second time: it is what platform/kagent/chart
// renders for the kit's releases, at the values of the kit's own slot, and for an
// Organization's release. Only the
// Pods and Jobs of the database operator and the Deployment of a worker, which
// no chart renders, are written by hand.

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

const (
	kagentChart = "../../../../platform/kagent/chart"
	kagentSlot  = "../../../../clusters/_template/bootstrap-kit/86-bp-kagent.yaml"
	namespace   = "agent-worker-namespace-only"

	person      = "someone@example.test"
	manager     = "system:kube-controller-manager"
	cnpg        = "system:serviceaccount:cnpg-system:cnpg-cloudnative-pg"
	poolLabel   = "ate.dev/worker-pool"
	ownRegistry = "registry.example.test/"
)

// The validations of the policy, by their place in the file.
const (
	writer = iota
	workerForm
	partForm
	hostPath
	nodeShare
)

// The registry the chart takes its images from, and the images of the database.
var (
	origin       = chartRegistry()
	postgres     = origin + "proxy-ghcr/cloudnative-pg/postgresql:16.4"
	cnpgInstance = origin + "proxy-ghcr/cloudnative-pg/cloudnative-pg:1.29.0"
	// The digest of a worker image of an earlier release, given to the chart as such.
	earlier = "sha256:" + strings.Repeat("d", 64)
)

// kagentRelease renders one release of the kagent chart.
func kagentRelease(t *testing.T, args ...string) []*unstructured.Unstructured {
	t.Helper()
	var objects []*unstructured.Unstructured
	for _, doc := range decode(t, helmTemplate(t, kagentChart, args...)) {
		objects = append(objects, &unstructured.Unstructured{Object: doc})
	}
	return objects
}

var slotVariable = regexp.MustCompile(`\$\{([A-Z0-9_]+)(:?[-=]([^}]*))?\}`)

// installation is what an installation itself puts into the kit's slot.
var installation = map[string]string{
	"LOCAL_REGISTRY_HOST":              strings.TrimSuffix(ownRegistry, "/"),
	"SOVEREIGN_REGION_CANONICAL_LABEL": "primary",
}

// kitReleases holds, by the name of the release, the arguments of helm for each
// release of the kit's slot: its namespace and its values. A variable outside
// installation has the default the slot gives it.
func kitReleases(t *testing.T) map[string][]string {
	t.Helper()
	raw, err := os.ReadFile(kagentSlot)
	if err != nil {
		t.Fatal(err)
	}
	text := slotVariable.ReplaceAllStringFunc(string(raw), func(s string) string {
		m := slotVariable.FindStringSubmatch(s)
		if v, given := installation[m[1]]; given {
			return v
		}
		if m[2] == "" {
			t.Fatalf("the slot gives %s no default", s)
		}
		return m[3]
	})
	out := map[string][]string{}
	for _, doc := range decode(t, []byte(text)) {
		o := unstructured.Unstructured{Object: doc}
		if o.GetKind() != "HelmRelease" {
			continue
		}
		spec := doc["spec"].(fields)
		values, err := json.Marshal(spec["values"])
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(t.TempDir(), "values.json")
		if err := os.WriteFile(file, values, 0o600); err != nil {
			t.Fatal(err)
		}
		name := spec["releaseName"].(string)
		out[name] = []string{name, "--namespace", spec["targetNamespace"].(string), "--values", file}
		from, _ := spec["valuesFrom"].([]any)
		for _, x := range from {
			// The value is in a Secret of the installation: any word stands for it.
			out[name] = append(out[name], "--set", x.(fields)["targetPath"].(string)+"=from-a-secret")
		}
	}
	return out
}

// workerPool is the pool of an Organization's workers in ate-system, as the
// Organization's release writes it. values are further arguments of helm.
func workerPool(t *testing.T, values ...string) *unstructured.Unstructured {
	t.Helper()
	for _, o := range kagentRelease(t, append([]string{"bp-kagent", "--namespace", "acme", "--set", "workerPool.namespace=ate-system"}, values...)...) {
		if o.GetKind() == "WorkerPool" && o.GetNamespace() == "ate-system" {
			return o
		}
	}
	t.Fatal("the Organization's release writes no WorkerPool in ate-system")
	return nil
}

// templateOf is the Pod template of o, or o itself when it is a Pod.
func templateOf(o *unstructured.Unstructured) fields {
	if o.GetKind() == "Pod" {
		return o.Object
	}
	spec := o.Object["spec"].(fields)
	if o.GetKind() == "CronJob" {
		spec = spec["jobTemplate"].(fields)["spec"].(fields)
	}
	return spec["template"].(fields)
}

// as is an object of another kind that starts the Pods of o.
func as(kind string, o *unstructured.Unstructured) *unstructured.Unstructured {
	template := o.DeepCopy()
	inner := templateOf(template)
	out := &unstructured.Unstructured{Object: fields{}}
	switch kind {
	case "Pod":
		out.Object["spec"] = inner["spec"]
		if meta, ok := inner["metadata"]; ok {
			out.Object["metadata"] = meta
		}
	case "CronJob":
		out.Object["spec"] = fields{"schedule": "0 * * * *", "jobTemplate": fields{"spec": fields{"template": inner}}}
	default:
		out.Object["spec"] = fields{"template": inner}
	}
	out.SetGroupVersionKind(resources[kind].GroupVersion().WithKind(kind))
	out.SetNamespace("ate-system")
	out.SetName(o.GetName())
	return out
}

// but is o with f applied to its Pod specification and its first container.
func but(o *unstructured.Unstructured, f func(pod, first fields)) *unstructured.Unstructured {
	c := o.DeepCopy()
	pod := templateOf(c)["spec"].(fields)
	f(pod, pod["containers"].([]any)[0].(fields))
	return c
}

// pooled is o with the label of a worker in its Pod template.
func pooled(o *unstructured.Unstructured, pool string) *unstructured.Unstructured {
	c := o.DeepCopy()
	template := templateOf(c)
	meta, _ := template["metadata"].(fields)
	if meta == nil {
		meta = fields{}
		template["metadata"] = meta
	}
	if pool == "" {
		delete(meta, "labels")
	} else {
		meta["labels"] = fields{poolLabel: pool}
	}
	return c
}

// fromOwnRegistry is o with every image from the installation's own registry.
func fromOwnRegistry(o *unstructured.Unstructured) *unstructured.Unstructured {
	c := o.DeepCopy()
	pod := templateOf(c)["spec"].(fields)
	for _, list := range []string{"containers", "initContainers"} {
		all, _ := pod[list].([]any)
		for _, x := range all {
			one := x.(fields)
			one["image"] = strings.Replace(one["image"].(string), origin, ownRegistry, 1)
		}
	}
	return c
}

func onAccount(name string) func(pod, first fields) {
	return func(pod, _ fields) { pod["serviceAccountName"] = name }
}

func extra(list, ref string) func(pod, first fields) {
	return func(pod, _ fields) { add(pod, list, fields{"name": "extra", "image": ref}) }
}

func runs(ref string) func(pod, first fields) {
	return func(_, first fields) { first["image"] = ref }
}

// databasePod is what the database operator writes: the instance, whose init
// container carries the operator's own image.
func databasePod() *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: fields{"apiVersion": "v1", "kind": "Pod",
		"metadata": fields{"name": "substrate-postgres-1", "namespace": "ate-system", "labels": fields{"cnpg.io/cluster": "substrate-postgres"}},
		"spec": fields{
			"serviceAccountName": "substrate-postgres",
			"initContainers":     []any{fields{"name": "bootstrap-controller", "image": cnpgInstance}},
			"containers":         []any{fields{"name": "postgres", "image": postgres}},
			"volumes": []any{
				fields{"name": "pgdata", "persistentVolumeClaim": fields{"claimName": "substrate-postgres-1"}},
				fields{"name": "scratch-data", "emptyDir": fields{}},
			},
		}}}
	return o
}

// workerDeployment is the Deployment the Substrate controller writes for the
// pool of the Organization's release.
func workerDeployment(t *testing.T, values ...string) *unstructured.Unstructured {
	t.Helper()
	pool := workerPool(t, values...)
	ref := pool.Object["spec"].(fields)["workerImage"].(string)
	return pooled(deployment(t, pool.GetName(), image(ref)), pool.GetName())
}

// parts are the workloads of the kit's three releases in ate-system (slot 86).
func parts(t *testing.T) map[string]*unstructured.Unstructured {
	t.Helper()
	out := map[string]*unstructured.Unstructured{}
	for _, args := range kitReleases(t) {
		for _, o := range kagentRelease(t, args...) {
			if slices.Contains([]string{"Pod", "Deployment", "DaemonSet", "ReplicaSet", "StatefulSet", "Job", "CronJob", "ReplicationController"}, o.GetKind()) {
				out[o.GetKind()+" "+o.GetName()] = o
			}
		}
	}
	for _, name := range []string{"DaemonSet atelet", "Deployment rustfs", "Deployment ate-api-server", "Job rustfs-bucket-init"} {
		if out[name] == nil {
			t.Fatalf("the kit's releases hold no %s, only %v", name, slices.Sorted(maps.Keys(out)))
		}
	}
	return out
}

// admittedThere is everything the platform starts in ate-system, by the
// identity that starts it, from both registries.
func admittedThere(t *testing.T, all map[string]*unstructured.Unstructured) []request {
	t.Helper()
	worker, database := workerDeployment(t), databasePod()
	var out []request
	yes := func(what, who string, o *unstructured.Unstructured) {
		out = append(out, request{what + " by " + who, who, o, nil, admitted},
			request{what + " from the own registry by " + who, who, fromOwnRegistry(o), nil, admitted})
	}
	yes("the Deployment of a worker", substrate, worker)
	yes("the ReplicaSet of a worker", kubeSys+"deployment-controller", as("ReplicaSet", worker))
	yes("the ReplicaSet of a worker", manager, as("ReplicaSet", worker))
	yes("the Pod of a worker", kubeSys+"replicaset-controller", as("Pod", worker))
	yes("the Pod of a worker", manager, as("Pod", worker))
	yes("the Pod of the database", cnpg, database)
	yes("the first Job of the database", cnpg, as("Job", database))
	yes("the Pod of that Job", kubeSys+"job-controller", database)
	for _, name := range slices.Sorted(maps.Keys(all)) {
		o := all[name]
		yes(name, flux, o)
		switch o.GetKind() {
		case "Deployment":
			yes("the ReplicaSet of "+name, kubeSys+"deployment-controller", as("ReplicaSet", o))
			yes("the Pod of "+name, kubeSys+"replicaset-controller", as("Pod", o))
		case "DaemonSet":
			yes("the Pod of "+name, kubeSys+"daemon-set-controller", as("Pod", o))
		case "Job":
			yes("the Pod of "+name, kubeSys+"job-controller", as("Pod", o))
		}
	}
	return out
}

func namespaceTable(t *testing.T) []request {
	t.Helper()
	all := parts(t)
	replicaSets, pods := kubeSys+"deployment-controller", kubeSys+"replicaset-controller"
	worker := workerDeployment(t)
	set, pod := as("ReplicaSet", worker), as("Pod", worker)
	store, node := all["Deployment rustfs"], all["DaemonSet atelet"]
	storePod := as("Pod", store)
	job := all["Job rustfs-bucket-init"]
	genuine := templateOf(worker)["spec"].(fields)["containers"].([]any)[0].(fields)["image"].(string)
	repository, _, _ := strings.Cut(genuine, "@")
	other := "sha256:" + strings.Repeat("c", 64)
	shell := origin + "proxy-dockerhub/library/busybox:1.37"
	mount := func(path string) func(pod, first fields) { return volume("hostPath", fields{"path": path}) }
	scaled := func(o *unstructured.Unstructured) *unstructured.Unstructured {
		c := o.DeepCopy()
		c.Object["spec"].(fields)["replicas"] = int64(3)
		meta, _ := templateOf(c)["metadata"].(fields)
		if meta == nil {
			meta = fields{}
			templateOf(c)["metadata"] = meta
		}
		meta["annotations"] = fields{"kubectl.kubernetes.io/restartedAt": "now"}
		return c
	}
	elsewhere := but(pod, runs(shell))
	elsewhere.SetNamespace("acme")
	noAccount := but(storePod, func(pod, _ fields) { delete(pod, "serviceAccountName") })
	database := databasePod()

	out := append(admittedThere(t, all),
		request{"the worker of an earlier release", pods, but(pod, runs(repository+"@"+earlier)), nil, admitted},

		// Around the writer.
		request{"a Pod in the full shape of a worker by a person", person, pod, nil, writer},
		request{"a Pod in the full shape of a part by a person", person, storePod, nil, writer},
		request{"a Pod in the full shape of the database by a person", person, database, nil, writer},
		request{"a worker's Deployment by a person", person, worker, nil, writer},
		request{"a worker's Deployment by the release", flux, worker, nil, writer},
		request{"a worker's ReplicaSet by a person", person, set, nil, writer},
		request{"a worker's ReplicaSet by the Substrate controller", substrate, set, nil, writer},
		request{"a worker's Pod by the Substrate controller", substrate, pod, nil, writer},
		request{"a worker as a Job by a person", person, as("Job", worker), nil, writer},
		request{"a worker as a Job by the release", flux, as("Job", worker), nil, writer},
		request{"a worker as a CronJob by a person", person, as("CronJob", worker), nil, writer},
		request{"a worker as a CronJob by the release", flux, as("CronJob", worker), nil, writer},
		request{"a worker as a StatefulSet by the release", flux, as("StatefulSet", worker), nil, writer},
		request{"a worker as a DaemonSet by the release", flux, as("DaemonSet", worker), nil, writer},
		request{"a worker as a ReplicationController by a person", person, as("ReplicationController", worker), nil, writer},
		request{"a part's Deployment by a person", person, store, nil, writer},
		request{"a part's Deployment by the Substrate controller", substrate, store, nil, writer},
		request{"a part's DaemonSet by a person", person, node, nil, writer},
		request{"a part's Job by a person", person, job, nil, writer},
		request{"a part's Job by the database operator", cnpg, job, nil, writer},
		request{"a part's Pod by the database operator", cnpg, storePod, nil, writer},
		request{"the database's Job by the release", flux, as("Job", database), nil, writer},
		request{"a part as a CronJob by the release", flux, as("CronJob", store), nil, writer},
		request{"a part as a StatefulSet by the release", flux, as("StatefulSet", store), nil, writer},
		request{"a Pod by another account of kube-system", kubeSys + "default", pod, nil, writer},
		request{"a Pod by an account of kube-system named any", kubeSys + "any", pod, nil, writer},
		request{"a ReplicaSet by an account of kube-system named any", kubeSys + "any", set, nil, writer},
		request{"a Pod by an account of the same name elsewhere", "system:serviceaccount:acme:replicaset-controller", pod, nil, writer},
		request{"a Pod by the ReplicationController's controller", kubeSys + "replication-controller", pod, nil, writer},
		request{"a debug container in a worker", person, but(pod, extra("ephemeralContainers", shell)), pod, writer},
		request{"a debug container with the worker image", person, but(pod, extra("ephemeralContainers", genuine)), pod, writer},
		request{"a debug container in a part", person, but(storePod, extra("ephemeralContainers", shell)), storePod, writer},
		request{"another image put into a running worker", person, but(pod, runs(shell)), pod, writer},
		request{"another image put into a running worker by a controller", pods, but(pod, runs(shell)), pod, writer},
		request{"another image put into a part's Deployment by a person", person, but(store, runs(shell)), store, writer},
		request{"another account put into a worker's Deployment by a person", person, but(worker, onAccount("ate-controller")), worker, writer},
		request{"a part's Pod given the label of a worker", person, pooled(storePod, "agents-acme"), storePod, writer},
		request{"a worker's Pod whose label is taken away", person, pooled(pod, ""), pod, writer},
		request{"a worker's Deployment whose label is taken away", person, pooled(worker, ""), worker, writer},
		request{"a CronJob from before the policy, changed", person, but(as("CronJob", store), runs(shell)), as("CronJob", store), writer},

		// Around the form of a worker.
		request{"another image", pods, but(pod, runs(shell)), nil, workerForm},
		request{"another image in the Deployment", substrate, but(worker, runs(shell)), nil, workerForm},
		request{"another image in the ReplicaSet", replicaSets, but(set, runs(shell)), nil, workerForm},
		request{"the worker image by tag", pods, but(pod, runs(repository+":v1.0.0")), nil, workerForm},
		request{"the worker image by another digest", pods, but(pod, runs(repository+"@"+other)), nil, workerForm},
		request{"the worker image of another registry", pods, but(pod, runs(strings.Replace(genuine, origin, "registry.example.org/", 1))), nil, workerForm},
		request{"the worker image of another repository", pods, but(pod, runs(strings.Replace(genuine, "/kagent-dev/", "/someone/", 1))), nil, workerForm},
		request{"an image whose name begins like the worker's", pods, but(pod, runs(strings.Replace(genuine, "@", "-other@", 1))), nil, workerForm},
		request{"an image below the worker's", pods, but(pod, runs(strings.Replace(genuine, "@", "/other@", 1))), nil, workerForm},
		request{"the worker's name behind another path", pods, but(pod, runs(strings.Replace(genuine, origin, origin+"other/", 1))), nil, workerForm},
		request{"the worker of another class", substrate, but(worker, runs(strings.Replace(genuine, "gvisor", "microvm", 1))), nil, workerForm},
		request{"an init container with another image", pods, but(pod, extra("initContainers", shell)), nil, workerForm},
		request{"a second container with another image", pods, but(pod, extra("containers", shell)), nil, workerForm},
		request{"a debug container at the creation", pods, but(pod, extra("ephemeralContainers", shell)), nil, workerForm},
		request{"a worker under a part's account", pods, but(pod, onAccount("substrate-secrets-birth")), nil, workerForm},
		request{"a worker's Deployment changed to a part's account", substrate, but(worker, onAccount("ate-controller")), worker, workerForm},
		request{"a worker of another Organization's account", pods, but(pod, onAccount("agents-other")), nil, workerForm},
		request{"a worker without an account", pods, but(pod, func(pod, _ fields) { delete(pod, "serviceAccountName") }), nil, workerForm},
		request{"a part's account as the pool", pods, but(pooled(pod, "atelet"), onAccount("atelet")), nil, workerForm},

		// Around the form of a part.
		request{"a worker without its label", pods, pooled(pod, ""), nil, partForm},
		request{"a part under the default account", pods, noAccount, nil, partForm},
		request{"a part under an account the release does not know", flux, but(store, onAccount("someone")), nil, partForm},
		request{"a part under another part's account", flux, but(store, onAccount("substrate-secrets-birth")), nil, partForm},
		request{"a part with another image", flux, but(store, runs(shell)), nil, partForm},
		request{"a part's Job with another image", flux, but(job, runs(shell)), nil, partForm},
		request{"a part's DaemonSet with another image", flux, but(node, runs(shell)), nil, partForm},
		request{"a part with another init container", flux, but(store, extra("initContainers", shell)), nil, partForm},
		request{"a part from another registry", flux, but(store, runs("registry.example.org/proxy-dockerhub/rustfs/rustfs:1.0.3")), nil, partForm},
		request{"a part without a tag", flux, but(store, runs(origin+"proxy-dockerhub/rustfs/rustfs")), nil, partForm},
		request{"a part by the moving tag", flux, but(store, runs(origin+"proxy-dockerhub/rustfs/rustfs:latest")), nil, partForm},
		request{"a repository whose name begins like the part's", flux, but(store, runs(origin+"proxy-dockerhub/rustfs/rustfs-tools:1")), nil, partForm},
		request{"the database with another image", cnpg, but(database, runs(shell)), nil, partForm},

		// Around the paths of the host.
		request{"a worker with the root of the host", pods, but(pod, mount("/")), nil, hostPath},
		request{"a worker with a path below its own", substrate, but(worker, mount("/var/lib/ate/x")), nil, hostPath},
		request{"a worker with the node agent's path", pods, but(pod, mount("/var/lib/kubelet/plugins")), nil, hostPath},
		request{"a worker with an image as a volume", pods, but(pod, volume("image", fields{"reference": shell})), nil, hostPath},
		request{"a part with the worker's path", flux, but(store, mount("/var/lib/ate")), nil, hostPath},
		request{"the node agent with another path", flux, but(node, mount("/etc")), nil, hostPath},
		request{"the database with a path of the host", cnpg, but(database, mount("/var/lib/ate")), nil, hostPath},

		// Around the node.
		request{"a privileged worker", pods, but(pod, func(_, first fields) { first["securityContext"] = fields{"privileged": true} }), nil, nodeShare},
		request{"a worker on the host network", pods, but(pod, func(pod, _ fields) { pod["hostNetwork"] = true }), nil, nodeShare},
		request{"the node agent in the host's processes", flux, but(node, func(pod, _ fields) { pod["hostPID"] = true }), nil, nodeShare},
		request{"a part in the host's memory", flux, but(store, func(pod, _ fields) { pod["hostIPC"] = true }), nil, nodeShare},
		request{"a part on a port of the node", flux, but(store, func(_, first fields) {
			first["ports"] = []any{fields{"containerPort": int64(9000), "hostPort": int64(9000)}}
		}), nil, nodeShare},

		// No label and no way out takes an object out of the rule.
		request{"the label that exempts from the policy engine", person, labelled(pod), nil, writer},
		request{"another image while it is being deleted", person, deleting(but(pod, runs(shell))), deleting(pod), writer},

		// What the rule leaves alone.
		request{"another namespace", person, elsewhere, nil, notJudged},
		request{"the end of a deletion", kubeSys + "generic-garbage-collector", pod, deleting(pod), notJudged},
		request{"a label on a running worker", person, labelledBeside(pod), pod, notJudged},
		request{"a CronJob from before the policy, unchanged", person, labelled(as("CronJob", store)), as("CronJob", store), notJudged},
		request{"the node agent restarted", person, scaled(node), node, notJudged},
		request{"the release writes a part again with a new tag", flux, but(store, runs(origin+"proxy-dockerhub/rustfs/rustfs:1.0.4")), store, admitted},
	)
	for _, o := range []*unstructured.Unstructured{worker, store, set, but(store, runs(shell))} {
		out = append(out, request{o.GetKind() + " " + o.GetName() + " scaled and restarted", person, scaled(o), o, notJudged})
	}
	return out
}

// The rule and an Organization's release take the worker image from one place,
// workerPool.image of the chart: an image written there is admitted with no other
// edit, and the one before it only from the list of earlier digests.
func TestTheRuleFollowsTheWorkerImage(t *testing.T) {
	next := "sha256:" + strings.Repeat("e", 64)
	moved := []string{"--set", "workerPool.image.digest=" + next}
	pod := func(values ...string) *unstructured.Unstructured {
		return as("Pod", workerDeployment(t, values...))
	}
	digest := func(o *unstructured.Unstructured) string {
		_, d, _ := strings.Cut(templateOf(o)["spec"].(fields)["containers"].([]any)[0].(fields)["image"].(string), "@")
		return d
	}
	former := pod()
	renamed := []string{"--set", "workerPool.image.repository=" + origin + "substrate/ateworker-next"}
	kept := append([]string{"--set", "namespaceAdmission.previousWorkerDigests={" + digest(former) + "}"}, moved...)
	by := kubeSys + "replicaset-controller"
	for _, x := range []struct {
		name   string
		values []string
		table  []request
	}{
		{"another digest", moved, []request{
			{"the new worker", by, pod(moved...), nil, admitted},
			{"the new worker from the own registry", by, fromOwnRegistry(pod(moved...)), nil, admitted},
			{"the former worker", by, former, nil, workerForm},
		}},
		{"another digest, the former one kept", kept, []request{
			{"the new worker", by, pod(moved...), nil, admitted},
			{"the former worker", by, former, nil, admitted},
			{"the former worker from the own registry", by, fromOwnRegistry(former), nil, admitted},
		}},
		{"another repository", renamed, []request{
			{"the new worker", by, pod(renamed...), nil, admitted},
			{"the former worker", by, former, nil, workerForm},
		}},
	} {
		pol, _ := render(t, namespace, x.values...)
		if bad := wrong(compile(pol, true), x.table); len(bad) > 0 {
			t.Errorf("%s:\n%s", x.name, strings.Join(bad, "\n"))
		}
	}
}

var tagOrDigest = regexp.MustCompile(`(:[^:/@]+)?(@sha256:[0-9a-f]+)?$`)

// The Job that gives a secret its first value runs a general image, which no
// other part runs: that image and the account substrate-secrets-birth are
// admitted together only, and the account runs no image but those of its Jobs.
func TestTheBirthImageAndItsAccountBelongTogether(t *testing.T) {
	const account, name = "substrate-secrets-birth", "/curlimages/curl"
	pol, _ := render(t, namespace)
	var allowed map[string][]string
	for _, v := range pol.Spec.Variables {
		if v.Name == "partImages" {
			if err := json.Unmarshal([]byte(strings.ReplaceAll(v.Expression, "'", `"`)), &allowed); err != nil {
				t.Fatal(err)
			}
		}
	}

	// What the Jobs of the account run, as the kit's releases render them.
	var birth *unstructured.Unstructured
	var ref string
	var run []string
	for _, o := range parts(t) {
		pod := templateOf(o)["spec"].(fields)
		if pod["serviceAccountName"] != account {
			continue
		}
		for _, list := range []string{"containers", "initContainers"} {
			all, _ := pod[list].([]any)
			for _, x := range all {
				image := x.(fields)["image"].(string)
				repository := tagOrDigest.ReplaceAllString(image, "")
				run = append(run, repository, strings.Replace(repository, origin, ownRegistry, 1))
				if strings.HasSuffix(repository, name) {
					// That container alone, so that nothing else in the Pod is refused.
					ref, birth = image, but(as("Pod", o), func(pod, _ fields) {
						pod["containers"] = []any{x}
						delete(pod, "initContainers")
					})
				}
			}
		}
	}
	if birth == nil {
		t.Fatalf("no Job under %s runs %s, only %v", account, name, run)
	}
	slices.Sort(run)
	run = slices.Compact(run)
	if got := slices.Sorted(slices.Values(allowed[account])); !slices.Equal(got, run) {
		t.Errorf("%s may run %v, its Jobs run %v", account, got, run)
	}

	by := kubeSys + "job-controller"
	repository := tagOrDigest.ReplaceAllString(ref, "")
	table := []request{
		{"the birth image under its account", by, birth, nil, admitted},
		{"the birth image from the own registry under its account", by, fromOwnRegistry(birth), nil, admitted},
		{"the birth image under an account the release does not know", by, but(birth, onAccount("someone")), nil, partForm},
		{"the birth image under no account", by, but(birth, func(pod, _ fields) { delete(pod, "serviceAccountName") }), nil, partForm},
		{"the birth image beside a foreign one", by, but(birth, extra("containers", origin+"proxy-dockerhub/library/busybox:1.37")), nil, partForm},
	}
	for _, foreign := range []string{
		origin + "proxy-dockerhub/library/busybox:1.37",
		strings.Replace(ref, origin, "registry.example.org/", 1),
		strings.Replace(ref, "/curlimages/", "/someone/", 1),
		strings.Replace(ref, origin, origin+"other/", 1),
		repository + "-other:1.0.0",
		repository + "/other:1.0.0",
		repository + ":latest",
		repository,
	} {
		table = append(table, request{"the birth account with " + foreign, by, but(birth, runs(foreign)), nil, partForm})
	}
	for part, images := range allowed {
		if part == account {
			continue
		}
		table = append(table, request{"the birth image under " + part, by, but(birth, onAccount(part)), nil, partForm})
		for _, image := range images {
			if !slices.Contains(run, image) {
				table = append(table, request{"the birth account with the image of " + part + " " + image, by, but(birth, runs(image+":1.0.0")), nil, partForm})
			}
		}
	}
	if bad := wrong(compile(pol, true), table); len(bad) > 0 {
		t.Error(strings.Join(bad, "\n"))
	}
}

// The kit's slot restates no worker image and no earlier digest: the guard
// worker-image-moves reads both from the values of the chart alone.
func TestTheSlotNamesNoWorkerImage(t *testing.T) {
	raw, err := os.ReadFile(kagentSlot)
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range decode(t, raw) {
		o := unstructured.Unstructured{Object: doc}
		for _, path := range [][]string{{"workerPool", "image"}, {"namespaceAdmission", "previousWorkerDigests"}} {
			if v, found, _ := unstructured.NestedFieldNoCopy(doc, append([]string{"spec", "values"}, path...)...); found {
				t.Errorf("%s %s gives %s = %v; it belongs in %s/values.yaml", o.GetKind(), o.GetName(), strings.Join(path, "."), v, kagentChart)
			}
		}
	}
}

// labelledBeside is o with one more label, the others kept.
func labelledBeside(o *unstructured.Unstructured) *unstructured.Unstructured {
	c := o.DeepCopy()
	labels := c.GetLabels()
	labels["example.test/seen"] = "yes"
	c.SetLabels(labels)
	return c
}

// chartRegistry is the registry host, with its slash, of workerPool.image in
// the chart's values.
func chartRegistry() string {
	raw, err := os.ReadFile(filepath.Join(kagentChart, "values.yaml"))
	if err != nil {
		panic(err)
	}
	var values struct {
		WorkerPool struct {
			Image struct{ Repository string }
		}
	}
	if err := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096).Decode(&values); err != nil {
		panic(err)
	}
	host, _, ok := strings.Cut(values.WorkerPool.Image.Repository, "/")
	if !ok {
		panic("workerPool.image.repository names no registry")
	}
	return host + "/"
}
