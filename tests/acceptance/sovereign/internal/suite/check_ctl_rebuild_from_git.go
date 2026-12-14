package suite

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check CTL-G08 — Git survives the cluster (the rebuild-from-Git drill of
// decision record 0036, over the Git write path of decision record 0021).
// The locked kinds are the resources every intent-lock binding matches (label
// catalyst.openova.io/intent-lock-stage, whatever its action): every write of
// them goes through Git, so the repositories alone must give them back. The
// Git bundle CronJob (FND-184) writes every repository of the Git server as
// git/<owner>/<repository>/<head>.bundle of the bucket. All of the check runs
// in the region whose Git server takes the writes (the region of that
// CronJob). The check records:
//
//  1. the CronJob and its bucket as FND-G18 reads them, the host of the Git
//     server its bundles come from (its GITEA_URL), the locked kinds, and
//     every live object of them. A binding without resource rules locks the
//     rules of its policy's matchConstraints; a binding whose kinds cannot be
//     read that way is a difference. Each object is traced to its origin: a
//     Kustomization (labels kustomize.toolkit.fluxcd.io/name and /namespace)
//     that applies from a GitRepository is the Git origin; one that applies
//     from an OCIRepository is the release catalogue, which an install writes
//     again (counted, not compared), as are the root Kustomization of that
//     catalogue and its OCIRepository; objects of a Helm release and objects a
//     controller owns are counted and not compared, but only when the release
//     or owner exists: the HelmRelease of labels helm.toolkit.fluxcd.io/name
//     and /namespace, the release Secret (owner=helm) of annotations
//     meta.helm.sh/release-name and /release-namespace whose newest record
//     (label version) is not uninstalled, or the owner the controller
//     reference names, with its uid. The namespaces Kubernetes makes itself
//     (rebuildClusterMade) are cluster-made, counted and not compared. Any
//     other object is unlabelled: step 3 compares it when a Kustomization from
//     Git rebuilds it, and reports it as without a Git origin otherwise. For
//     each Kustomization from Git the step reads the repository and revision
//     of its GitRepository, which must name the Git server of the bundles,
//     its path, the identity it applies as and the variables of its postBuild.
//     The step fails when no region has the CronJob, when the CronJob names no
//     GITEA_URL, when no binding exists or one matches every resource (*),
//     when no locked kind is served, or when a read fails;
//  2. a namespace ctl-g08-<run> with a copy of the bucket keys and one Pod of
//     two containers on one scratch volume. The init container restore runs
//     the CronJob's image (git, no kustomize) with the keys: it lists git/ of
//     the bucket, restores the newest bundle of every repository
//     (`git bundle verify`, then `git clone --mirror`) into a scratch store,
//     the fresh Git server of the drill, resolves the revision of every
//     Kustomization from Git in it, prints each plain manifest under its path
//     that names a locked kind, writes the tree of the revision out for every
//     path that holds a kustomization file, and deletes the store. An init
//     container, because Kubernetes starts the build only once the restore
//     ended with 0, and a failed restore fails the Pod. The container build
//     runs rebuildBuildImage, which the bootstrap kit pins and mirrors for its
//     own Jobs, without the keys and without network: it builds each of those
//     folders with `kubectl kustomize`, prints the objects of the locked kinds
//     the build gives, or the build's message, and deletes the trees. The step
//     fails when the Pod does not finish within 30 minutes or fails, when no
//     repository was restored, when its log lost lines, or when the store or
//     the trees were not deleted;
//  3. the rebuild: every manifest is substituted as postBuild does, read into
//     objects (`create --dry-run=client`), and each object of a locked kind is
//     created as <name>-rebuilt with a server-side dry run as the identity of
//     its Kustomization, so the API server defaults it as it defaulted the live
//     one. The step fails on any difference: a live object without a Git
//     origin, a binding whose kinds cannot be determined, a broken bundle, a
//     repository or revision missing from the bundles, a revision other than
//     the one the Kustomization applied (main@sha1:<sha>, main/<sha> and <sha>
//     name the same commit), a folder kustomize does not build, a
//     Kustomization the drill cannot rebuild exactly (patches, images,
//     components, a name prefix or suffix, commonMetadata, decryption,
//     kubeConfig, a Secret for postBuild, an include of its GitRepository, a
//     GitRepository on another Git server), ignore rules the drill cannot
//     apply, ignore rules that remove the kustomization file of the path, a
//     manifest that cannot be read or
//     created, an object in two Kustomizations, a live object that Git lacks
//     ("live, but not in the restored Git"), an object only in Git ("only in
//     Git, the live region lacks it"), or an object whose digest differs ("the
//     object rebuilt from Git differs from the live one"). The digest covers
//     every top-level field but apiVersion, kind, metadata and status; of
//     spec.crossplane it keeps the keys the Git object states, since
//     Crossplane writes the others. It also fails when nothing was compared,
//     or when the snapshot digest of the live objects differs from that of the
//     rebuilt ones;
//  4. the deletion of the namespace, waited for.
//
// The build follows the kustomize-controller of Flux. A path whose folder
// holds a kustomization file is that file's build; otherwise each outermost
// folder below it that holds one is built, and the other manifests are read
// one by one, as the controller's generated kustomization lists them. The
// build of a folder replaces the files under it. Flux builds with the whole
// repository as the root (no load restrictor inside it, nothing outside it):
// the drill builds with the default restrictor first and, when kustomize
// refuses a file outside the folder, builds again without the restrictor.
// No build of a tree runs when a kustomization file of the tree names a path
// outside it (a relative path that climbs above it, an absolute path that
// exists), and symbolic links are removed from the tree, as the source
// artifact of Flux holds none. A remote base, a Git reference and a
// helmCharts generator make the build fail (no network, no --enable-helm),
// and the failure is a difference naming the folder and the build's
// message. Of clusters/_template on 15 December, 36 folders hold a
// kustomization file. 29 build with the default restrictor. These 6 read
// files outside their own folder, all inside the repository, and build
// without it:
//
//   - providers/hetzner, providers/huawei, providers/local/kit,
//     providers/huawei/cluster-classes/cce-standard-vpc and
//     providers/huawei/kit-profiles/cce-standard-vpc (the shared files of
//     ../_shared and of the kit);
//   - sovereign-object (../../../products/catalyst/chart/crds/sovereign.yaml).
//
// One folder fails both ways: bootstrap-kit-crs, whose generated
// kustomization.yaml has a null resources list ("kustomization.yaml is
// empty").
const rebuildID = "CTL-G08"

const (
	rebuildPod        = "rebuild-drill"
	rebuildStageLabel = "catalyst.openova.io/intent-lock-stage"
	rebuildKsName     = "kustomize.toolkit.fluxcd.io/name"
	rebuildKsNS       = "kustomize.toolkit.fluxcd.io/namespace"
	rebuildMaxShown   = 50
)

// rebuildScript runs in the init container restore as
// sh -c SCRIPT drill <key folder> <work folder>, with ENDPOINT, BUCKET, WANT
// (lines <kustomization>|<owner>/<repository>|<ref kind>|<ref>|<path>|<the
// spec.ignore of its GitRepository, base64>), KINDS (an extended regular
// expression of the kind: lines of the locked kinds, quoted or not),
// IGNORE_VCS and IGNORE_DEFAULT (rebuildIgnoreVCS, rebuildIgnoreDefault) in
// its environment. It prints name=value words and
// error=<reason> when it stops, and leaves <work folder>/builds, the lines
// <kustomization>|<tree>|<folder> the container build reads.
const rebuildScript = `
store=$1 work=$2
: > "$work/builds"
endpoint=$ENDPOINT bucket=$BUCKET region=$(cat "$store/s3-region")
creds() { printf 'user = "%s:%s"\n' "$(cat "$store/s3-access-key")" "$(cat "$store/s3-secret-key")"; }
list git/ > "$work/objects" || { echo error=list-failed; exit 1; }
# The newest bundle of every repository: the largest last-modified time, the
# largest key among equals.
grep -E '^object=[^,]*,git/[^/]+/[^/]+/([0-9a-f]{40}|[0-9a-f]{64})\.bundle$' "$work/objects" | sed 's/^object=//' | sort |
	awk -F, '{ split($2, p, "/"); last[p[2] "/" p[3]] = $2 } END { for (r in last) print r, last[r] }' | sort > "$work/newest"
[ -s "$work/newest" ] || { echo error=no-bundle; exit 1; }
mkdir -p "$work/store" "$work/none"
# rule turns the lines of an ignore file of folder d (/<folder>/) into Git
# exclude patterns of the repository's root, as Flux reads them: no comment, no
# blank line, a leading ! kept, trailing spaces dropped; a pattern with a slash
# is anchored at d, one without matches a name at any depth below d.
rule='/^#/ || !NF { next }
{ sub(/ +$/, ""); s = sub(/^!/, "") ? "!" : ""; q = $0; sub(/\/$/, "", q)
if (index(q, "/")) { sub(/^\//, ""); $0 = d $0 } else if (d != "/") $0 = d "**/" $0
print s $0 }'
while read -r repo key; do
	echo "bundle=$repo,$key"
	s3get "$key" "$work/b.bundle" || { echo error=download-failed; exit 1; }
	rm -rf "$work/empty.git"
	if git init -q --bare "$work/empty.git" > /dev/null 2>&1 &&
		git -C "$work/empty.git" bundle verify -q "$work/b.bundle" > /dev/null 2>&1 &&
		git clone -q --mirror "$work/b.bundle" "$work/store/$repo.git" > /dev/null 2>&1; then
		echo "repo=$repo,$(git -C "$work/store/$repo.git" rev-parse -q --verify HEAD)"
	else
		echo "broken=$repo"
	fi
done < "$work/newest"
echo "repos=$(wc -l < "$work/newest" | tr -d ' ')"
printf '%s\n' "$WANT" > "$work/want"
while IFS='|' read -r ks repo kind ref path ign; do
	[ -n "$ks" ] || continue
	dir="$work/store/$repo.git"
	[ -d "$dir" ] || { echo "missing=$ks,repository"; continue; }
	case $kind in
	branch) spec="refs/heads/$ref" ;;
	tag) spec="refs/tags/$ref" ;;
	*) spec=$ref ;;
	esac
	rev=$(git -C "$dir" rev-parse -q --verify "$spec^{commit}" 2> /dev/null) || { echo "missing=$ks,revision"; continue; }
	echo "rev=$ks,$rev"
	# The files of the revision ($t.all), and those the ignore rules of the
	# GitRepository leave ($t.kept), once per repository, revision and rules.
	t="$work/src/$repo/$rev-$(printf '%s' "$ign" | git --git-dir="$dir" hash-object --stdin)" && mkdir -p "$work/src/$repo" &&
		GIT_INDEX_FILE="$t.index" git --git-dir="$dir" read-tree "$rev" 2> /dev/null &&
		GIT_INDEX_FILE="$t.index" git --git-dir="$dir" --work-tree="$work/none" -c core.quotePath=false ls-files > "$t.all" 2> /dev/null || { echo "unread=$ks"; echo "files=$ks,0"; continue; }
	if ! (
		export GIT_INDEX_FILE="$t.index"
		# The rules as Flux orders them: each .sourceignore, the outer first,
		# then spec.ignore; before them the version-control names, and Flux's
		# default exclusions when there is no rule.
		awk -F/ '$NF == ".sourceignore" { print NF "\t" $0 }' "$t.all" | sort -n | cut -f 2- > "$t.si"
		while IFS= read -r f; do
			git -C "$dir" cat-file blob "$rev:$f" > "$t.blob" && awk -v d="/${f%.sourceignore}" "$rule" "$t.blob" || exit 1
		done < "$t.si" > "$t.rules"
		printf '%s' "$ign" | base64 -d > "$t.blob" && awk -v d=/ "$rule" "$t.blob" >> "$t.rules" || exit 1
		{ printf '%s\n' "$IGNORE_VCS"; [ -s "$t.rules" ] || printf '%s\n' "$IGNORE_DEFAULT"; cat "$t.rules"; } > "$t.order"
		# Each rule alone, as one --exclude= argument (never an option or shell text); the last match wins.
		while IFS= read -r r; do
			[ -n "$r" ] || continue
			git --git-dir="$dir" --work-tree="$work/none" -c core.quotePath=false ls-files -c -i --exclude="${r#!}" > "$t.m" || exit 1
			case $r in
			'!'*) sed 's/^/-/' "$t.m" ;;
			*) sed 's/^/+/' "$t.m" ;;
			esac
		done < "$t.order" > "$t.signed"
		awk '{ x[substr($0, 2)] = substr($0, 1, 1) } END { for (f in x) if (x[f] == "+") print f }' "$t.signed" > "$t.ign" &&
			awk 'FILENAME == ARGV[1] { x[$0]; next } !($0 in x)' "$t.ign" "$t.all" > "$t.kept"
	); then
		echo "ignorefail=$ks"
		echo "files=$ks,0"
		continue
	fi
	echo "ignored=$ks,$(wc -l < "$t.rules" | tr -d ' '),$(wc -l < "$t.ign" | tr -d ' '),$(wc -l < "$t.all" | tr -d ' ')"
	awk -v p="$path/" 'p != "/" { if (index($0, p) != 1) next; $0 = substr($0, length(p) + 1) }
		/^(kustomization\.ya?ml|Kustomization)$/ { f = 1 } END { exit !f }' "$t.ign" && echo "ignoredk=$ks"
	awk -v p="$path/" 'p == "/" || index($0, p) == 1' "$t.kept" > "$work/under"
	# The outermost folders (/<folder>/) that hold a kustomization file, and
	# the files outside them.
	grep -E '(^|/)(kustomization\.ya?ml|Kustomization)$' "$work/under" | sed -e 's,[^/]*$,,' -e 's,^,/,' | LC_ALL=C sort -u |
		awk 'NR == 1 || index($0, k) != 1 { k = $0; print }' > "$work/kdirs"
	awk 'FILENAME == ARGV[1] { k[$0]; next } { s = 0; for (d in k) if (index("/" $0, d) == 1) s = 1; if (!s) print }' "$work/kdirs" "$work/under" > "$work/plain"
	n=0
	while IFS= read -r f; do
		case $f in
		*.yaml | *.yml) ;;
		*) continue ;;
		esac
		git -C "$dir" cat-file blob "$rev:$f" > "$work/blob" 2> /dev/null || { echo "unread=$ks"; continue; }
		grep -q -E "$KINDS" "$work/blob" || continue
		echo "file=$ks,$(printf '%s' "$f" | base64 | tr -d '\n'),$(base64 < "$work/blob" | tr -d '\n')"
		n=$((n + 1))
	done < "$work/plain"
	echo "files=$ks,$n"
	[ -s "$work/kdirs" ] || continue
	# The files the rules leave, written out without symbolic links.
	if [ ! -d "$t" ]; then
		mkdir -p "$t" && GIT_INDEX_FILE="$t.index" git --git-dir="$dir" --work-tree="$t" checkout-index -f --stdin < "$t.kept" 2> /dev/null &&
			find "$t" -type l -exec rm -f {} + || { rm -rf "$t"; echo "unread=$ks"; continue; }
	fi
	while IFS= read -r k; do
		k=${k#/} && k=${k%/}
		echo "build=$ks,$(printf '%s' "$k" | base64 | tr -d '\n')"
		echo "$ks|$t|$k" >> "$work/builds"
	done < "$work/kdirs"
done < "$work/want"
rm -rf "$work/store" "$work/none" "$work/empty.git" "$work/b.bundle" "$work/blob"
[ -e "$work/store" ] || echo scratch=deleted
`

// rebuildIgnoreVCS and rebuildIgnoreDefault are the exclusions the
// source-controller of Flux adds to the rules of a GitRepository
// (fluxcd/pkg sourceignore: VCSPatterns, DefaultPatterns). The first always
// comes before the rules; the second only when there is no rule at all, a
// .sourceignore or spec.ignore dropping it. Of the defaults, the YAML names
// (.sops.yaml, cloudbuild.yaml and the like) and the folders .github and
// .circleci change a build, as a generated kustomization would read them;
// the images and archives change one only for a generator that names them.
const (
	rebuildIgnoreVCS     = ".git/\n.gitignore\n.gitmodules\n.gitattributes"
	rebuildIgnoreDefault = "*.jpg\n*.jpeg\n*.gif\n*.png\n*.wmv\n*.flv\n*.tar.gz\n*.zip\n" +
		".github/\n.circleci/\n.travis.yml\n.gitlab-ci.yml\nappveyor.yml\n.drone.yml\ncloudbuild.yaml\ncodeship-services.yml\ncodeship-steps.yml\n" +
		"**/.goreleaser.yml\n**/.sops.yaml\n**/.flux.yaml"
)

// rebuildBuildImage is the image of the container build: kubectl 1.31, so
// kustomize v5.4.2, with sh, awk, find and base64. The bootstrap kit pins and
// mirrors it for its own Jobs: platform/flux/chart/values.yaml (the Flux
// chart's job image), clusters/_template/bootstrap-kit/04b-bp-kured.yaml and
// clusters/_template/bootstrap-secrets/seed/job.yaml.
// TestRebuildBuildImage_IsTheKitsJobImage holds the three in step.
const rebuildBuildImage = "harbor.openova.io/proxy-dockerhub/alpine/k8s:1.31.4"

// rebuildBuild runs in the container build as sh -c SCRIPT build <work
// folder>, with KIND_NAMES (the locked kinds, an alternation) in its
// environment and no network (rebuildBuildEnv). For each line of
// <work folder>/builds it prints built=<kustomization>,<folder>,<objects> with
// the documents of the build whose kind is locked, or
// buildfail=<kustomization>,<folder>,<message>, every value but the first
// base64; then it deletes the trees.
const rebuildBuild = `
work=$1
[ -f "$work/builds" ] || { echo error=no-builds; exit 1; }
# esc prints every path a kustomization file of tree $1 names outside it: a
# relative path that climbs above the tree, an absolute path that exists.
esc() {
	find "$1" -type f \( -name kustomization.yaml -o -name kustomization.yml -o -name Kustomization \) -exec awk -v root="$1" '
		{ f = substr(FILENAME, length(root) + 2); d = gsub("/", "/", f); line = $0
		while (match(line, "[A-Za-z0-9_./~+@%-]+")) {
			t = substr(line, RSTART, RLENGTH); line = substr(line, RSTART + RLENGTH)
			if (t ~ "^/[^/]" && system("test -e " t) == 0) { print f ": " t; continue }
			if (t !~ "(^|/)[.][.](/|$)") continue
			n = split(t, s, "/"); x = d
			for (i = 1; i <= n && x >= 0; i++) if (s[i] == "..") x--; else if (s[i] != "" && s[i] != ".") x++
			if (x < 0) print f ": " t } }' {} +
}
while IFS='|' read -r ks root dir; do
	[ -n "$ks" ] || continue
	[ -f "$root.esc" ] || esc "$root" > "$root.esc"
	ok=0
	if [ -s "$root.esc" ]; then
		{ echo "a kustomization file of the restored tree names a path outside the repository:"; head -n 5 "$root.esc"; } > "$work/err"
	elif kubectl kustomize "$root/$dir" < /dev/null > "$work/out" 2> "$work/err"; then
		ok=1
	elif grep -q 'is not in or below' "$work/err" &&
		kubectl kustomize --load-restrictor LoadRestrictionsNone "$root/$dir" < /dev/null > "$work/out" 2> "$work/err"; then
		ok=1
	fi
	k=$(printf '%s' "$dir" | base64 | tr -d '\n')
	if [ $ok = 1 ]; then
		echo "built=$ks,$k,$(awk -v k="^($KIND_NAMES)\$" '
			function flush() { if (keep) printf "%s", doc; doc = ""; keep = 0 }
			/^---/ { flush() }
			{ doc = doc $0 "\n" }
			/^kind:/ { v = $0; sub(/^kind:[ \t]*/, "", v); sub(/[ \t]*$/, "", v); if (v ~ k) keep = 1 }
			END { flush() }' "$work/out" | base64 | tr -d '\n')"
	else
		echo "buildfail=$ks,$k,$(awk -v r="$root/" '{ while ((i = index($0, r)) > 0) $0 = substr($0, 1, i - 1) substr($0, i + length(r)); print }' "$work/err" | head -n 20 | base64 | tr -d '\n')"
	fi
done < "$work/builds"
rm -rf "$work/src" "$work/builds" "$work/out" "$work/err"
[ -e "$work/src" ] || echo trees=deleted
`

// rebuildBuildEnv is the environment of the container build: the locked
// kinds, and no way out. Every HTTP request goes to a closed local port and
// git may use no transport but file, so a remote base fails.
func rebuildBuildEnv(names []string) []any {
	env := []any{map[string]any{"name": "KIND_NAMES", "value": strings.Join(names, "|")}}
	for _, kv := range [][2]string{{"HOME", "/tmp"}, {"HTTP_PROXY", "http://127.0.0.1:9"}, {"HTTPS_PROXY", "http://127.0.0.1:9"},
		{"http_proxy", "http://127.0.0.1:9"}, {"https_proxy", "http://127.0.0.1:9"}, {"NO_PROXY", ""}, {"no_proxy", ""},
		{"GIT_ALLOW_PROTOCOL", "file"}, {"GIT_TERMINAL_PROMPT", "0"}} {
		env = append(env, map[string]any{"name": kv[0], "value": kv[1]})
	}
	return env
}

type rebuildCheck struct {
	kubectl kubectlFunc
	wait    restoreWaits
}

func init() {
	RegisterCheck(rebuildCheck{kubectl: kube.Region.Run,
		wait: restoreWaits{ready: 30 * time.Minute, every: 5 * time.Second, gone: 10 * time.Minute}})
}

func (rebuildCheck) ID() string { return rebuildID }

// rebuildKind is one locked kind as the API server serves it.
type rebuildKind struct {
	resource, group, kind string
	namespaced            bool
}

// rebuildSource is one Kustomization from Git, as the drill rebuilds it.
type rebuildSource struct {
	name                 string // <namespace>/<name>
	repo, refKind, ref   string
	path, identity       string
	applied, target      string
	postBuild, catalogue bool
	git                  bool
	sourceRef            string // <kind>/<namespace>/<name>
	ignore               string // the spec.ignore of its GitRepository, which Flux does not substitute
	vars                 map[string]string
	blocked              string   // why its files cannot be read: always a difference
	problems             []string // what the drill does not rebuild: a difference when in scope
}

// rebuildState is what step 1 measured.
type rebuildState struct {
	writer     restoreGitWriter
	gitHost    string                 // the host of the Git server the bundles come from
	kinds      map[string]rebuildKind // by <Kind>.<group>
	served     map[string]rebuildKind // every served resource, by <resource>.<group>
	objects    map[string]kube.Object // each release, owner or policy read, nil when it does not exist, by key
	releases   map[string]bool        // whether each Helm release exists, by <namespace>/<name>
	live       map[string]kube.Object // each object from Git, by key
	owner      map[string]string      // the Kustomization of each object from Git, by key
	unlabelled map[string]kube.Object // each object without an origin label or owner, by key
	all        map[string]string      // the digest of every live object, by key
	sources    map[string]*rebuildSource
	diffs      []string
}

// rebuildDrill is what the drill Pod printed.
type rebuildDrill struct {
	revs    map[string]string // the restored revision of each Kustomization
	files   []rebuildFile
	flagged []string // what makes the rebuild of a Kustomization or repository unknown
}

type rebuildFile struct {
	ks, path string
	content  []byte
}

func (c rebuildCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	var st *rebuildState
	if !checkStep(rec, rebuildID, 1, "a region runs the Git bundle CronJob, the intent-lock bindings name the locked kinds, and every live object of them is traced to its origin",
		func(ev Evidence) error {
			var err error
			st, err = c.measure(ctx, cc.Regions, ev)
			return err
		}) {
		return nil
	}
	ns, created := restoreNamespace("ctl-g08"), false
	var drill *rebuildDrill
	restored := checkStep(rec, rebuildID, 2, "every repository restores from its newest bundle into a scratch Git store in namespace "+ns+
		" that yields the manifests of each Kustomization from Git at its revision", func(ev Evidence) error {
		var err error
		drill, err = c.restore(ctx, st, ns, &created, ev)
		return err
	})
	if restored {
		checkStep(rec, rebuildID, 3, "the objects rebuilt from the restored repositories have the digests of the live objects of every locked kind",
			func(ev Evidence) error { return c.compare(ctx, st, drill, ev) })
	} else {
		rec.Skip(fmt.Sprintf("%s.%d", rebuildID, 3), "the objects rebuilt from the restored repositories have the digests of the live objects", "step 2 must pass first")
	}
	if created {
		restoreDeleteStep(ctx, c.kubectl, rec, rebuildID, 4, st.writer.region, ns, c.wait.gone)
	}
	return nil
}

// measure is step 1.
func (c rebuildCheck) measure(ctx context.Context, regions []kube.Region, ev Evidence) (*rebuildState, error) {
	w, err := restoreGitCheck{kubectl: c.kubectl}.writer(ctx, regions, ev)
	if err != nil {
		return nil, err
	}
	st := &rebuildState{writer: w, live: map[string]kube.Object{}, owner: map[string]string{}, all: map[string]string{},
		unlabelled: map[string]kube.Object{}, objects: map[string]kube.Object{}, releases: map[string]bool{}}
	if st.gitHost, err = c.gitHost(ctx, w); err != nil {
		return nil, err
	}
	ev["git_host"] = st.gitHost
	if st.kinds, st.served, st.diffs, err = c.lockedKinds(ctx, w.region, ev); err != nil {
		return nil, err
	}
	if st.sources, err = c.readSources(ctx, w.region, st.gitHost); err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, name := range rebuildKeys(st.kinds) {
		k := st.kinds[name]
		objs, err := restoreList(ctx, c.kubectl, w.region, "get", rebuildResource(k), "-A", "-o", "json")
		if err != nil {
			return nil, err
		}
		for _, o := range objs {
			key := rebuildKey(k, o.Namespace(), o.Name())
			d, err := rebuildDigest(o, nil)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", key, err)
			}
			st.all[key] = d
			origin, err := c.origin(ctx, st, k, o)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", key, err)
			}
			counts[origin]++
			switch {
			case origin == "git":
				st.live[key], st.owner[key] = o, rebuildLabels(o)[rebuildKsNS]+"/"+rebuildLabels(o)[rebuildKsName]
			case origin == "unlabelled":
				st.unlabelled[key] = o
			case strings.HasPrefix(origin, "no Git origin"):
				st.diffs = append(st.diffs, key+": "+origin)
			}
		}
	}
	gitSources := 0
	for _, s := range st.sources {
		if s.git {
			gitSources++
		}
	}
	ev["locked_kinds"], ev["live"], ev["from_git"], ev["kustomizations_from_git"] = rebuildKeys(st.kinds), len(st.all), counts["git"], gitSources
	ev["catalogue"], ev["helm_owned"], ev["derived"] = counts["catalogue"], counts["helm"], counts["derived"]
	ev["cluster_made"], ev["unlabelled"] = counts["cluster-made"], counts["unlabelled"]
	ev["snapshot_all"] = rebuildSnapshot(st.all)
	return st, nil
}

// gitHost reads the host of the GITEA_URL of the bundle CronJob: the Git
// server whose repositories the bundles hold.
func (c rebuildCheck) gitHost(ctx context.Context, w restoreGitWriter) (string, error) {
	jobs, err := restoreList(ctx, c.kubectl, w.region, "-n", restoreGitNamespace, "get", "cronjobs", "-l", restoreGitLabel, "-o", "json")
	if err != nil {
		return "", err
	}
	for _, job := range jobs {
		if job.Name() != w.cronJob {
			continue
		}
		for _, ct := range job.Objects("spec", "jobTemplate", "spec", "template", "spec", "containers") {
			for _, e := range ct.Objects("env") {
				if e.Str("name") != "GITEA_URL" {
					continue
				}
				if u, err := url.Parse(e.Str("value")); err == nil && u.Host != "" {
					return u.Host, nil
				}
			}
		}
	}
	return "", fmt.Errorf("the CronJob %s names no GITEA_URL: the Git server its bundles come from is unknown", w.cronJob)
}

// lockedKinds reads the intent-lock bindings and the kinds the API server
// serves of their resources, and every resource the API server serves. A
// binding without resource rules locks those of its policy; a binding whose
// kinds cannot be read is a difference.
func (c rebuildCheck) lockedKinds(ctx context.Context, region kube.Region, ev Evidence) (map[string]rebuildKind, map[string]rebuildKind, []string, error) {
	bindings, err := restoreList(ctx, c.kubectl, region, "get", "validatingadmissionpolicybindings.admissionregistration.k8s.io", "-l", rebuildStageLabel, "-o", "json")
	if err != nil {
		return nil, nil, nil, err
	}
	locked, stages, diffs := map[string]bool{}, []string{}, []string{}
	for _, b := range bindings {
		stages = append(stages, rebuildLabels(b)[rebuildStageLabel]+"="+strings.Join(rebuildStrings(b, "spec", "validationActions"), "+"))
		rules := b.Objects("spec", "matchResources", "resourceRules")
		if len(rules) == 0 {
			if rules, err = c.policyRules(ctx, region, b); err != nil {
				return nil, nil, nil, err
			}
		}
		named := 0
		for _, rule := range rules {
			for _, g := range rebuildStrings(rule, "apiGroups") {
				for _, r := range rebuildStrings(rule, "resources") {
					if g == "*" || r == "*" || strings.Contains(r, "*") {
						return nil, nil, nil, fmt.Errorf("the binding %s matches every resource (%s of group %q): the locked kinds cannot be listed", b.Name(), r, g)
					}
					named++
					if !strings.Contains(r, "/") {
						locked[r+"."+g] = true
					}
				}
			}
		}
		if named == 0 {
			diffs = append(diffs, "the binding "+b.Name()+": the kinds this binding locks cannot be determined")
		}
	}
	sort.Strings(stages)
	ev["bindings"] = stages
	if len(locked) == 0 {
		return nil, nil, nil, fmt.Errorf("no ValidatingAdmissionPolicyBinding labelled %s names a resource: no kind is locked, nothing was measured", rebuildStageLabel)
	}
	out, err := c.kubectl(region, ctx, nil, "api-resources", "--no-headers")
	if err != nil {
		return nil, nil, nil, err
	}
	served := map[string]rebuildKind{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		group, _, _ := strings.Cut(f[len(f)-3], "/")
		if !strings.Contains(f[len(f)-3], "/") {
			group = ""
		}
		served[f[0]+"."+group] = rebuildKind{resource: f[0], group: group, kind: f[len(f)-1], namespaced: f[len(f)-2] == "true"}
	}
	kinds, unserved := map[string]rebuildKind{}, []string{}
	for r := range locked {
		k, ok := served[r]
		if !ok {
			unserved = append(unserved, r)
			continue
		}
		kinds[k.kind+"."+k.group] = k
	}
	sort.Strings(unserved)
	ev["unserved"] = unserved
	if len(kinds) == 0 {
		return nil, nil, nil, fmt.Errorf("the API server serves none of the locked resources %v: nothing was measured", unserved)
	}
	return kinds, served, diffs, nil
}

// policyRules reads the resource rules of the matchConstraints of the policy
// binding b names, none when it names no policy or the policy does not exist.
func (c rebuildCheck) policyRules(ctx context.Context, region kube.Region, b kube.Object) ([]kube.Object, error) {
	name := b.Str("spec", "policyName")
	if !rebuildSegment.MatchString(name) {
		return nil, nil
	}
	out, err := c.kubectl(region, ctx, nil, "get", "validatingadmissionpolicies.admissionregistration.k8s.io", name, "--ignore-not-found", "-o", "json")
	if err != nil || len(bytes.TrimSpace(out)) == 0 {
		return nil, err
	}
	var p kube.Object
	if err := json.Unmarshal(out, &p); err != nil {
		return nil, fmt.Errorf("the policy %s of binding %s is not JSON: %w", name, b.Name(), err)
	}
	return p.Objects("spec", "matchConstraints", "resourceRules"), nil
}

// origin names where a live object comes from: git, catalogue, helm, derived,
// cluster-made, "no Git origin: ..." when a rebuild from the bundles loses it,
// or unlabelled when nothing names its origin (step 3 looks for it in Git). It
// is helm or derived only when the release or the owner exists, which it
// reads.
func (c rebuildCheck) origin(ctx context.Context, st *rebuildState, k rebuildKind, o kube.Object) (string, error) {
	labels := rebuildLabels(o)
	if name := labels[rebuildKsName]; name != "" {
		ks := labels[rebuildKsNS] + "/" + name
		s := st.sources[ks]
		switch {
		case s == nil:
			return "no Git origin: its Kustomization " + ks + " does not exist", nil
		case s.git:
			return "git", nil
		case s.catalogue:
			return "catalogue", nil
		}
		return "no Git origin: its Kustomization " + ks + " applies from " + s.sourceRef, nil
	}
	if name := labels["helm.toolkit.fluxcd.io/name"]; name != "" {
		ns := labels["helm.toolkit.fluxcd.io/namespace"]
		var hr kube.Object
		if r, ok := st.served["helmreleases.helm.toolkit.fluxcd.io"]; ok && ns != "" {
			var err error
			if hr, err = c.read(ctx, st, r, ns, name); err != nil {
				return "", err
			}
		}
		if hr == nil {
			return "no Git origin: its HelmRelease " + ns + "/" + name + " does not exist", nil
		}
		return "helm", nil
	}
	if labels["app.kubernetes.io/managed-by"] == "Helm" {
		ann := rebuildMap(o, "metadata", "annotations")
		ns, rel := ann["meta.helm.sh/release-namespace"], ann["meta.helm.sh/release-name"]
		found, err := c.release(ctx, st, ns, rel)
		if err != nil {
			return "", err
		}
		if !found {
			return "no Git origin: its Helm release " + ns + "/" + rel + " does not exist", nil
		}
		return "helm", nil
	}
	for _, ref := range o.Objects("metadata", "ownerReferences") {
		if v, ok := ref.Get("controller").(bool); !ok || !v {
			continue
		}
		owner, err := c.owner(ctx, st, o, ref)
		if err != nil {
			return "", err
		}
		if owner == nil {
			return "no Git origin: its owner " + ref.Str("kind") + "/" + ref.Str("name") + " does not exist", nil
		}
		return "derived", nil
	}
	// The root of the release catalogue: a Kustomization that applies from
	// an OCIRepository, and the OCIRepository such a Kustomization applies.
	if s := st.sources[o.Namespace()+"/"+o.Name()]; s != nil && s.catalogue && k.kind == "Kustomization" && k.group == "kustomize.toolkit.fluxcd.io" {
		return "catalogue", nil
	}
	if k.kind == "OCIRepository" && k.group == "source.toolkit.fluxcd.io" {
		for _, s := range st.sources {
			// A sourceRef starts with OCIRepository/ exactly when s.catalogue
			// holds (sources): the one comparison decides.
			if s.sourceRef == "OCIRepository/"+o.Namespace()+"/"+o.Name() {
				return "catalogue", nil
			}
		}
	}
	if rebuildClusterMade[rebuildKey(k, o.Namespace(), o.Name())] {
		return "cluster-made", nil
	}
	return "unlabelled", nil
}

// rebuildClusterMade is the closed list of objects of a locked kind that
// Kubernetes makes itself, so no Git holds them and a rebuilt cluster has them
// again. Any other object without an origin must come from Git.
var rebuildClusterMade = map[string]bool{
	"Namespace./-/default":         true, // the namespace of objects that name none; the API server makes it at start
	"Namespace./-/kube-system":     true, // the namespace of the control plane; the API server makes it at start
	"Namespace./-/kube-public":     true, // the namespace readable by all; the API server makes it at start
	"Namespace./-/kube-node-lease": true, // the namespace of the node heartbeats; the API server makes it at start
}

// release tells whether the Helm release ns/name exists: its newest record,
// the release Secret (owner=helm) with the highest label version, is not
// uninstalled. Each release is read once.
func (c rebuildCheck) release(ctx context.Context, st *rebuildState, ns, name string) (bool, error) {
	if !rebuildSegment.MatchString(ns) || !rebuildSegment.MatchString(name) {
		return false, nil
	}
	key := ns + "/" + name
	if found, ok := st.releases[key]; ok {
		return found, nil
	}
	out, err := c.kubectl(st.writer.region, ctx, nil, "-n", ns, "get", "secrets", "-l", "owner=helm,name="+name,
		"-o", "custom-columns=VERSION:.metadata.labels.version,STATUS:.metadata.labels.status", "--no-headers")
	if err != nil {
		return false, err
	}
	newest, status := -1, ""
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 {
			return false, fmt.Errorf("the release Secret %q of the Helm release %s has no version and status", line, key)
		}
		v, err := strconv.Atoi(f[0])
		if err != nil {
			return false, fmt.Errorf("the release Secret %q of the Helm release %s has no version and status", line, key)
		}
		if v > newest {
			newest, status = v, f[1]
		}
	}
	st.releases[key] = newest >= 0 && status != "uninstalled"
	return st.releases[key], nil
}

// owner reads the owner a controller reference of o names, nil when it does
// not exist: its kind is not served, it is namespaced and o is not, no object
// has its name, or that object has another uid.
func (c rebuildCheck) owner(ctx context.Context, st *rebuildState, o, ref kube.Object) (kube.Object, error) {
	group, _, found := strings.Cut(ref.Str("apiVersion"), "/")
	if !found {
		group = ""
	}
	for _, name := range rebuildKeys(st.served) {
		r := st.served[name]
		if r.kind != ref.Str("kind") || r.group != group {
			continue
		}
		ns := ""
		if r.namespaced {
			if ns = o.Namespace(); ns == "" {
				return nil, nil
			}
		}
		got, err := c.read(ctx, st, r, ns, ref.Str("name"))
		if err != nil || got == nil {
			return nil, err
		}
		if uid := ref.Str("uid"); uid != "" && got.Str("metadata", "uid") != uid {
			return nil, nil
		}
		return got, nil
	}
	return nil, nil
}

// read reads the object name of resource r in namespace ns ("" when r is
// cluster-scoped), nil when it does not exist or a name is no plain name.
// Each object is read once.
func (c rebuildCheck) read(ctx context.Context, st *rebuildState, r rebuildKind, ns, name string) (kube.Object, error) {
	key := rebuildKey(r, ns, name)
	if o, ok := st.objects[key]; ok {
		return o, nil
	}
	var o kube.Object
	if rebuildSegment.MatchString(name) && (ns == "" || rebuildSegment.MatchString(ns)) {
		args := []string{"get", rebuildResource(r), name, "--ignore-not-found", "-o", "json"}
		if ns != "" {
			args = append([]string{"-n", ns}, args...)
		}
		out, err := c.kubectl(st.writer.region, ctx, nil, args...)
		if err != nil {
			return nil, err
		}
		if len(bytes.TrimSpace(out)) > 0 {
			if err := json.Unmarshal(out, &o); err != nil {
				return nil, fmt.Errorf("%s is not JSON: %w", key, err)
			}
		}
	}
	st.objects[key] = o
	return o, nil
}

var (
	rebuildSegment = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	rebuildPath    = regexp.MustCompile(`^[A-Za-z0-9._/-]*$`)
)

// readSources reads every Kustomization with its GitRepository and the
// ConfigMaps of its postBuild.
func (c rebuildCheck) readSources(ctx context.Context, region kube.Region, gitHost string) (map[string]*rebuildSource, error) {
	kss, err := restoreList(ctx, c.kubectl, region, "get", "kustomizations.kustomize.toolkit.fluxcd.io", "-A", "-o", "json")
	if err != nil {
		return nil, err
	}
	gits, err := restoreList(ctx, c.kubectl, region, "get", "gitrepositories.source.toolkit.fluxcd.io", "-A", "-o", "json")
	if err != nil {
		return nil, err
	}
	repos := map[string]kube.Object{}
	for _, g := range gits {
		repos[g.Namespace()+"/"+g.Name()] = g
	}
	out := map[string]*rebuildSource{}
	for _, ks := range kss {
		s := &rebuildSource{name: ks.Namespace() + "/" + ks.Name(), identity: accG13Flux, vars: map[string]string{},
			applied: ks.Str("status", "lastAppliedRevision"), target: ks.Str("spec", "targetNamespace")}
		out[s.name] = s
		kind, srcNS := ks.Str("spec", "sourceRef", "kind"), ks.Str("spec", "sourceRef", "namespace")
		if srcNS == "" {
			srcNS = ks.Namespace()
		}
		s.sourceRef = kind + "/" + srcNS + "/" + ks.Str("spec", "sourceRef", "name")
		s.git, s.catalogue = kind == "GitRepository", kind == "OCIRepository"
		if !s.git {
			continue
		}
		if sa := ks.Str("spec", "serviceAccountName"); sa != "" {
			s.identity = "system:serviceaccount:" + ks.Namespace() + ":" + sa
		}
		for _, field := range []string{"patches", "patchesStrategicMerge", "patchesJson6902", "images", "components", "namePrefix", "nameSuffix",
			"commonMetadata", "decryption", "kubeConfig"} {
			if v := ks.Get("spec", field); v != nil {
				s.problems = append(s.problems, "it sets spec."+field)
			}
		}
		s.path = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(ks.Str("spec", "path"), "./"), "."), "/")
		if !rebuildPath.MatchString(s.path) || strings.Contains(s.path, "..") || strings.HasPrefix(s.path, "/") {
			s.blocked = fmt.Sprintf("its path %q is not a plain folder", ks.Str("spec", "path"))
		}
		if err := c.readVars(ctx, region, ks, s); err != nil {
			return nil, err
		}
		g, ok := repos[srcNS+"/"+ks.Str("spec", "sourceRef", "name")]
		if !ok {
			s.blocked = "its GitRepository " + s.sourceRef + " does not exist"
			continue
		}
		rebuildRepo(g, s, gitHost)
	}
	return out, nil
}

// rebuildRepo reads the repository, the revision and the filters of a
// GitRepository into s. The GitRepository must name the Git server the bundles
// come from, host.
func rebuildRepo(g kube.Object, s *rebuildSource, host string) {
	u, err := url.Parse(g.Str("spec", "url"))
	if err != nil || u.Host == "" || !strings.EqualFold(u.Host, host) {
		s.blocked = fmt.Sprintf("the URL %q of its GitRepository is not on the Git server %s its bundles come from", g.Str("spec", "url"), host)
		return
	}
	parts := strings.Split(strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git"), "/")
	if len(parts) != 2 || !rebuildSegment.MatchString(parts[0]) || !rebuildSegment.MatchString(parts[1]) {
		s.blocked = fmt.Sprintf("the URL %q of its GitRepository names no <owner>/<repository>", g.Str("spec", "url"))
		return
	}
	s.repo = parts[0] + "/" + parts[1]
	s.refKind, s.ref = "branch", "master"
	for _, kind := range []string{"branch", "tag", "semver", "name", "commit"} {
		if v := g.Str("spec", "ref", kind); v != "" {
			s.refKind, s.ref = kind, v
		}
	}
	if s.refKind == "semver" {
		s.blocked = "its GitRepository follows a semver range, which no bundle resolves alone"
	}
	if strings.ContainsAny(s.ref, "|\n") {
		s.blocked = fmt.Sprintf("its GitRepository names the ref %q", s.ref)
	}
	s.ignore = g.Str("spec", "ignore")
	for _, field := range []string{"include", "sparseCheckout"} {
		if g.Get("spec", field) != nil {
			s.problems = append(s.problems, "its GitRepository sets spec."+field)
		}
	}
}

// readVars reads the variables of the postBuild of ks as Flux does: the
// ConfigMaps of substituteFrom in order, a later one over an earlier, and the
// inline substitute over them all.
func (c rebuildCheck) readVars(ctx context.Context, region kube.Region, ks kube.Object, s *rebuildSource) error {
	pb, ok := ks.Get("spec", "postBuild").(map[string]any)
	if !ok {
		return nil
	}
	s.postBuild = true
	for _, from := range kube.Object(pb).Objects("substituteFrom") {
		if from.Str("kind") != "ConfigMap" {
			s.problems = append(s.problems, "its postBuild substitutes from the "+from.Str("kind")+" "+from.Str("name"))
			continue
		}
		out, err := c.kubectl(region, ctx, nil, "-n", ks.Namespace(), "get", "configmap", from.Str("name"), "--ignore-not-found", "-o", "json")
		if err != nil {
			return err
		}
		if len(bytes.TrimSpace(out)) == 0 {
			if optional, _ := from.Get("optional").(bool); !optional {
				s.blocked = "the ConfigMap " + from.Str("name") + " of its postBuild does not exist"
			}
			continue
		}
		var cm kube.Object
		if err := json.Unmarshal(out, &cm); err != nil {
			return fmt.Errorf("the ConfigMap %s/%s is not JSON: %w", ks.Namespace(), from.Str("name"), err)
		}
		data, _ := cm.Get("data").(map[string]any)
		for k, v := range data {
			s.vars[k], _ = v.(string)
		}
	}
	inline, _ := kube.Object(pb).Get("substitute").(map[string]any)
	for k, v := range inline {
		s.vars[k], _ = v.(string)
	}
	return nil
}

// restore is step 2: the drill Pod.
func (c rebuildCheck) restore(ctx context.Context, st *rebuildState, ns string, created *bool, ev Evidence) (*rebuildDrill, error) {
	w := st.writer
	ev["namespace"] = ns
	want := []string{}
	for _, name := range rebuildKeys(st.sources) {
		if s := st.sources[name]; s.git && s.blocked == "" {
			want = append(want, strings.Join([]string{s.name, s.repo, s.refKind, s.ref, s.path, base64.StdEncoding.EncodeToString([]byte(s.ignore))}, "|"))
		}
	}
	names := []string{}
	for _, k := range st.kinds {
		if !rebuildHas(names, regexp.QuoteMeta(k.kind)) {
			names = append(names, regexp.QuoteMeta(k.kind))
		}
	}
	sort.Strings(names)
	if _, err := c.kubectl(w.region, ctx, nil, "create", "namespace", ns); err != nil {
		return nil, err
	}
	*created = true
	keys := []restoreKey{}
	for _, k := range []string{"s3-access-key", "s3-secret-key", "s3-region"} {
		keys = append(keys, restoreKey{secret: w.secret, key: k, as: k})
	}
	if err := restoreCopySecret(ctx, c.kubectl, w.region, restoreGitNamespace, keys, ns, restoreBucketSecret); err != nil {
		return nil, err
	}
	pod, err := json.Marshal(rebuildPodSpec(ns, w, strings.Join(want, "\n"), `kind["']?[[:space:]]*:[[:space:]]*["']?(`+strings.Join(names, "|")+`)([^A-Za-z0-9]|$)`, names))
	if err != nil {
		return nil, err
	}
	if _, err := c.kubectl(w.region, ctx, bytes.NewReader(pod), "-n", ns, "create", "-f", "-"); err != nil {
		return nil, err
	}
	stopped, werr := restoreWaitPod(ctx, c.kubectl, w.region, ns, rebuildPod, "Succeeded", c.wait)
	logs, err := c.kubectl(w.region, ctx, nil, "-n", ns, "logs", rebuildPod, "-c", "restore")
	if err != nil {
		return nil, errors.Join(werr, err)
	}
	v := parseProbe(logs)
	if werr == nil || stopped == "build" {
		built, err := c.kubectl(w.region, ctx, nil, "-n", ns, "logs", rebuildPod, "-c", "build")
		if err != nil {
			return nil, errors.Join(werr, err)
		}
		b := parseProbe(built)
		for _, n := range []string{"built", "buildfail", "trees"} {
			v[n] = b[n]
		}
		if e := b.one("error"); e != "" {
			v["error"] = append(v["error"], e)
		}
	}
	if werr != nil {
		if e := v.one("error"); e != "" {
			return nil, fmt.Errorf("the drill stopped with error=%s: %w", e, werr)
		}
		return nil, werr
	}
	return rebuildRead(v, st.sources, len(want), ev)
}

// rebuildRead judges and reads what the drill printed.
func rebuildRead(v probeValues, sources map[string]*rebuildSource, wanted int, ev Evidence) (*rebuildDrill, error) {
	d := &rebuildDrill{revs: map[string]string{}}
	heads := []string{}
	for _, r := range v["repo"] {
		repo, head, _ := strings.Cut(r, ",")
		heads = append(heads, repo+"@"+head)
	}
	for _, b := range v["bundle"] {
		repo, key, _ := strings.Cut(b, ",")
		m := restoreGitKey.FindStringSubmatch(key)
		if m == nil || !strings.HasPrefix(key, "git/"+repo+"/") {
			d.flagged = append(d.flagged, fmt.Sprintf("repository %s: the drill restored %q, which is not git/%s/<commit>.bundle", repo, key, repo))
		} else if !rebuildHas(heads, repo+"@"+m[1]) && !rebuildHas(v["broken"], repo) {
			d.flagged = append(d.flagged, fmt.Sprintf("repository %s: the head restored from %s is not the commit %s of its name", repo, key, m[1]))
		}
	}
	for _, repo := range v["broken"] {
		d.flagged = append(d.flagged, "repository "+repo+": its newest bundle does not verify or clone")
	}
	sort.Strings(heads)
	ev["repositories"], ev["restored"], ev["broken"] = v.one("repos"), heads, v["broken"]
	if n, err := strconv.Atoi(v.one("repos")); err != nil || n < 1 || n != len(v["bundle"]) || n != len(v["repo"])+len(v["broken"]) {
		return nil, fmt.Errorf("the drill restored repos=%q, but printed %d bundles, %d restored and %d broken: its log lost lines",
			v.one("repos"), len(v["bundle"]), len(v["repo"]), len(v["broken"]))
	}
	if len(v["repo"]) == 0 {
		return nil, errors.New("no bundle of the bucket verifies and clones: no repository was restored, nothing was measured")
	}
	for _, m := range v["missing"] {
		ks, what, _ := strings.Cut(m, ",")
		d.flagged = append(d.flagged, "Kustomization "+ks+": its "+what+" is not in the restored bundles")
	}
	for _, ks := range v["unread"] {
		d.flagged = append(d.flagged, "Kustomization "+ks+": the drill does not rebuild a file the drill could not read")
	}
	// The ignore rules of each GitRepository, applied as Flux applies them.
	source := func(ks string) (string, string) {
		if s := sources[ks]; s != nil {
			_, name, _ := strings.Cut(s.sourceRef, "/")
			return "GitRepository " + name + " (" + s.repo + ")", s.path
		}
		return "GitRepository of Kustomization " + ks, ""
	}
	for _, ks := range v["ignorefail"] {
		g, _ := source(ks)
		d.flagged = append(d.flagged, "Kustomization "+ks+": the drill could not apply the ignore rules of its "+g)
	}
	for _, ks := range v["ignoredk"] {
		g, path := source(ks)
		d.flagged = append(d.flagged, "Kustomization "+ks+": the ignore rules of its "+g+" remove the kustomization file of its path "+path)
	}
	ignored := []string{}
	for _, w := range v["ignored"] {
		p := strings.Split(w, ",")
		if len(p) != 4 {
			return nil, fmt.Errorf("the drill printed an ignored word of %d parts: its log is damaged", len(p))
		}
		g, _ := source(p[0])
		rules := p[1] + " rules"
		if p[1] == "0" {
			rules = "Flux's default exclusions"
		}
		if line := g + ": " + rules + ", " + p[2] + " of " + p[3] + " files removed"; !rebuildHas(ignored, line) {
			ignored = append(ignored, line)
		}
	}
	sort.Strings(ignored)
	ev["ignore"] = ignored
	for _, r := range v["rev"] {
		ks, rev, _ := strings.Cut(r, ",")
		d.revs[ks] = rev
	}
	printed := map[string]int{}
	for _, f := range v["file"] {
		parts := strings.Split(f, ",")
		if len(parts) != 3 {
			return nil, fmt.Errorf("the drill printed a file word of %d parts: its log is damaged", len(parts))
		}
		path, err1 := base64.StdEncoding.DecodeString(parts[1])
		content, err2 := base64.StdEncoding.DecodeString(parts[2])
		if err := errors.Join(err1, err2); err != nil {
			return nil, fmt.Errorf("a file of Kustomization %s is not base64: %w", parts[0], err)
		}
		d.files = append(d.files, rebuildFile{ks: parts[0], path: string(path), content: content})
		printed[parts[0]]++
	}
	counted := 0
	for _, fc := range v["files"] {
		ks, n, _ := strings.Cut(fc, ",")
		if c, err := strconv.Atoi(n); err != nil || c != printed[ks] {
			return nil, fmt.Errorf("the drill counted files=%s for Kustomization %s, but printed %d: its log lost lines", n, ks, printed[ks])
		}
		counted++
	}
	if counted != len(v["rev"]) || len(v["rev"])+len(v["missing"]) != wanted {
		return nil, fmt.Errorf("the drill resolved %d revisions and counted the files of %d Kustomizations of %d asked: its log lost lines", len(v["rev"]), counted, wanted)
	}
	if err := rebuildBuilds(v, d); err != nil {
		return nil, err
	}
	ev["files"], ev["builds"], ev["buildFailed"] = len(d.files), len(v["build"]), len(v["buildfail"])
	if v.one("scratch") != "deleted" {
		return nil, errors.New("the drill did not delete its scratch Git store")
	}
	if v.one("trees") != "deleted" {
		return nil, errors.New("the container build did not delete the restored trees")
	}
	return d, nil
}

// rebuildBuilds reads what the container build printed: each folder the
// restore asked for is answered once, by its objects or by the build's
// message.
func rebuildBuilds(v probeValues, d *rebuildDrill) error {
	asked := map[string]bool{}
	for _, b := range v["build"] {
		if _, twice := asked[b]; twice {
			return fmt.Errorf("the drill asked for the build %s twice: its log is damaged", b)
		}
		asked[b] = false
	}
	for _, word := range []string{"built", "buildfail"} {
		for _, b := range v[word] {
			parts := strings.Split(b, ",")
			if len(parts) != 3 {
				return fmt.Errorf("the drill printed a %s word of %d parts: its log is damaged", word, len(parts))
			}
			key := parts[0] + "," + parts[1]
			done, ok := asked[key]
			if !ok || done {
				return fmt.Errorf("the container build answered %s, which the restore asked for %s: its log is damaged", key, map[bool]string{true: "already", false: "never"}[ok])
			}
			asked[key] = true
			dir, err1 := base64.StdEncoding.DecodeString(parts[1])
			out, err2 := base64.StdEncoding.DecodeString(parts[2])
			if err := errors.Join(err1, err2); err != nil {
				return fmt.Errorf("a build of Kustomization %s is not base64: %w", parts[0], err)
			}
			folder := string(dir)
			if folder == "" {
				folder = "the repository root"
			}
			switch {
			case word == "buildfail":
				msg := strings.Join(strings.Fields(string(out)), " ")
				if len(msg) > 400 {
					msg = msg[:400] + " ..."
				}
				d.flagged = append(d.flagged, "Kustomization "+parts[0]+": kustomize does not build "+folder+": "+msg)
			case len(out) > 0:
				d.files = append(d.files, rebuildFile{ks: parts[0], path: "the kustomize build of " + folder, content: out})
			}
		}
	}
	for key, done := range asked {
		if !done {
			return fmt.Errorf("the container build did not answer the build %s: its log lost lines", key)
		}
	}
	return nil
}

// compare is step 3: the rebuild and the comparison.
func (c rebuildCheck) compare(ctx context.Context, st *rebuildState, d *rebuildDrill, ev Evidence) error {
	diffs := append(append([]string{}, st.diffs...), d.flagged...)
	rebuilt, owner, keep := map[string]kube.Object{}, map[string]string{}, map[string][]string{}
	for _, f := range d.files {
		s := st.sources[f.ks]
		if s == nil {
			diffs = append(diffs, fmt.Sprintf("%s of %s: the drill printed a file of an unknown Kustomization", f.path, f.ks))
			continue
		}
		objs, err := c.convert(ctx, st.writer.region, s, f.content)
		if err != nil {
			diffs = append(diffs, fmt.Sprintf("%s of %s: %s", f.path, f.ks, rebuildShort(err)))
			continue
		}
		for _, o := range objs {
			k, ok := st.kinds[rebuildGroupKind(o)]
			if !ok {
				continue
			}
			rebuildPlace(o, k, s)
			key := rebuildKey(k, o.Namespace(), o.Name())
			if prev, dup := owner[key]; dup {
				diffs = append(diffs, fmt.Sprintf("%s: in Git of both %s and %s", key, prev, f.ks))
				continue
			}
			owner[key] = f.ks
			keep[key] = rebuildKeys(rebuildMap(o, "spec", "crossplane"))
			got, err := c.create(ctx, st.writer.region, s, o)
			if err != nil {
				diffs = append(diffs, fmt.Sprintf("%s: the rebuild from Git cannot be created: %s", key, rebuildShort(err)))
				continue
			}
			rebuilt[key] = got
		}
	}
	live, liveOwner := map[string]kube.Object{}, map[string]string{}
	for key, o := range st.live {
		live[key], liveOwner[key] = o, st.owner[key]
	}
	for key, o := range st.unlabelled {
		if ks, inGit := owner[key]; inGit {
			live[key], liveOwner[key] = o, ks
			continue
		}
		diffs = append(diffs, key+": no Git origin: no Kustomization applies it, a rebuild from the bundles loses it")
	}
	inScope := map[string]bool{}
	for _, ks := range liveOwner {
		inScope[ks] = true
	}
	for _, ks := range owner {
		inScope[ks] = true
	}
	for _, name := range rebuildKeys(st.sources) {
		s := st.sources[name]
		switch {
		case !s.git:
		case s.blocked != "":
			diffs = append(diffs, "Kustomization "+name+": "+s.blocked)
		case inScope[name] && len(s.problems) > 0:
			diffs = append(diffs, "Kustomization "+name+": the drill does not rebuild what "+strings.Join(s.problems, ", "))
		}
	}
	liveD, rebuiltD := map[string]string{}, map[string]string{}
	for _, digests := range []struct {
		objs map[string]kube.Object
		into map[string]string
	}{{live, liveD}, {rebuilt, rebuiltD}} {
		for key, o := range digests.objs {
			dg, err := rebuildDigest(o, keep[key])
			if err != nil {
				return err
			}
			digests.into[key] = dg
		}
	}
	compared := 0
	for _, key := range rebuildKeys(live) {
		got, ok := rebuiltD[key]
		_, inGit := owner[key]
		switch {
		case !ok && !inGit:
			diffs = append(diffs, key+": live, but not in the restored Git")
		case !ok:
		case owner[key] != liveOwner[key]:
			diffs = append(diffs, fmt.Sprintf("%s: applied by %s, but in Git of %s", key, liveOwner[key], owner[key]))
		case got != liveD[key]:
			compared++
			diffs = append(diffs, key+": the object rebuilt from Git differs from the live one")
		default:
			compared++
		}
	}
	for _, key := range rebuildKeys(owner) {
		_, fromGit := live[key]
		_, exists := st.all[key]
		switch {
		case !exists:
			diffs = append(diffs, key+": only in Git, the live region lacks it")
		case !fromGit:
			diffs = append(diffs, key+": in Git of "+owner[key]+", but the live object does not come from it")
		}
	}
	revs := []string{}
	for _, ks := range rebuildKeys(d.revs) {
		s := st.sources[ks]
		if s == nil {
			diffs = append(diffs, "Kustomization "+ks+": the drill resolved a revision of an unknown Kustomization")
			continue
		}
		revs = append(revs, fmt.Sprintf("%s restored=%s applied=%s", ks, d.revs[ks], s.applied))
		if rebuildCommit(s.applied) != d.revs[ks] {
			diffs = append(diffs, fmt.Sprintf("Kustomization %s: restored revision %s, but it applied %q", ks, d.revs[ks], s.applied))
		}
	}
	sort.Strings(diffs)
	liveSnap, rebuiltSnap := rebuildSnapshot(liveD), rebuildSnapshot(rebuiltD)
	shown := diffs
	if len(shown) > rebuildMaxShown {
		shown = shown[:rebuildMaxShown]
	}
	ev["compared"], ev["rebuilt"], ev["differences"], ev["difference_count"] = compared, len(rebuilt), shown, len(diffs)
	ev["revisions"], ev["snapshot_live"], ev["snapshot_rebuilt"] = revs, liveSnap, rebuiltSnap
	switch {
	case len(diffs) > 0:
		return fmt.Errorf("a rebuild from the Git bundles differs from the live region in %d places, first: %s", len(diffs), diffs[0])
	case compared == 0:
		return errors.New("no live object of a locked kind comes from Git: nothing was compared")
	case liveSnap != rebuiltSnap:
		return fmt.Errorf("the snapshot digest of the live objects %s differs from that of the rebuilt ones %s", liveSnap, rebuiltSnap)
	}
	return nil
}

var (
	rebuildDocSplit = regexp.MustCompile(`(?m)^---[ \t]*$`)
	rebuildDisabled = regexp.MustCompile(`kustomize\.toolkit\.fluxcd\.io/substitute["']?[ \t]*:[ \t]*["']?disabled`)
)

// convert reads one manifest into objects, after the postBuild substitution
// of each of its documents.
func (c rebuildCheck) convert(ctx context.Context, region kube.Region, s *rebuildSource, content []byte) ([]kube.Object, error) {
	docs := rebuildDocSplit.Split(string(content), -1)
	for i, doc := range docs {
		if s.postBuild && !rebuildDisabled.MatchString(doc) {
			docs[i] = rebuildSubstitute(doc, s.vars)
		}
	}
	out, err := c.kubectl(region, ctx, strings.NewReader(strings.Join(docs, "\n---\n")), "create", "--dry-run=client", "-o", "json", "-f", "-")
	if err != nil {
		return nil, err
	}
	objs := []kube.Object{}
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var o kube.Object
		if err := dec.Decode(&o); err != nil {
			return nil, fmt.Errorf("kubectl create --dry-run=client printed no JSON: %w", err)
		}
		if o.Str("kind") == "List" {
			objs = append(objs, o.Objects("items")...)
			continue
		}
		objs = append(objs, o)
	}
	return objs, nil
}

// create makes the server-side dry run of o as <name>-rebuilt, as the
// identity of its Kustomization, and returns the object the API server
// returned.
func (c rebuildCheck) create(ctx context.Context, region kube.Region, s *rebuildSource, o kube.Object) (kube.Object, error) {
	meta, _ := o.Get("metadata").(map[string]any)
	base := o.Name()
	if len(base) > 55 {
		base = strings.TrimRight(base[:55], "-.")
	}
	meta["name"] = base + "-rebuilt"
	labels, _ := meta["labels"].(map[string]any)
	if labels == nil {
		labels = map[string]any{}
	}
	ksNS, ksName, _ := strings.Cut(s.name, "/")
	labels[rebuildKsName], labels[rebuildKsNS] = ksName, ksNS
	meta["labels"] = labels
	body, err := json.Marshal(o)
	if err != nil {
		return nil, err
	}
	out, err := c.kubectl(region, ctx, bytes.NewReader(body), "--as="+s.identity, "create", "--dry-run=server", "-o", "json", "-f", "-")
	if err != nil {
		return nil, err
	}
	var got kube.Object
	if err := json.Unmarshal(out, &got); err != nil {
		return nil, fmt.Errorf("kubectl create --dry-run=server printed no JSON: %w", err)
	}
	return got, nil
}

// rebuildPlace gives o the namespace Flux gives it: the targetNamespace of
// the Kustomization, else its own, else default; none for a cluster kind.
func rebuildPlace(o kube.Object, k rebuildKind, s *rebuildSource) {
	meta, ok := o.Get("metadata").(map[string]any)
	if !ok {
		meta = map[string]any{}
		o["metadata"] = meta
	}
	switch {
	case !k.namespaced:
		delete(meta, "namespace")
	case s.target != "":
		meta["namespace"] = s.target
	case o.Namespace() == "":
		meta["namespace"] = "default"
	}
}

// rebuildSubstitute replaces the variables of one document as the postBuild
// of Flux does: ${NAME}, ${NAME:-default} and ${NAME:=default}, an unset NAME
// becomes empty, and $${ writes ${. Any other form after ${ stays as written,
// so its object differs from the live one.
func rebuildSubstitute(doc string, vars map[string]string) string {
	var b strings.Builder
	for i := 0; i < len(doc); {
		if strings.HasPrefix(doc[i:], "$${") {
			b.WriteString("${")
			i += 3
			continue
		}
		if strings.HasPrefix(doc[i:], "${") {
			if end := strings.IndexByte(doc[i:], '}'); end > 0 {
				if v, ok := rebuildVar(doc[i+2:i+end], vars); ok {
					b.WriteString(v)
					i += end + 1
					continue
				}
			}
		}
		b.WriteByte(doc[i])
		i++
	}
	return b.String()
}

var rebuildVarName = regexp.MustCompile(`^[_a-zA-Z][_a-zA-Z0-9]*$`)

// rebuildVar is the value of one ${...} expression, false for a form the
// drill does not substitute.
func rebuildVar(expr string, vars map[string]string) (string, bool) {
	name, def, hasDef := expr, "", false
	if i := strings.IndexByte(expr, ':'); i >= 0 {
		op := expr[i:]
		if !strings.HasPrefix(op, ":-") && !strings.HasPrefix(op, ":=") {
			return "", false
		}
		name, def, hasDef = expr[:i], op[2:], true
	}
	if !rebuildVarName.MatchString(name) {
		return "", false
	}
	if v, ok := vars[name]; ok && (v != "" || !hasDef) {
		return v, true
	}
	return def, true
}

// rebuildPodSpec is the drill Pod: the Pod of FND-G18, its container become
// the init container restore with the script of this check, its WANT and
// KINDS and Flux's exclusions, and the container build on the same scratch
// volume, without the bucket keys.
func rebuildPodSpec(ns string, w restoreGitWriter, want, kinds string, names []string) map[string]any {
	p := restoreGitPodSpec(ns, w)
	meta, _ := p["metadata"].(map[string]any)
	meta["name"] = rebuildPod
	spec, _ := p["spec"].(map[string]any)
	containers, _ := spec["containers"].([]any)
	restore, _ := containers[0].(map[string]any)
	restore["name"] = "restore"
	restore["command"] = []string{"sh", "-c", restoreS3Lib + rebuildScript, "drill", "/etc/object-storage", "/tmp"}
	env, _ := restore["env"].([]any)
	restore["env"] = append(env, map[string]any{"name": "WANT", "value": want}, map[string]any{"name": "KINDS", "value": kinds},
		map[string]any{"name": "IGNORE_VCS", "value": rebuildIgnoreVCS}, map[string]any{"name": "IGNORE_DEFAULT", "value": rebuildIgnoreDefault})
	mounts, _ := restore["volumeMounts"].([]any)
	scratch := []any{}
	for _, m := range mounts {
		if mm, _ := m.(map[string]any); mm["mountPath"] == "/tmp" {
			scratch = append(scratch, mm)
		}
	}
	spec["initContainers"] = []any{restore}
	spec["containers"] = []any{map[string]any{"name": "build", "image": rebuildBuildImage,
		"command": []string{"sh", "-c", rebuildBuild, "build", "/tmp"}, "env": rebuildBuildEnv(names),
		"securityContext": restore["securityContext"], "resources": restore["resources"], "volumeMounts": scratch}}
	return p
}

func rebuildResource(k rebuildKind) string {
	if k.group == "" {
		return k.resource
	}
	return k.resource + "." + k.group
}

func rebuildKey(k rebuildKind, ns, name string) string {
	if !k.namespaced || ns == "" {
		ns = "-"
	}
	return k.kind + "." + k.group + "/" + ns + "/" + name
}

// rebuildGroupKind is <Kind>.<group> of an object.
func rebuildGroupKind(o kube.Object) string {
	group, _, found := strings.Cut(o.Str("apiVersion"), "/")
	if !found {
		group = ""
	}
	return o.Str("kind") + "." + group
}

// rebuildDigest is the digest of every top-level field of o but apiVersion,
// kind, metadata and status, its keys sorted. Of spec.crossplane it keeps only
// the keys keep names, the ones the object in Git states: Crossplane writes the
// others past Git on any locked object (the intent-lock admits its identity
// there alone). It does not change o.
func rebuildDigest(o kube.Object, keep []string) (string, error) {
	body := map[string]any{}
	for k, v := range o {
		if !rebuildHas([]string{"apiVersion", "kind", "metadata", "status"}, k) {
			body[k] = v
		}
	}
	if spec, ok := body["spec"].(map[string]any); ok {
		if cp, set := spec["crossplane"].(map[string]any); set {
			copied, kept := make(map[string]any, len(spec)), map[string]any{}
			for k, v := range spec {
				copied[k] = v
			}
			for _, k := range keep {
				if v, ok := cp[k]; ok {
					kept[k] = v
				}
			}
			delete(copied, "crossplane")
			if len(kept) > 0 {
				copied["crossplane"] = kept
			}
			body["spec"] = copied
		}
	}
	b, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	return digest(string(b)), nil
}

// rebuildCommit is the commit of a revision Flux applied: main@sha1:<sha>,
// main/<sha> and <sha> name the same commit.
func rebuildCommit(rev string) string {
	rev = rev[strings.LastIndex(rev, ":")+1:]
	return rev[strings.LastIndex(rev, "/")+1:]
}

// rebuildSnapshot is the digest of the lines <key> <digest>, sorted.
func rebuildSnapshot(m map[string]string) string {
	lines := []string{}
	for _, k := range rebuildKeys(m) {
		lines = append(lines, k+" "+m[k])
	}
	return digest(strings.Join(lines, "\n"))
}

func rebuildStrings(o kube.Object, path ...string) []string {
	list, _ := o.Get(path...).([]any)
	out := []string{}
	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// rebuildLabels is the labels of o, an empty map when it has none.
func rebuildLabels(o kube.Object) map[string]string {
	return rebuildMap(o, "metadata", "labels")
}

// rebuildMap is the string map at path of o, an empty map when it has none.
func rebuildMap(o kube.Object, path ...string) map[string]string {
	m, _ := o.Get(path...).(map[string]any)
	out := map[string]string{}
	for k, v := range m {
		out[k], _ = v.(string)
	}
	return out
}

func rebuildHas(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// rebuildShort is the first line of an error, at most 200 bytes.
func rebuildShort(err error) string {
	s, _, _ := strings.Cut(strings.TrimSpace(err.Error()), "\n")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

func rebuildKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
