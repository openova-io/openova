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

// Check FND-G18, the Git restore drill of decision record 0036 (B1 Git row,
// B4 and B5). The CronJob <release>-git-bundle of bp-gitea (namespace gitea,
// label catalyst.openova.io/component=git-bundle, FND-184) runs in the region
// whose Git server takes the writes. It writes every repository as
// `git bundle create --all` to git/<owner>/<repository>/<head>.bundle of the
// bucket, where <head> is the commit of the default branch when the bundle was
// made. The check records:
//
//  1. that CronJob in the first region (primary first) that has one, with the
//     image, the bucket (BUCKET), the endpoint (ENDPOINT) and the Secret of
//     its volume object-storage. The step fails when no region has one, or
//     when one of these is missing;
//  2. a namespace fnd-g18-<run> with a copy of the keys s3-access-key,
//     s3-secret-key and s3-region of that Secret, and one Pod with the
//     CronJob's image. The Pod lists git/ of the bucket page after page,
//     prints every bundle it listed, takes the newest by last-modified time,
//     checks it with `git bundle verify` inside an empty bare repository
//     (git verifies no bundle outside a repository), clones it into an empty scratch
//     repository (`git clone --mirror`), prints the head of that repository,
//     and deletes the scratch repository. The step fails when the Pod does not
//     finish within 15 minutes or fails, when the bundle it took is not the
//     newest of the printed listing (the check picks it again), when its name
//     is not git/<owner>/<repository>/<commit>.bundle, when the head of the
//     restored repository differs from the commit in that name, or when the
//     scratch repository was not deleted;
//  3. the deletion of the namespace, waited for.
const restoreGitID = "FND-G18"

const (
	restoreGitPod       = "git-drill"
	restoreGitLabel     = "catalyst.openova.io/component=git-bundle"
	restoreGitNamespace = "gitea"
)

// restoreGitKey is the name of a bundle; the group is the commit of the head.
var restoreGitKey = regexp.MustCompile(`^git/[^/]+/[^/]+/([0-9a-f]{40}|[0-9a-f]{64})\.bundle$`)

// restoreGitScript runs in the drill Pod as
// sh -c SCRIPT drill <key folder> <work folder>, with ENDPOINT and BUCKET in
// its environment. It prints name=value words and error=<reason> when it stops.
const restoreGitScript = `
store=$1 work=$2
endpoint=$ENDPOINT bucket=$BUCKET region=$(cat "$store/s3-region")
creds() { printf 'user = "%s:%s"\n' "$(cat "$store/s3-access-key")" "$(cat "$store/s3-secret-key")"; }
list git/ > "$work/objects" || { echo error=list-failed; exit 1; }
grep -E '^object=[^,]*,git/[^/]+/[^/]+/([0-9a-f]{40}|[0-9a-f]{64})\.bundle$' "$work/objects" > "$work/bundles"
cat "$work/bundles"
# The newest bundle: the largest last-modified time, the largest key among equals.
chosen=$(sed 's/^object=//' "$work/bundles" | sort | tail -n 1 | cut -d, -f2)
[ -n "$chosen" ] || { echo error=no-bundle; exit 1; }
echo "chosen=$chosen"
s3get "$chosen" "$work/b.bundle" || { echo error=download-failed; exit 1; }
echo "bytes=$(wc -c < "$work/b.bundle" | tr -d ' ')"
# git verifies a bundle only inside a repository; the Pod's folder is none.
git init -q --bare "$work/empty.git" > /dev/null 2>&1 &&
	git -C "$work/empty.git" bundle verify -q "$work/b.bundle" > /dev/null 2>&1 || { echo error=bundle-verify-failed; exit 1; }
echo "bundle_head=$(git bundle list-heads "$work/b.bundle" HEAD | cut -d' ' -f1)"
git clone -q --mirror "$work/b.bundle" "$work/scratch.git" || { echo error=clone-failed; exit 1; }
echo "restored_head=$(git -C "$work/scratch.git" rev-parse -q --verify HEAD)" \
	"commits=$(git -C "$work/scratch.git" rev-list --count HEAD 2> /dev/null)"
rm -rf "$work/scratch.git" "$work/empty.git" "$work/b.bundle"
[ -e "$work/scratch.git" ] || [ -e "$work/empty.git" ] || echo scratch=deleted
`

type restoreGitCheck struct {
	kubectl kubectlFunc
	wait    restoreWaits
}

func init() {
	RegisterCheck(restoreGitCheck{kubectl: kube.Region.Run,
		wait: restoreWaits{ready: 15 * time.Minute, every: 5 * time.Second, gone: 10 * time.Minute}})
}

func (restoreGitCheck) ID() string { return restoreGitID }

// restoreGitWriter is what the drill reads from the bundle CronJob.
type restoreGitWriter struct {
	region                           kube.Region
	cronJob, image, bucket, endpoint string
	secret                           string
}

func (c restoreGitCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	var w restoreGitWriter
	if !checkStep(rec, restoreGitID, 1, "a region runs the Git bundle CronJob and it names its image, bucket, endpoint and key Secret",
		func(ev Evidence) error {
			var err error
			w, err = c.writer(ctx, cc.Regions, ev)
			return err
		}) {
		return nil
	}
	ns, created := restoreNamespace("fnd-g18"), false
	checkStep(rec, restoreGitID, 2, "the newest bundle of the bucket clones into an empty scratch repository in namespace "+ns+
		" whose head is the commit in the bundle's name", func(ev Evidence) error {
		return c.restore(ctx, w, ns, &created, ev)
	})
	if created {
		restoreDeleteStep(ctx, c.kubectl, rec, restoreGitID, 3, w.region, ns, c.wait.gone)
	}
	return nil
}

// writer reads the bundle CronJob of the first region that has one.
func (c restoreGitCheck) writer(ctx context.Context, regions []kube.Region, ev Evidence) (restoreGitWriter, error) {
	w := restoreGitWriter{}
	var job kube.Object
	for _, region := range regions {
		list, err := restoreList(ctx, c.kubectl, region, "-n", restoreGitNamespace, "get", "cronjobs", "-l", restoreGitLabel, "-o", "json")
		if err != nil {
			return w, err
		}
		if len(list) > 0 {
			sort.Slice(list, func(i, j int) bool { return list[i].Name() < list[j].Name() })
			w.region, job = region, list[0]
			break
		}
	}
	if job == nil {
		return w, fmt.Errorf("no region holds a CronJob labelled %s in namespace %s: no repository is bundled, nothing was measured", restoreGitLabel, restoreGitNamespace)
	}
	w.cronJob = job.Name()
	pod := kube.Object{}
	if p, ok := job.Get("spec", "jobTemplate", "spec", "template", "spec").(map[string]any); ok {
		pod = kube.Object(p)
	}
	if containers := pod.Objects("containers"); len(containers) > 0 {
		w.image = containers[0].Str("image")
		for _, e := range containers[0].Objects("env") {
			switch e.Str("name") {
			case "BUCKET":
				w.bucket = e.Str("value")
			case "ENDPOINT":
				w.endpoint = e.Str("value")
			}
		}
	}
	for _, v := range pod.Objects("volumes") {
		if v.Str("name") == "object-storage" {
			w.secret = v.Str("secret", "secretName")
		}
	}
	ev["region"], ev["cronjob"], ev["image"], ev["bucket"], ev["endpoint"], ev["secret"] = w.region.ID, w.cronJob, w.image, w.bucket, w.endpoint, w.secret
	missing := []string{}
	for name, v := range map[string]string{"an image": w.image, "BUCKET": w.bucket, "ENDPOINT": w.endpoint, "the Secret of the volume object-storage": w.secret} {
		if v == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return w, fmt.Errorf("the CronJob %s/%s names no %s", restoreGitNamespace, w.cronJob, strings.Join(missing, ", no "))
	}
	return w, nil
}

// restore runs the drill Pod and judges what it printed.
func (c restoreGitCheck) restore(ctx context.Context, w restoreGitWriter, ns string, created *bool, ev Evidence) error {
	ev["namespace"] = ns
	if _, err := c.kubectl(w.region, ctx, nil, "create", "namespace", ns); err != nil {
		return err
	}
	*created = true
	keys := []restoreKey{}
	for _, k := range []string{"s3-access-key", "s3-secret-key", "s3-region"} {
		keys = append(keys, restoreKey{secret: w.secret, key: k, as: k})
	}
	if err := restoreCopySecret(ctx, c.kubectl, w.region, restoreGitNamespace, keys, ns, restoreBucketSecret); err != nil {
		return err
	}
	pod, err := json.Marshal(restoreGitPodSpec(ns, w))
	if err != nil {
		return err
	}
	if _, err := c.kubectl(w.region, ctx, bytes.NewReader(pod), "-n", ns, "create", "-f", "-"); err != nil {
		return err
	}
	_, werr := restoreWaitPod(ctx, c.kubectl, w.region, ns, restoreGitPod, "Succeeded", c.wait)
	logs, err := c.kubectl(w.region, ctx, nil, "-n", ns, "logs", restoreGitPod, "-c", "drill")
	if err != nil {
		return errors.Join(werr, err)
	}
	v := parseProbe(logs)
	chosen, head := v.one("chosen"), v.one("restored_head")
	keysListed := restoreObjectKeys(v["object"])
	ev["bundles"], ev["bundle"], ev["bytes"], ev["bundle_head"], ev["restored_head"], ev["commits"] =
		len(keysListed), chosen, v.one("bytes"), v.one("bundle_head"), head, v.one("commits")
	if werr != nil {
		if e := v.one("error"); e != "" {
			return fmt.Errorf("the drill stopped with error=%s: %w", e, werr)
		}
		return werr
	}
	newest, ok := restoreNewestGit(v["object"])
	if !ok {
		return errors.New("the bucket holds no bundle git/<owner>/<repository>/<commit>.bundle: nothing was measured")
	}
	if chosen != newest {
		return fmt.Errorf("the drill restored %q, but the newest bundle of the listing is %q", chosen, newest)
	}
	m := restoreGitKey.FindStringSubmatch(chosen)
	if m == nil {
		return fmt.Errorf("the bundle %q is not named git/<owner>/<repository>/<commit>.bundle", chosen)
	}
	ev["commit"] = m[1]
	if head != m[1] {
		return fmt.Errorf("the scratch repository restored from %q has the head %q, not the commit %s of its name", chosen, head, m[1])
	}
	if n, err := strconv.Atoi(v.one("commits")); err != nil || n < 1 {
		return fmt.Errorf("the scratch repository restored from %q holds %q commits on its head", chosen, v.one("commits"))
	}
	if v.one("scratch") != "deleted" {
		return fmt.Errorf("the drill did not delete the scratch repository restored from %q", chosen)
	}
	return nil
}

// restoreNewestGit returns the key of the newest bundle of the
// object=<last modified>,<key> words: the largest last-modified time, the
// largest key among equals, as the drill takes it.
func restoreNewestGit(objects []string) (string, bool) {
	best, found := "", false
	for _, o := range objects {
		_, key, ok := strings.Cut(o, ",")
		if !ok || !restoreGitKey.MatchString(key) {
			continue
		}
		if !found || o > best {
			best, found = o, true
		}
	}
	_, key, _ := strings.Cut(best, ",")
	return key, found
}

// restoreGitPodSpec is the drill Pod of FND-G18, with the image of the bundle
// CronJob and the user it runs as.
func restoreGitPodSpec(ns string, w restoreGitWriter) map[string]any {
	security := restoreSecurity(1000)
	return map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": restoreGitPod, "namespace": ns, "labels": map[string]any{"app.kubernetes.io/name": "restore-drill"}},
		"spec": map[string]any{
			"restartPolicy": "Never", "terminationGracePeriodSeconds": 1,
			"automountServiceAccountToken": false, "enableServiceLinks": false,
			"securityContext": map[string]any{"seccompProfile": map[string]any{"type": "RuntimeDefault"}},
			"containers": []any{
				map[string]any{"name": "drill", "image": w.image,
					"command": []string{"sh", "-c", restoreS3Lib + restoreGitScript, "drill", "/etc/object-storage", "/tmp"},
					"env": []any{
						map[string]any{"name": "ENDPOINT", "value": w.endpoint}, map[string]any{"name": "BUCKET", "value": w.bucket},
						map[string]any{"name": "HOME", "value": "/tmp"}, map[string]any{"name": "GIT_TERMINAL_PROMPT", "value": "0"},
					},
					"securityContext": security, "resources": restoreResources("50m", "64Mi", "1Gi"),
					"volumeMounts": []any{
						map[string]any{"name": "bucket", "mountPath": "/etc/object-storage", "readOnly": true},
						map[string]any{"name": "tmp", "mountPath": "/tmp"},
					}},
			},
			"volumes": []any{
				map[string]any{"name": "bucket", "secret": map[string]any{"secretName": restoreBucketSecret}},
				map[string]any{"name": "tmp", "emptyDir": map[string]any{"sizeLimit": "4Gi"}},
			},
		},
	}
}
