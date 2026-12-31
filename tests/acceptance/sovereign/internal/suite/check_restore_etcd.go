package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check FND-G16, the etcd restore drill of decision record 0036 (B1 etcd row,
// B3 and B4). Every control-plane server of a region uploads its own etcd
// snapshot every 12 hours to its own folder etcd/<region>/<node>/ of the
// bucket; a server from before decision record 0071 uploads to etcd/<region>/
// itself. The drill reads both places. The endpoint, the bucket, the folder and
// the key pair are in the k3s file /etc/rancher/k3s/config.yaml.d/etcd-s3.yaml,
// which only root reads and which is never a Secret (B3). In every region the
// check records:
//
//  1. a namespace fnd-g16-<run> with one Pod on the first control-plane node
//     by name. Its init container fetch (curl) reads that file through a
//     read-only mount of /etc/rancher/k3s, lists the region's folder in the
//     bucket with every server's folder below it, prints every object it listed
//     and fetches the newest scheduled snapshot of the region,
//     etcd-snapshot-<node>-<unix seconds>. Its init container
//     restore runs etcdutl snapshot restore into a single-member store, and
//     its container etcd serves that store on 127.0.0.1 only. The step fails
//     when the Pod is not Ready, when the folder is neither etcd/<region> nor
//     etcd/<region>/<node>, when the object fetched is not the newest
//     scheduled snapshot of the listing (the check picks it again from the
//     printed listing), or when the time in its name is 24 hours ago or more,
//     twice the interval of B1;
//  2. the keys under /registry/namespaces/ of the restored store, listed with
//     etcdctl in that container. The step fails when a namespace that the
//     region lists and that was created more than a minute before the
//     snapshot is missing there, or when no namespace was created before the
//     snapshot (nothing to compare). The minute covers the time from the
//     stamp of a namespace to its write to etcd;
//  3. the deletion of the namespace, waited for.
//
// The drill never touches the running etcd: the restored store lives in an
// emptyDir of the Pod and goes with the namespace. The etcd image is of the
// minor version that k3s embeds (etcd v3.5 in k3s v1.33, the k3s_version of
// infra/providers/huawei/variables.tf).
const restoreEtcdID = "FND-G16"

const (
	restoreEtcdMaxAge = 24 * time.Hour // twice the 12-hour interval of B1
	restoreEtcdMargin = time.Minute
	restoreEtcdPod    = "etcd-drill"
	restoreEtcdClient = "http://127.0.0.1:2379"
	restoreEtcdPeer   = "http://127.0.0.1:2380"
	restoreCurlImage  = "harbor.openova.io/proxy-dockerhub/curlimages/curl:8.10.1"
	restoreEtcdImage  = "harbor.openova.io/proxy-quay/coreos/etcd:v3.5.21"
)

// restoreEtcdName is the name k3s gives a scheduled snapshot; the group is the
// time of the snapshot in Unix seconds.
var restoreEtcdName = regexp.MustCompile(`^etcd-snapshot-[^/]+-([0-9]+)$`)

// restoreEtcdFolder is the folder of B1: etcd/<region>/<node>, or etcd/<region>
// of a server from before decision record 0071. The group is the region's.
var restoreEtcdFolder = regexp.MustCompile(`^(etcd/[^/]+)(/[^/]+)?$`)

// restoreS3Lib is the shell of the drills that read the bucket (FND-G16 and
// FND-G18). The script that includes it sets endpoint (a URL), bucket, region
// and work (a writable folder) and defines creds, which prints the curl
// configuration line user = "<access key>:<secret key>". The key pair reaches
// curl on its standard input, never its command line.
const restoreS3Lib = `
export LC_ALL=C
# s3get KEY-OR-QUERY FILE: one path-style GET of the bucket, signed with SigV4.
s3get() {
	creds | curl -sS -f --max-time 900 -K - --aws-sigv4 "aws:amz:${region}:s3" \
		-H 'x-amz-content-sha256: UNSIGNED-PAYLOAD' -o "$2" "${endpoint%/}/${bucket}/$1"
}
# enc TEXT: TEXT with every / written as %2F, for a query value.
enc() { printf '%s' "$1" | sed 's#/#%2F#g'; }
# list PREFIX: one line object=<last modified>,<key> for every object under
# PREFIX, page after page: a truncated page is followed by the page that
# starts after its last key.
list() {
	after=
	while :; do
		q="?list-type=2&prefix=$(enc "$1")"
		[ -z "$after" ] || q="$q&start-after=$(enc "$after")"
		s3get "$q" "$work/page.xml" || return 1
		tr '<' '\n' < "$work/page.xml" | awk -F'>' '
			$1 == "Contents" { k = ""; t = "" }
			$1 == "Key" { k = $2 }
			$1 == "LastModified" { t = $2 }
			$1 == "/Contents" { print "object=" t "," k }' > "$work/page"
		cat "$work/page"
		grep -q '<IsTruncated>true</IsTruncated>' "$work/page.xml" || return 0
		after=$(sed -n '$s/^object=[^,]*,//p' "$work/page")
		[ -n "$after" ] || return 1
	done
}
`

// restoreEtcdFetch runs in the init container fetch as
// sh -c SCRIPT fetch <k3s configuration folder> <work folder>. It prints
// name=value words and error=<reason> when it stops.
const restoreEtcdFetch = `
cfg=$1/config.yaml.d/etcd-s3.yaml work=$2
# val NAME: the value of NAME in the k3s file, without the quotes of jsonencode.
val() { sed -n "s/^$1: *//p" "$cfg" | sed -n '1{s/^"//;s/"$//;p;}'; }
creds() { printf 'user = "%s:%s"\n' "$(val etcd-s3-access-key)" "$(val etcd-s3-secret-key)"; }
[ -r "$cfg" ] || { echo error=no-etcd-s3-file; exit 1; }
folder=$(val etcd-s3-folder) bucket=$(val etcd-s3-bucket) region=$(val etcd-s3-region)
scheme=https
[ "$(val etcd-s3-insecure)" != true ] || scheme=http
endpoint="$scheme://$(val etcd-s3-endpoint)"
echo "folder=$folder" "bucket=$bucket" "endpoint=$endpoint"
[ -n "$folder" ] && [ -n "$bucket" ] || { echo error=incomplete-etcd-s3-file; exit 1; }
# The region's folder: the first two parts of the server's own.
top=$(printf '%s' "$folder" | cut -d/ -f1,2)
list "$top/" > "$work/objects" || { echo error=list-failed; exit 1; }
cat "$work/objects"
# The newest scheduled snapshot of the region, in a server's folder or directly
# in the region's: the largest time in its name, the first in the listing among
# equals. The folder .metadata holds what K3s notes about a snapshot.
chosen=$(sed 's/^object=[^,]*,//' "$work/objects" | awk -v p="$top/" '
	index($0, p) == 1 {
		b = substr($0, length(p) + 1)
		if (b !~ /^\.metadata\//) sub(/^[^\/]+\//, "", b)
		if (b ~ /^etcd-snapshot-[^\/]+-[0-9]+$/) { n = b; sub(/.*-/, "", n); if (n + 0 > best) { best = n + 0; key = $0 } }
	}
	END { print key }')
[ -n "$chosen" ] || { echo error=no-scheduled-snapshot; exit 1; }
echo "chosen=$chosen"
s3get "$chosen" "$work/snapshot.db" || { echo error=download-failed; exit 1; }
echo "bytes=$(wc -c < "$work/snapshot.db" | tr -d ' ')"
`

// restoreWaits are the waits of a drill: for its Pod or scratch cluster, the
// interval of the looks, and for the deletion of its namespace.
type restoreWaits struct{ ready, every, gone time.Duration }

type restoreEtcdCheck struct {
	kubectl kubectlFunc
	now     func() time.Time
	wait    restoreWaits
}

func init() {
	RegisterCheck(restoreEtcdCheck{kubectl: kube.Region.Run, now: time.Now,
		wait: restoreWaits{ready: 15 * time.Minute, every: 5 * time.Second, gone: 10 * time.Minute}})
}

func (restoreEtcdCheck) ID() string { return restoreEtcdID }

// restoreEtcdSnapshot is the snapshot a region restored.
type restoreEtcdSnapshot struct {
	key string
	at  time.Time
}

func (c restoreEtcdCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	n := 0
	for _, region := range cc.Regions {
		ns := restoreNamespace("fnd-g16")
		var snap restoreEtcdSnapshot
		created := false
		n++
		restored := checkStep(rec, restoreEtcdID, n, "the newest scheduled etcd snapshot of region "+region.ID+
			" is younger than 24 hours and restores into a scratch etcd in namespace "+ns, func(ev Evidence) error {
			var err error
			snap, err = c.restore(ctx, region, ns, &created, ev)
			return err
		})
		if restored {
			n++
			checkStep(rec, restoreEtcdID, n, "the restored store of region "+region.ID+
				" holds every namespace that the region created more than a minute before the snapshot", func(ev Evidence) error {
				return c.compare(ctx, region, ns, snap, ev)
			})
		}
		if created {
			n++
			restoreDeleteStep(ctx, c.kubectl, rec, restoreEtcdID, n, region, ns, c.wait.gone)
		}
	}
	return nil
}

// restore starts the drill Pod of a region and judges what its fetch printed.
func (c restoreEtcdCheck) restore(ctx context.Context, region kube.Region, ns string, created *bool, ev Evidence) (restoreEtcdSnapshot, error) {
	ev["region"], ev["namespace"] = region.ID, ns
	out, err := c.kubectl(region, ctx, nil, "get", "nodes", "-l", secControlPlane, "-o", "jsonpath={.items[*].metadata.name}")
	if err != nil {
		return restoreEtcdSnapshot{}, err
	}
	nodes := strings.Fields(string(out))
	if len(nodes) == 0 {
		return restoreEtcdSnapshot{}, fmt.Errorf("region %s has no node with the label %s", region.ID, secControlPlane)
	}
	sort.Strings(nodes)
	ev["node"] = nodes[0]
	if _, err := c.kubectl(region, ctx, nil, "create", "namespace", ns); err != nil {
		return restoreEtcdSnapshot{}, err
	}
	*created = true
	pod, err := json.Marshal(restoreEtcdPodSpec(ns, nodes[0]))
	if err != nil {
		return restoreEtcdSnapshot{}, err
	}
	if _, err := c.kubectl(region, ctx, bytes.NewReader(pod), "-n", ns, "create", "-f", "-"); err != nil {
		return restoreEtcdSnapshot{}, err
	}
	if stopped, err := restoreWaitPod(ctx, c.kubectl, region, ns, restoreEtcdPod, "Ready", c.wait); err != nil {
		return restoreEtcdSnapshot{}, restoreWithLog(ctx, c.kubectl, region, ns, restoreEtcdPod, stopped, err)
	}
	logs, err := c.kubectl(region, ctx, nil, "-n", ns, "logs", restoreEtcdPod, "-c", "fetch")
	if err != nil {
		return restoreEtcdSnapshot{}, err
	}
	v := parseProbe(logs)
	folder, chosen := v.one("folder"), v.one("chosen")
	keys := restoreObjectKeys(v["object"])
	ev["folder"], ev["bucket"], ev["objects"], ev["snapshot"], ev["bytes"] = folder, v.one("bucket"), len(keys), chosen, v.one("bytes")
	place := restoreEtcdFolder.FindStringSubmatch(folder)
	if place == nil {
		return restoreEtcdSnapshot{}, fmt.Errorf("the k3s file names the folder %q, not etcd/<region>/<node> of decision record 0071 nor etcd/<region> from before it", folder)
	}
	folder = place[1]
	snap, ok := restoreNewestEtcd(folder, keys)
	if !ok {
		return restoreEtcdSnapshot{}, fmt.Errorf("the folder %s/ of the bucket holds no scheduled snapshot etcd-snapshot-<node>-<unix seconds>: nothing was measured", folder)
	}
	if chosen != snap.key {
		return restoreEtcdSnapshot{}, fmt.Errorf("the drill restored %q, but the newest scheduled snapshot of the listing is %q", chosen, snap.key)
	}
	if b, err := strconv.Atoi(v.one("bytes")); err != nil || b <= 0 {
		return restoreEtcdSnapshot{}, fmt.Errorf("the snapshot %q fetched %q bytes", chosen, v.one("bytes"))
	}
	age := c.now().Sub(snap.at)
	ev["snapshot_time"], ev["age_minutes"] = snap.at.UTC().Format(time.RFC3339), int(age.Minutes())
	if age >= restoreEtcdMaxAge {
		return restoreEtcdSnapshot{}, fmt.Errorf("the newest scheduled snapshot %q is %s old, 24 hours or more", chosen, age.Round(time.Minute))
	}
	return snap, nil
}

// compare lists the namespaces of the restored store and of the live region.
func (c restoreEtcdCheck) compare(ctx context.Context, region kube.Region, ns string, snap restoreEtcdSnapshot, ev Evidence) error {
	out, err := c.kubectl(region, ctx, nil, "-n", ns, "exec", restoreEtcdPod, "-c", "etcd", "--",
		"etcdctl", "--endpoints="+restoreEtcdClient, "get", "/registry/namespaces/", "--prefix", "--keys-only")
	if err != nil {
		return err
	}
	restored := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		if name, ok := strings.CutPrefix(strings.TrimSpace(line), "/registry/namespaces/"); ok && name != "" {
			restored[name] = true
		}
	}
	live, err := c.kubectl(region, ctx, nil, "get", "namespaces", "-o", "json")
	if err != nil {
		return err
	}
	var l kube.List
	if err := json.Unmarshal(live, &l); err != nil {
		return fmt.Errorf("the namespaces of region %s are not JSON: %v", region.ID, err)
	}
	required, missing := []string{}, []string{}
	for _, o := range l.Items {
		at, err := time.Parse(time.RFC3339, o.Str("metadata", "creationTimestamp"))
		if err != nil {
			return fmt.Errorf("namespace %s has no creation time: %v", o.Name(), err)
		}
		if at.Add(restoreEtcdMargin).Before(snap.at) {
			required = append(required, o.Name())
			if !restored[o.Name()] {
				missing = append(missing, o.Name())
			}
		}
	}
	sort.Strings(missing)
	ev["namespaces_restored"], ev["namespaces_required"], ev["missing"] = len(restored), len(required), missing
	if len(required) == 0 {
		return fmt.Errorf("region %s lists no namespace created more than a minute before the snapshot %q: nothing to compare", region.ID, snap.key)
	}
	if len(missing) > 0 {
		return fmt.Errorf("%d of the %d namespaces created before the snapshot %q are missing from the restored store: %s",
			len(missing), len(required), snap.key, strings.Join(missing, ", "))
	}
	return nil
}

// restoreObjectKeys returns the keys of the object=<last modified>,<key> words.
func restoreObjectKeys(objects []string) []string {
	keys := make([]string, 0, len(objects))
	for _, o := range objects {
		if _, key, ok := strings.Cut(o, ","); ok {
			keys = append(keys, key)
		}
	}
	return keys
}

// restoreNewestEtcd returns the scheduled snapshot of the region's folder with
// the largest time in its name, the first in keys among equals, as the fetch
// does. It lies in the folder of a server or directly in the region's.
func restoreNewestEtcd(folder string, keys []string) (restoreEtcdSnapshot, bool) {
	best, found := restoreEtcdSnapshot{}, false
	for _, key := range keys {
		base, ok := strings.CutPrefix(key, folder+"/")
		if !ok {
			continue
		}
		if server, name, below := strings.Cut(base, "/"); below && server != ".metadata" {
			base = name
		}
		m := restoreEtcdName.FindStringSubmatch(base)
		if m == nil {
			continue
		}
		sec, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			continue
		}
		if at := time.Unix(sec, 0); !found || at.After(best.at) {
			best, found = restoreEtcdSnapshot{key: key, at: at}, true
		}
	}
	return best, found
}

// restoreEtcdPodSpec is the drill Pod of FND-G16 on node.
func restoreEtcdPodSpec(ns, node string) map[string]any {
	work := map[string]any{"name": "work", "mountPath": "/work"}
	member := []string{"--name", "drill", "--initial-cluster", "drill=" + restoreEtcdPeer, "--initial-advertise-peer-urls", restoreEtcdPeer}
	restore := append([]string{"etcdutl", "snapshot", "restore", "/work/snapshot.db", "--data-dir", "/work/data"}, member...)
	serve := append([]string{"etcd", "--data-dir", "/work/data", "--listen-client-urls", restoreEtcdClient,
		"--advertise-client-urls", restoreEtcdClient, "--listen-peer-urls", restoreEtcdPeer}, member...)
	return map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": restoreEtcdPod, "namespace": ns, "labels": map[string]any{"app.kubernetes.io/name": "restore-drill"}},
		"spec": map[string]any{
			"nodeName": node, "restartPolicy": "Never", "terminationGracePeriodSeconds": 1,
			"automountServiceAccountToken": false, "enableServiceLinks": false,
			"tolerations":     []any{map[string]any{"operator": "Exists"}},
			"securityContext": map[string]any{"seccompProfile": map[string]any{"type": "RuntimeDefault"}},
			"initContainers": []any{
				map[string]any{"name": "fetch", "image": restoreCurlImage,
					"command": []string{"sh", "-c", restoreS3Lib + restoreEtcdFetch, "fetch", "/host/k3s", "/work"},
					// Root reads the file of mode 0600; no capability, nothing else writable.
					"securityContext": restoreSecurity(0),
					"resources":       restoreResources("50m", "32Mi", "256Mi"),
					"volumeMounts":    []any{map[string]any{"name": "k3s-config", "mountPath": "/host/k3s", "readOnly": true}, work}},
				map[string]any{"name": "restore", "image": restoreEtcdImage, "command": restore,
					"securityContext": restoreSecurity(65534), "resources": restoreResources("100m", "256Mi", "2Gi"),
					"volumeMounts": []any{work}},
			},
			"containers": []any{
				map[string]any{"name": "etcd", "image": restoreEtcdImage, "command": serve,
					"readinessProbe": map[string]any{"periodSeconds": 5, "timeoutSeconds": 5,
						"exec": map[string]any{"command": []string{"etcdctl", "--endpoints=" + restoreEtcdClient, "endpoint", "health"}}},
					"securityContext": restoreSecurity(65534), "resources": restoreResources("100m", "256Mi", "2Gi"),
					"volumeMounts": []any{work}},
			},
			"volumes": []any{
				map[string]any{"name": "k3s-config", "hostPath": map[string]any{"path": "/etc/rancher/k3s", "type": "Directory"}},
				map[string]any{"name": "work", "emptyDir": map[string]any{"sizeLimit": "8Gi"}},
			},
		},
	}
}

// restoreSecurity is the securityContext of a drill container that runs as uid.
func restoreSecurity(uid int) map[string]any {
	return map[string]any{"runAsUser": uid, "runAsGroup": uid, "runAsNonRoot": uid != 0, "allowPrivilegeEscalation": false,
		"readOnlyRootFilesystem": true, "capabilities": map[string]any{"drop": []string{"ALL"}}}
}

// restoreResources are the requests and the memory limit of a drill container.
func restoreResources(cpu, memory, limit string) map[string]any {
	return map[string]any{"requests": map[string]any{"cpu": cpu, "memory": memory}, "limits": map[string]any{"memory": limit}}
}

// restoreNamespace is the name of a scratch namespace: <prefix>-<run id>.
func restoreNamespace(prefix string) string {
	return prefix + "-" + strings.ToLower(NewRunID(time.Now()))
}

// restoreWaitPod waits until Pod name of ns is Ready (want "Ready") or has
// finished (want "Succeeded"). It stops at once when a container ended with
// an exit code other than 0 or the Pod failed, and then returns the name of
// that container, or "" when no container ended so.
func restoreWaitPod(ctx context.Context, kubectl kubectlFunc, region kube.Region, ns, name, want string, w restoreWaits) (string, error) {
	stopped, failed := "", false
	last, err := poll(ctx, w.ready, w.every, func() (bool, string, error) {
		out, err := kubectl(region, ctx, nil, "-n", ns, "get", "pod", name, "-o", "json")
		if err != nil {
			return false, "", err
		}
		var p kube.Object
		if err := json.Unmarshal(out, &p); err != nil {
			return false, "", fmt.Errorf("pod %s is not JSON: %v", name, err)
		}
		phase := p.Str("status", "phase")
		detail := "phase " + phase
		for _, list := range []string{"initContainerStatuses", "containerStatuses"} {
			for _, s := range p.Objects("status", list) {
				if t, ok := s.Get("state", "terminated").(map[string]any); ok {
					code := kube.Object(t).Int("exitCode")
					detail += fmt.Sprintf("; %s ended with exit code %d", s.Str("name"), code)
					if code != 0 && stopped == "" {
						stopped = s.Str("name")
					}
				} else if reason := s.Str("state", "waiting", "reason"); reason != "" {
					detail += "; " + s.Str("name") + " waits: " + reason
				}
			}
		}
		if stopped != "" || phase == "Failed" {
			failed = true
			return true, detail, nil
		}
		if want == "Succeeded" {
			return phase == "Succeeded", detail, nil
		}
		ready, _, _, _ := p.Condition("Ready")
		return ready == "True", detail, nil
	})
	if err == nil && failed {
		err = fmt.Errorf("pod %s stopped: %s", name, last)
	}
	return stopped, err
}

// restoreWithLog adds the last lines of the log of container to err.
func restoreWithLog(ctx context.Context, kubectl kubectlFunc, region kube.Region, ns, pod, container string, err error) error {
	if container == "" {
		return err
	}
	out, lerr := kubectl(region, ctx, nil, "-n", ns, "logs", pod, "-c", container, "--tail=20")
	if lerr != nil {
		return fmt.Errorf("%w; the log of %s cannot be read: %v", err, container, lerr)
	}
	return fmt.Errorf("%w; the log of %s ends: %s", err, container, strings.Join(strings.Fields(string(out)), " "))
}

// restoreDeleteStep records the step that deletes the scratch namespace ns and
// waits until it is gone: no object of a drill is left for the checks after it
// (SEC-G11 counts the Secrets of every platform namespace).
func restoreDeleteStep(ctx context.Context, kubectl kubectlFunc, rec StepRecorder, id string, n int, region kube.Region, ns string, gone time.Duration) {
	checkStep(rec, id, n, "the namespace "+ns+" of region "+region.ID+" is deleted", func(ev Evidence) error {
		ev["namespace"] = ns
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), gone+time.Minute)
		defer cancel()
		_, err := kubectl(region, cleanup, nil, "delete", "namespace", ns, "--ignore-not-found", "--timeout="+gone.String())
		return err
	})
}
