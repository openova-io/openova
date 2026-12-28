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
// instance now does not start without that Secret, so the Secret must come into
// the namespace: the release renders it, or the kit's copy source names the
// namespace.
//
// The test pair of the QA fixtures (exempt and fixedName name its template) is
// judged on its image and its variables only: its replica half has no backup, and
// a Job of the fixture writes its login when the in-cluster store exists.

const testPair = "qa-fixtures" // its label openova.io/managed-by

const loginSource = "clusters/_template/bootstrap-secrets/object-storage.yaml"

var (
	copiesTo    = regexp.MustCompile(`(?m)^\s*reflector\.v1\.k8s\.emberstack\.com/reflection-auto-namespaces:\s*"([^"]*)"\s*$`)
	sourceName  = regexp.MustCompile(`(?m)^metadata:\n  name:\s*([a-z0-9-]+)\s*$`)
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
	Spec json.RawMessage `json:"spec"`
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
				Name     string            `json:"name"`
				Items    []json.RawMessage `json:"items"`
				Optional bool              `json:"optional"`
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

// judgeCluster returns what one rendered Cluster misses. comes says that a
// Secret reaches the Cluster's namespace, test that it is of the test pair.
func judgeCluster(s clusterSpec, test bool, comes func(string) bool) (out []string) {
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
		if !comes(name) {
			out = append(out, "its login Secret "+name+" never comes into its namespace: the release does not render it and "+loginSource+" does not copy it there, so no instance starts")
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

func checkRender(root, dir string) (clusters int, findings []string, err error) {
	raw, err := os.ReadFile(filepath.Join(root, loginSource)) // #nosec G304 -- a file of the tree
	if err != nil {
		return 0, nil, err
	}
	text := lineNote.ReplaceAllString(string(raw), "")
	name, to := sourceName.FindStringSubmatch(text), copiesTo.FindStringSubmatch(text)
	if name == nil || to == nil {
		return 0, nil, fmt.Errorf("%s: no name or no annotation reflection-auto-namespaces", loginSource)
	}
	copies := strings.Split(to[1], ",")
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		return 0, nil, err
	}
	if len(files) == 0 {
		return 0, nil, fmt.Errorf("%s holds no release render (*.jsonl)", dir)
	}
	sort.Strings(files)
	for _, file := range files {
		objects, err := readRender(file)
		if err != nil {
			return 0, nil, err
		}
		own := map[string]bool{}
		for _, o := range objects {
			if o.Kind == "Secret" {
				own[o.Metadata.Namespace+"/"+o.Metadata.Name] = true
			}
		}
		for _, o := range objects {
			if o.Kind != "Cluster" || !strings.HasPrefix(o.APIVersion, "postgresql.cnpg.io/") {
				continue
			}
			at := o.Metadata.Namespace + "/" + o.Metadata.Name
			var s clusterSpec
			if err := json.Unmarshal(o.Spec, &s); err != nil {
				return 0, nil, fmt.Errorf("%s: Cluster %s: %v", file, at, err)
			}
			clusters++
			for _, f := range judgeCluster(s, o.Metadata.Labels["openova.io/managed-by"] == testPair, func(secret string) bool {
				return own[o.Metadata.Namespace+"/"+secret] || (secret == name[1] && slices.Contains(copies, o.Metadata.Namespace))
			}) {
				if f = "Cluster " + at + ": " + f; !slices.Contains(findings, f) {
					findings = append(findings, f)
				}
			}
		}
	}
	if clusters == 0 {
		return 0, nil, errors.New("the render holds no CloudNativePG Cluster")
	}
	return clusters, findings, nil
}

func runRender(root, dir string, out, errw io.Writer) int {
	clusters, findings, err := checkRender(root, dir)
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
	_, _ = fmt.Fprintf(out, "cnpg-backup: each of the %d rendered Clusters of the kit archives with the checksum settings, waits for a login that reaches it and has a pinned image\n", clusters)
	return 0
}
