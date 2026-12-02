package suite

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SEC-G12, the first Application with its database password injected
// (SEC-213). The proof Application is a WordPress (bp-wordpress-tenant) that
// the check installs itself through the helper of a test Organization
// (fixture_org.go: Organization gate-sec-g12, plan m, the Application
// sec-g12-wp singleton in the first region). In that region it records:
//
//  1. the Organization and the Application are Ready;
//  2. the WordPress pods of the Application take no value from a Secret: no
//     container or init container has an env entry with secretKeyRef or an
//     envFrom secretRef. The pods are those of the release that each
//     HelmRelease of the Application (label catalyst.openova.io/app) names,
//     with a container wordpress; none found fails;
//  3. each such pod mounts the password as the file db-password of a CSI
//     volume (driver secrets-store.csi.k8s.io) in its wordpress container:
//     the volume's SecretProviderClass has provider openbao, role workload,
//     no secretObjects, and the object db-password at the path of a static
//     role of OpenBao's database engine for the pod's own service account,
//     db/static-creds/<namespace>.<the pod's service account>.<database>
//     (SEC-290; whether that password works and rotates is SEC-G13's);
//  4. a Ready pod serves the page: its readiness path, with the Host header
//     of its probe, answers HTTP 200 with a WordPress page, read inside the
//     container (the page comes from the database, so the mounted password
//     opened it);
//  5. one Secret of the namespace holds the database owner's password: the
//     Secret the CNPG Cluster of the release names as its owner password
//     holds the Cluster's owner as username and a password that no other
//     Secret of the namespace holds, and the register at RepoRoot matches it
//     with entry wordpress-db-owner of class U and removal SEC-291 (namespace
//     <organization>). The password is compared inside the check and never
//     written to the evidence.
//
// Then it removes the Organization, also when a step failed. The Organization
// controller deletes its namespace with every object of the Application.
// The check reads with kubectl get and exec only; the console API creates and
// removes. Only a singleton is installed: the two-region path is the one of
// journeys J1 to J5 and of the chart's tests.
const secAppID = "SEC-G12"

const (
	secAppOrg       = "gate-sec-g12"
	secAppName      = "sec-g12-wp"
	secAppBlueprint = "bp-wordpress-tenant"
	secAppWP        = "wordpress"
	secAppObject    = "db-password"
	secAppEntry     = "wordpress-db-owner"
	secAppRemoval   = "SEC-291"
	secAppCSIDriver = "secrets-store.csi.k8s.io"
	secAppRegister  = "scripts/secret-guard-baselines/secret-object-register.yaml"
	secAppAppLabel  = "catalyst.openova.io/app"
)

// secAppPage is the PHP that reads one page inside the WordPress container:
// argument 1 the URL, argument 2 the Host header. It prints the status line,
// then wordpress when the body is a WordPress page, else other.
const secAppPage = `$c = stream_context_create(["http" => ["header" => "Host: " . $argv[2], "ignore_errors" => true, "follow_location" => 0, "timeout" => 15]]);
$b = (string) @file_get_contents($argv[1], false, $c);
echo isset($http_response_header[0]) ? $http_response_header[0] : "no answer", "\n";
echo (strpos($b, "/wp-content/") !== false || strpos($b, "/wp-includes/") !== false) ? "wordpress" : "other", "\n";`

type secAppCheck struct {
	kubectl kubectlFunc
	ensure  func(ctx context.Context, cc *CheckContext, slug string) error
	install func(ctx context.Context, cc *CheckContext, org, blueprint, name string, values map[string]any) error
	remove  func(ctx context.Context, cc *CheckContext, slug string) error
}

func init() {
	RegisterCheck(secAppCheck{kubectl: kube.Region.Run, ensure: EnsureOrganization, install: InstallBlueprint, remove: RemoveOrganization})
}

func (secAppCheck) ID() string { return secAppID }

// secAppPod is the part of a pod the check reads.
type secAppPod struct {
	Metadata struct {
		Name      string            `json:"name"`
		Namespace string            `json:"namespace"`
		Labels    map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		ServiceAccountName string      `json:"serviceAccountName"`
		Containers         []secAppCtr `json:"containers"`
		InitContainers     []secAppCtr `json:"initContainers"`
		Volumes            []struct {
			Name string `json:"name"`
			CSI  *struct {
				Driver           string            `json:"driver"`
				VolumeAttributes map[string]string `json:"volumeAttributes"`
			} `json:"csi"`
		} `json:"volumes"`
	} `json:"spec"`
	Status struct {
		Phase      string `json:"phase"`
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
	} `json:"status"`
}

type secAppCtr struct {
	Name string `json:"name"`
	Env  []struct {
		Name      string `json:"name"`
		Value     string `json:"value"`
		ValueFrom *struct {
			SecretKeyRef *struct {
				Name string `json:"name"`
			} `json:"secretKeyRef"`
		} `json:"valueFrom"`
	} `json:"env"`
	EnvFrom []struct {
		SecretRef *struct {
			Name string `json:"name"`
		} `json:"secretRef"`
	} `json:"envFrom"`
	Ports []struct {
		Name          string `json:"name"`
		ContainerPort int    `json:"containerPort"`
	} `json:"ports"`
	VolumeMounts []struct {
		Name      string `json:"name"`
		MountPath string `json:"mountPath"`
	} `json:"volumeMounts"`
	ReadinessProbe *struct {
		HTTPGet *struct {
			Path        string          `json:"path"`
			Port        json.RawMessage `json:"port"`
			HTTPHeaders []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"httpHeaders"`
		} `json:"httpGet"`
	} `json:"readinessProbe"`
}

func (p secAppPod) ready() bool {
	for _, c := range p.Status.Conditions {
		if c.Type == "Ready" {
			return c.Status == "True"
		}
	}
	return false
}

func (p secAppPod) container(name string) *secAppCtr {
	for i := range p.Spec.Containers {
		if p.Spec.Containers[i].Name == name {
			return &p.Spec.Containers[i]
		}
	}
	return nil
}

// secAppState is what the steps learn and hand on.
type secAppState struct {
	ns       string
	rels     []string
	pods     []secAppPod
	files    map[string]string // pod name -> path of the mounted file db-password
	paths    map[string]string // pod name -> the secretPath of object db-password
	clusters []string
}

func (c secAppCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	if cc.RepoRoot == "" {
		return errors.New("the run has no --repo-root, so the register cannot be read")
	}
	region := cc.Regions[0]
	n := 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, secAppID, n, name, fn)
	}
	st := &secAppState{files: map[string]string{}, paths: map[string]string{}}
	tried := false
	ready := step("an Application "+secAppName+" of "+secAppBlueprint+" is Ready in Organization "+secAppOrg+", singleton in region "+region.ID, func(ev Evidence) error {
		ev["organization"], ev["application"], ev["blueprint"], ev["region"] = secAppOrg, secAppName, secAppBlueprint, region.ID
		tried = true
		if err := c.ensure(ctx, cc, secAppOrg); err != nil {
			return err
		}
		return c.install(ctx, cc, secAppOrg, secAppBlueprint, secAppName, nil)
	})
	found := ready && step("the WordPress pods of "+secAppName+" take no value from a Secret (no secretKeyRef, no envFrom secretRef) in region "+region.ID, func(ev Evidence) error {
		if err := c.findPods(ctx, region, secAppOrg, secAppName, st, ev); err != nil {
			return err
		}
		return secAppNoSecretRefs(st.pods, ev)
	})
	mounted := found && step("each WordPress pod reads the database password as the file "+secAppObject+" of a CSI volume of provider openbao with no secretObjects, at the static role path of its own service account", func(ev Evidence) error {
		return c.mounts(ctx, region, st, ev)
	})
	if found {
		step("a Ready WordPress pod of "+secAppName+" serves its page with HTTP 200 in region "+region.ID, func(ev Evidence) error {
			return c.page(ctx, region, st, ev)
		})
	}
	if mounted {
		step("one Secret of the namespace holds the database owner's password, the one the database operator reads, and register entry "+secAppEntry+" (class U, removal "+secAppRemoval+") matches it", func(ev Evidence) error {
			return c.oneSecret(ctx, region, cc.RepoRoot, st, ev)
		})
	}
	if tried {
		step("the Organization "+secAppOrg+" is removed", func(ev Evidence) error {
			ev["organization"] = secAppOrg
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Minute)
			defer cancel()
			return c.remove(cleanup, cc, secAppOrg)
		})
	}
	return nil
}

// findPods reads the Application's HelmReleases and the running pods of
// their releases that have a WordPress container.
func (c secAppCheck) findPods(ctx context.Context, region kube.Region, org, app string, st *secAppState, ev Evidence) error {
	out, err := c.kubectl(region, ctx, nil, "-n", org, "get", "helmreleases.helm.toolkit.fluxcd.io", "-l", secAppAppLabel+"="+app, "-o", "json")
	if err != nil {
		return err
	}
	var hrs struct {
		Items []struct {
			Metadata struct{ Name, Namespace string } `json:"metadata"`
			Spec     struct {
				ReleaseName     string `json:"releaseName"`
				TargetNamespace string `json:"targetNamespace"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &hrs); err != nil {
		return fmt.Errorf("the HelmReleases of %s are not JSON: %v", app, err)
	}
	if len(hrs.Items) == 0 {
		return fmt.Errorf("no HelmRelease labelled %s=%s in namespace %s", secAppAppLabel, app, org)
	}
	for _, h := range hrs.Items {
		ns, rel := nonEmpty(h.Spec.TargetNamespace, h.Metadata.Namespace), nonEmpty(h.Spec.ReleaseName, h.Metadata.Name)
		if st.ns != "" && ns != st.ns {
			return fmt.Errorf("the HelmReleases of %s install into %s and %s", app, st.ns, ns)
		}
		st.ns = ns
		st.rels = append(st.rels, rel)
		out, err := c.kubectl(region, ctx, nil, "-n", ns, "get", "pods", "-l", "app.kubernetes.io/instance="+rel, "-o", "json")
		if err != nil {
			return err
		}
		var list struct {
			Items []secAppPod `json:"items"`
		}
		if err := json.Unmarshal(out, &list); err != nil {
			return fmt.Errorf("the pods of release %s are not JSON: %v", rel, err)
		}
		for _, p := range list.Items {
			if p.Status.Phase == "Running" && p.container(secAppWP) != nil {
				st.pods = append(st.pods, p)
			}
		}
	}
	names := []string{}
	for _, p := range st.pods {
		names = append(names, p.Metadata.Name)
	}
	ev["namespace"], ev["releases"], ev["pods"] = st.ns, st.rels, names
	if len(st.pods) == 0 {
		return fmt.Errorf("no running pod with a container %s in releases %v of namespace %s: nothing was measured", secAppWP, st.rels, st.ns)
	}
	return nil
}

// secAppNoSecretRefs fails on any env entry with secretKeyRef or envFrom
// secretRef in a container or init container of the pods.
func secAppNoSecretRefs(pods []secAppPod, ev Evidence) error {
	refs, containers := []string{}, 0
	for _, p := range pods {
		for _, ct := range append(append([]secAppCtr{}, p.Spec.InitContainers...), p.Spec.Containers...) {
			containers++
			for _, e := range ct.Env {
				if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
					refs = append(refs, fmt.Sprintf("%s/%s env %s <- secretKeyRef %s", p.Metadata.Name, ct.Name, e.Name, e.ValueFrom.SecretKeyRef.Name))
				}
			}
			for _, e := range ct.EnvFrom {
				if e.SecretRef != nil {
					refs = append(refs, fmt.Sprintf("%s/%s envFrom secretRef %s", p.Metadata.Name, ct.Name, e.SecretRef.Name))
				}
			}
		}
	}
	ev["containers_read"], ev["secret_references"] = containers, refs
	if len(refs) > 0 {
		return fmt.Errorf("%d value(s) come from a Secret: %s", len(refs), strings.Join(refs, "; "))
	}
	return nil
}

// mounts checks the CSI volume, its SecretProviderClass and the object path
// of every pod, and keeps the path of each pod's mounted file.
func (c secAppCheck) mounts(ctx context.Context, region kube.Region, st *secAppState, ev Evidence) error {
	seen := []string{}
	for _, p := range st.pods {
		ct := p.container(secAppWP)
		vols := map[string]string{} // volume name -> SecretProviderClass
		for _, v := range p.Spec.Volumes {
			if v.CSI != nil && v.CSI.Driver == secAppCSIDriver {
				vols[v.Name] = v.CSI.VolumeAttributes["secretProviderClass"]
			}
		}
		spc, mount := "", ""
		for _, m := range ct.VolumeMounts {
			if s, ok := vols[m.Name]; ok {
				spc, mount = s, m.MountPath
			}
		}
		if spc == "" {
			return fmt.Errorf("pod %s mounts no CSI volume of driver %s in container %s", p.Metadata.Name, secAppCSIDriver, secAppWP)
		}
		out, err := c.kubectl(region, ctx, nil, "-n", st.ns, "get", "secretproviderclasses.secrets-store.csi.x-k8s.io", spc, "-o", "json")
		if err != nil {
			return err
		}
		var class struct {
			Spec struct {
				Provider      string            `json:"provider"`
				Parameters    map[string]string `json:"parameters"`
				SecretObjects []any             `json:"secretObjects"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(out, &class); err != nil {
			return fmt.Errorf("the SecretProviderClass %s is not JSON: %v", spc, err)
		}
		path := secAppObjectPath(class.Spec.Parameters["objects"], secAppObject)
		// SEC-290: the static role of the pod's own service account,
		// db/static-creds/<namespace>.<service account>.<database>.
		want := "db/static-creds/" + st.ns + "." + p.Spec.ServiceAccountName + "."
		seen = append(seen, p.Metadata.Name+" "+spc+" "+path)
		switch {
		case class.Spec.Provider != "openbao" || class.Spec.Parameters["roleName"] != "workload":
			return fmt.Errorf("the SecretProviderClass %s has provider %q and role %q, not openbao and workload", spc, class.Spec.Provider, class.Spec.Parameters["roleName"])
		case len(class.Spec.SecretObjects) > 0:
			return fmt.Errorf("the SecretProviderClass %s sets secretObjects: the driver would make a Secret of the value", spc)
		case p.Spec.ServiceAccountName == "" || !strings.HasPrefix(path, want) || !secDBName.MatchString(strings.TrimPrefix(path, want)):
			return fmt.Errorf("the SecretProviderClass %s reads object %s at %q, not %s<database>", spc, secAppObject, path, want)
		}
		st.files[p.Metadata.Name] = strings.TrimSuffix(mount, "/") + "/" + secAppObject
		st.paths[p.Metadata.Name] = path
	}
	ev["classes"] = seen
	return nil
}

// secAppObjectPath reads the secretPath of the object named obj from the
// objects parameter of a SecretProviderClass, a YAML list of maps of plain
// or quoted scalars, one field per line.
func secAppObjectPath(objects, obj string) string {
	item := map[string]string{}
	found := ""
	flush := func() {
		if item["objectName"] == obj && found == "" {
			found = item["secretPath"]
		}
		item = map[string]string{}
	}
	for _, line := range strings.Split(objects, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "- ") {
			flush()
			t = strings.TrimSpace(strings.TrimPrefix(t, "- "))
		}
		k, v, ok := strings.Cut(t, ":")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if u, err := strconv.Unquote(v); err == nil {
			v = u
		} else if len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
			v = v[1 : len(v)-1]
		}
		item[strings.TrimSpace(k)] = v
	}
	flush()
	return found
}

// page reads the readiness path of a Ready pod inside its container.
func (c secAppCheck) page(ctx context.Context, region kube.Region, st *secAppState, ev Evidence) error {
	for _, p := range st.pods {
		if !p.ready() {
			continue
		}
		ct := p.container(secAppWP)
		if ct.ReadinessProbe == nil || ct.ReadinessProbe.HTTPGet == nil {
			return fmt.Errorf("the container %s of pod %s has no HTTP readiness probe to read the page by", secAppWP, p.Metadata.Name)
		}
		g := ct.ReadinessProbe.HTTPGet
		port := 0
		var name string
		if json.Unmarshal(g.Port, &port) != nil && json.Unmarshal(g.Port, &name) == nil {
			for _, cp := range ct.Ports {
				if cp.Name == name {
					port = cp.ContainerPort
				}
			}
		}
		host := ""
		for _, h := range g.HTTPHeaders {
			if strings.EqualFold(h.Name, "Host") {
				host = h.Value
			}
		}
		if port == 0 || host == "" {
			return fmt.Errorf("the readiness probe of pod %s names no port (%s) or no Host header", p.Metadata.Name, string(g.Port))
		}
		url := fmt.Sprintf("http://127.0.0.1:%d%s", port, nonEmpty(g.Path, "/"))
		out, err := c.kubectl(region, ctx, nil, "-n", st.ns, "exec", p.Metadata.Name, "-c", secAppWP, "--", "php", "-r", secAppPage, "--", url, host)
		if err != nil {
			return err
		}
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		ev["pod"], ev["url"], ev["host"], ev["answer"] = p.Metadata.Name, url, host, lines
		if len(lines) != 2 || !regexp.MustCompile(`^HTTP/\S+ 200( |$)`).MatchString(strings.TrimSpace(lines[0])) || strings.TrimSpace(lines[1]) != "wordpress" {
			return fmt.Errorf("%s with Host %s answered %q, not HTTP 200 with a WordPress page", url, host, strings.Join(lines, " | "))
		}
		return nil
	}
	return errors.New("no WordPress pod of the Application is Ready")
}

// oneSecret reads the owner Secret of the release's CNPG Cluster: it holds the
// Cluster's owner as username and a password that no other Secret of the
// namespace holds, and the register matches it.
func (c secAppCheck) oneSecret(ctx context.Context, region kube.Region, root string, st *secAppState, ev Evidence) error {
	owner, role, err := c.ownerSecret(ctx, region, st, ev)
	if err != nil {
		return err
	}
	out, err := c.kubectl(region, ctx, nil, "-n", st.ns, "get", "secrets", "-o", "json")
	if err != nil {
		return err
	}
	var list struct {
		Items []struct {
			Metadata struct{ Name string } `json:"metadata"`
			Data     map[string]string     `json:"data"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return fmt.Errorf("the Secrets of namespace %s are not JSON: %v", st.ns, err)
	}
	decoded := map[string]map[string]string{}
	for _, s := range list.Items {
		decoded[s.Metadata.Name] = map[string]string{}
		for k, v := range s.Data {
			raw, err := base64.StdEncoding.DecodeString(v)
			if err != nil {
				return fmt.Errorf("the Secret %s key %s is not base64: %v", s.Metadata.Name, k, err)
			}
			decoded[s.Metadata.Name][k] = string(raw)
		}
	}
	ev["secrets_read"], ev["owner_secret"], ev["owner"] = len(list.Items), owner, role
	data, ok := decoded[owner]
	switch {
	case !ok:
		return fmt.Errorf("the owner Secret %s of the database operator is not in namespace %s", owner, st.ns)
	case data["username"] != role || data["password"] == "":
		return fmt.Errorf("the owner Secret %s holds username %q and a password of %d characters; want the owner %s and a password", owner, data["username"], len(data["password"]), role)
	}
	holders := []string{}
	for name, keys := range decoded {
		for _, v := range keys {
			if strings.Contains(v, data["password"]) {
				holders = append(holders, name)
				break
			}
		}
	}
	sort.Strings(holders)
	ev["holders"] = holders
	if len(holders) != 1 || holders[0] != owner {
		return fmt.Errorf("the owner's password is in the Secrets %v; want exactly the owner Secret %s of the database operator", holders, owner)
	}
	return secAppRegistered(root, owner, ev)
}

// ownerSecret is the Secret that the CNPG Cluster of the release names in
// spec.bootstrap (initdb or pg_basebackup), and the owner role named there.
func (c secAppCheck) ownerSecret(ctx context.Context, region kube.Region, st *secAppState, ev Evidence) (string, string, error) {
	out, err := c.kubectl(region, ctx, nil, "-n", st.ns, "get", "clusters.postgresql.cnpg.io", "-o", "json")
	if err != nil {
		return "", "", err
	}
	type boot struct {
		Owner  string                 `json:"owner"`
		Secret *struct{ Name string } `json:"secret"`
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Spec struct {
				Bootstrap struct {
					InitDB       *boot `json:"initdb"`
					PGBaseBackup *boot `json:"pg_basebackup"`
				} `json:"bootstrap"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return "", "", fmt.Errorf("the CNPG Clusters of namespace %s are not JSON: %v", st.ns, err)
	}
	names, owners := []string{}, []string{}
	for _, cl := range list.Items {
		if rel := cl.Metadata.Labels["app.kubernetes.io/instance"]; rel == "" || !slices.Contains(st.rels, rel) {
			continue
		}
		b := cl.Spec.Bootstrap
		switch {
		case b.InitDB != nil && b.InitDB.Secret != nil && b.InitDB.Secret.Name != "":
			names, owners = append(names, b.InitDB.Secret.Name), append(owners, b.InitDB.Owner)
		case b.PGBaseBackup != nil && b.PGBaseBackup.Secret != nil && b.PGBaseBackup.Secret.Name != "":
			names, owners = append(names, b.PGBaseBackup.Secret.Name), append(owners, b.PGBaseBackup.Owner)
		default:
			return "", "", fmt.Errorf("the CNPG Cluster %s names no owner Secret in spec.bootstrap", cl.Metadata.Name)
		}
		st.clusters = append(st.clusters, cl.Metadata.Name)
	}
	ev["clusters"] = st.clusters
	if len(names) != 1 {
		return "", "", fmt.Errorf("the releases %v have %d CNPG Cluster(s) with an owner Secret (%v), want 1", st.rels, len(names), names)
	}
	return names[0], owners[0], nil
}

// secAppRegistered reads entry wordpress-db-owner of the register at root
// (one field per line, strings in double quotes) and checks it against the
// owner Secret.
func secAppRegistered(root, owner string, ev Evidence) error {
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(secAppRegister))) //nolint:gosec // G304: the register of the checkout the run names (--repo-root)
	if err != nil {
		return fmt.Errorf("the register cannot be read: %v", err)
	}
	entry, in := map[string]string{}, false
	for _, line := range strings.Split(string(b), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "- id:") {
			if in {
				break
			}
			in = strings.TrimSpace(strings.TrimPrefix(t, "- id:")) == secAppEntry
			continue
		}
		if in && !strings.HasPrefix(line, "    ") {
			break
		}
		if k, v, ok := strings.Cut(t, ":"); in && ok {
			v = strings.TrimSpace(v)
			if u, err := strconv.Unquote(v); err == nil {
				v = u
			}
			entry[strings.TrimSpace(k)] = v
		}
	}
	ev["register_entry"] = map[string]string{"id": secAppEntry, "namespace": entry["namespace"], "name": entry["name"], "class": entry["class"], "removal": entry["removal"]}
	if len(entry) == 0 {
		return fmt.Errorf("the register %s has no entry %s", secAppRegister, secAppEntry)
	}
	pat, err := regexp.Compile(entry["name"])
	switch {
	case err != nil:
		return fmt.Errorf("the name pattern %q of entry %s does not compile: %v", entry["name"], secAppEntry, err)
	case entry["namespace"] != "<organization>" || entry["class"] != "U" || entry["removal"] != secAppRemoval:
		return fmt.Errorf("entry %s is namespace %q, class %q, removal %q; want <organization>, U, %s", secAppEntry, entry["namespace"], entry["class"], entry["removal"], secAppRemoval)
	case pat.FindString(owner) != owner:
		return fmt.Errorf("entry %s (name %q) does not match the owner Secret %s", secAppEntry, entry["name"], owner)
	}
	return nil
}
