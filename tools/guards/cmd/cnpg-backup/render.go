package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// The render mode judges what a fresh install applies: every CloudNativePG
// Cluster in the render of the kit has a backup section, both checksum
// variables, a pinned image, and waits for the login Secret of its store. An
// instance now does not start without that Secret, nor without the key it mounts,
// so both must come into the namespace: the release renders the Secret, or the
// kit's copy source names the namespace, and the Secret holds every key that the
// volume mounts or the archiver's login names.
//
// The test pair of the QA fixtures (exempt and fixedName name its template) is
// judged on its image and its variables only: its replica half has no backup, and
// a Job of the fixture writes its login when the in-cluster store exists.
//
// The databases of a two-region Sovereign are a pair, one half in each region,
// and only a render with the pair switched on holds them. Each region renders its
// own half, so the render must hold both halves of every pair it names: without
// one, the databases of that region were not judged and that is a finding; a
// render without any pair judged none of them and is an error.

const testPair = "qa-fixtures" // its label openova.io/managed-by

// The labels by which a chart marks the half of a pair, and their two roles.
const (
	pairLabel = "catalyst.openova.io/cnpg-pair"
	roleLabel = "openova.io/cnpg-role"
)

var pairRoles = []string{"primary", "replica"}

const loginSource = "clusters/_template/bootstrap-secrets/object-storage.yaml"

var (
	copiesTo    = regexp.MustCompile(`(?m)^\s*reflector\.v1\.k8s\.emberstack\.com/reflection-auto-namespaces:\s*"([^"]*)"\s*$`)
	sourceName  = regexp.MustCompile(`(?m)^metadata:\n  name:\s*([a-z0-9-]+)\s*$`)
	dataBlock   = regexp.MustCompile(`(?m)^(?:data|stringData):[ \t]*\n((?:[ \t]+.*\n?|[ \t]*\n)*)`)
	dataKey     = regexp.MustCompile(`(?m)^  ["']?([A-Za-z0-9._-]+)["']?:`)
	pinnedImage = regexp.MustCompile(`(:[0-9]+\.[0-9][A-Za-z0-9._-]*|@sha256:[0-9a-f]{64})$`)
)

type secretKey struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

type rendered struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name      string            `json:"name"`
		Namespace string            `json:"namespace"`
		Labels    map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec       json.RawMessage            `json:"spec"`
	Data       map[string]json.RawMessage `json:"data"`
	StringData map[string]json.RawMessage `json:"stringData"`
}

type clusterSpec struct {
	ImageName string `json:"imageName"`
	Env       []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"env"`
	Projected struct {
		Sources []struct {
			Secret *struct {
				Name     string      `json:"name"`
				Items    []secretKey `json:"items"`
				Optional bool        `json:"optional"`
			} `json:"secret"`
		} `json:"sources"`
	} `json:"projectedVolumeTemplate"`
	Backup *struct {
		Store *struct {
			Credentials map[string]json.RawMessage `json:"s3Credentials"`
		} `json:"barmanObjectStore"`
	} `json:"backup"`
}

// logins returns the names of the Secrets the archiver takes its login from.
func (s clusterSpec) logins() (names []string) {
	for _, raw := range s.Backup.Store.Credentials {
		var k secretKey
		if json.Unmarshal(raw, &k) == nil && k.Name != "" && !slices.Contains(names, k.Name) {
			names = append(names, k.Name)
		}
	}
	sort.Strings(names)
	return names
}

func (s clusterSpec) waitsFor(name string) bool {
	for _, src := range s.Projected.Sources {
		if src.Secret != nil && src.Secret.Name == name && !src.Secret.Optional && len(src.Secret.Items) > 0 {
			return true
		}
	}
	return false
}

// keysOf returns the keys the Cluster needs in the Secret name: those a volume
// mounts and those the archiver's login names.
func (s clusterSpec) keysOf(name string) (keys []string) {
	add := func(k string) {
		if k != "" && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	for _, src := range s.Projected.Sources {
		if src.Secret != nil && src.Secret.Name == name && !src.Secret.Optional {
			for _, item := range src.Secret.Items {
				add(item.Key)
			}
		}
	}
	for _, raw := range s.Backup.Store.Credentials {
		var k secretKey
		if json.Unmarshal(raw, &k) == nil && k.Name == name {
			add(k.Key)
		}
	}
	sort.Strings(keys)
	return keys
}

// judgeCluster returns what one rendered Cluster misses. comes returns the keys
// of a Secret that reaches the Cluster's namespace, and false for one that never
// does; test says that the Cluster is of the test pair.
func judgeCluster(s clusterSpec, test bool, comes func(string) (map[string]bool, bool)) (out []string) {
	if !pinnedImage.MatchString(s.ImageName) {
		out = append(out, fmt.Sprintf("the image %q is not pinned: name a minor version or a digest", s.ImageName))
	}
	if s.Backup == nil || s.Backup.Store == nil {
		if test {
			return out
		}
		return append(out, "no backup section: a fresh install has no archive of this database")
	}
	for _, name := range []string{"AWS_REQUEST_CHECKSUM_CALCULATION", "AWS_RESPONSE_CHECKSUM_VALIDATION"} {
		set := false
		for _, e := range s.Env {
			set = set || (e.Name == name && e.Value == "when_required")
		}
		if !set {
			out = append(out, "archives without "+name+"=when_required in its env")
		}
	}
	if test {
		return out
	}
	logins := s.logins()
	if len(logins) == 0 {
		out = append(out, "the backup section names no login Secret")
	}
	for _, name := range logins {
		if !s.waitsFor(name) {
			out = append(out, "does not wait for its login Secret "+name+": "+waitHint)
		}
		has, ok := comes(name)
		if !ok {
			out = append(out, "its login Secret "+name+" never comes into its namespace: the release does not render it and "+loginSource+" does not copy it there, so no instance starts")
			continue
		}
		for _, key := range s.keysOf(name) {
			if !has[key] {
				out = append(out, "its login Secret "+name+" comes without the key "+key+": an instance that mounts it does not start, and without it no archive works")
			}
		}
	}
	return out
}

func readRender(file string) (objects []rendered, err error) {
	parts := strings.Split(strings.TrimSuffix(filepath.Base(file), ".jsonl"), ".")
	if len(parts) < 3 {
		return nil, fmt.Errorf("%s: the name is not <n>.<chart>.<namespace>.jsonl", file)
	}
	fh, err := os.Open(file) // #nosec G304 -- the path is the guard's own input
	if err != nil {
		return nil, err
	}
	defer func() { _ = fh.Close() }()
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line == "null" {
			continue
		}
		var o rendered
		if err := json.Unmarshal([]byte(line), &o); err != nil {
			return nil, fmt.Errorf("%s:%d: not a JSON object: %v", file, n, err)
		}
		if o.Metadata.Namespace == "" {
			o.Metadata.Namespace = parts[len(parts)-1]
		}
		objects = append(objects, o)
	}
	return objects, sc.Err()
}

// judgePairs returns a finding for each pair the render holds one half of. halves
// is keyed by <namespace>/<pair>, then by the role of the half.
func judgePairs(halves map[string]map[string]bool) (findings []string) {
	for pair, roles := range halves {
		for _, role := range pairRoles {
			if !roles[role] {
				findings = append(findings, "database pair "+pair+": the render holds no "+role+" half, so the database of that region was not judged: render the kit with the pair on for both regions (the value sets of scripts/check-freshprov-image-registry.sh)")
			}
		}
	}
	sort.Strings(findings)
	return findings
}

// checkRender returns the number of Clusters it judged, how many of them are of
// the test pair, and the findings.
func checkRender(root, dir string) (clusters, pair int, findings []string, err error) {
	halves := map[string]map[string]bool{}
	raw, err := os.ReadFile(filepath.Join(root, loginSource)) // #nosec G304 -- a file of the tree
	if err != nil {
		return 0, 0, nil, err
	}
	text := lineNote.ReplaceAllString(string(raw), "")
	name, to := sourceName.FindStringSubmatch(text), copiesTo.FindStringSubmatch(text)
	if name == nil || to == nil {
		return 0, 0, nil, fmt.Errorf("%s: no name or no annotation reflection-auto-namespaces", loginSource)
	}
	copies, copied := strings.Split(to[1], ","), map[string]bool{}
	if block := dataBlock.FindStringSubmatch(text); block != nil {
		for _, m := range dataKey.FindAllStringSubmatch(block[1], -1) {
			copied[m[1]] = true
		}
	}
	if len(copied) == 0 {
		return 0, 0, nil, fmt.Errorf("%s: no key under data", loginSource)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return 0, 0, nil, err
	}
	if len(files) == 0 {
		return 0, 0, nil, fmt.Errorf("%s holds no release render (*.jsonl)", dir)
	}
	sort.Strings(files)
	for _, file := range files {
		objects, err := readRender(file)
		if err != nil {
			return 0, 0, nil, err
		}
		own := map[string]map[string]bool{}
		for _, o := range objects {
			if o.Kind != "Secret" {
				continue
			}
			keys := map[string]bool{}
			for _, data := range []map[string]json.RawMessage{o.Data, o.StringData} {
				for k := range data {
					keys[k] = true
				}
			}
			own[o.Metadata.Namespace+"/"+o.Metadata.Name] = keys
		}
		for _, o := range objects {
			if o.Kind != "Cluster" || !strings.HasPrefix(o.APIVersion, "postgresql.cnpg.io/") {
				continue
			}
			at := o.Metadata.Namespace + "/" + o.Metadata.Name
			var s clusterSpec
			if err := json.Unmarshal(o.Spec, &s); err != nil {
				return 0, 0, nil, fmt.Errorf("%s: Cluster %s: %v", file, at, err)
			}
			clusters++
			test := o.Metadata.Labels["openova.io/managed-by"] == testPair
			if name := o.Metadata.Labels[pairLabel]; test {
				pair++
			} else if name != "" {
				name = o.Metadata.Namespace + "/" + name
				if halves[name] == nil {
					halves[name] = map[string]bool{}
				}
				halves[name][o.Metadata.Labels[roleLabel]] = true
			}
			for _, f := range judgeCluster(s, test, func(secret string) (map[string]bool, bool) {
				if keys, ok := own[o.Metadata.Namespace+"/"+secret]; ok {
					return keys, true
				}
				return copied, secret == name[1] && slices.Contains(copies, o.Metadata.Namespace)
			}) {
				if f = "Cluster " + at + ": " + f; !slices.Contains(findings, f) {
					findings = append(findings, f)
				}
			}
		}
	}
	if clusters == 0 {
		return 0, 0, nil, errors.New("the render holds no CloudNativePG Cluster")
	}
	if len(halves) == 0 {
		return 0, 0, nil, errors.New("the render holds no database of a two-region pair: no value set switches the pair on")
	}
	return clusters, pair, append(findings, judgePairs(halves)...), nil
}

func runRender(root, dir string, out, errw io.Writer) int {
	clusters, pair, findings, err := checkRender(root, dir)
	if err != nil {
		_, _ = fmt.Fprintln(errw, "cnpg-backup: nothing was judged:", err)
		return 2
	}
	for _, f := range findings {
		_, _ = fmt.Fprintln(out, "FAIL", f)
	}
	if len(findings) > 0 {
		_, _ = fmt.Fprintf(out, "cnpg-backup: %d findings (%d rendered Clusters)\n", len(findings), clusters)
		return 1
	}
	_, _ = fmt.Fprintf(out, "cnpg-backup: each of the %d rendered Clusters of the kit, both halves of every pair among them, has a pinned image; %d archive with the checksum settings and wait for a login that reaches them with its keys, %d of the test pair are judged on image and settings only\n", clusters, clusters-pair, pair)
	return 0
}
