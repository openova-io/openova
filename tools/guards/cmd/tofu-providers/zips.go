package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// platforms are what a machine of a Sovereign may be, sorted: a listed package
// holds the zip its authors publish for each, or says why there is none.
var platforms = []string{"linux/amd64", "linux/arm64"}

// zipFact is what a pack's list says of one platform of a package: the size and
// the published SHA-256 of the zip, or the reason why its authors have none.
type zipFact struct {
	platform, sum, none string
	size                int64
}

// The two forms of the line of a platform, below the line of its package.
var (
	platformRE = regexp.MustCompile(`^\s+(linux/(?:amd64|arm64))\s`)
	zipLineRE  = regexp.MustCompile(`^\s+\S+ ([1-9][0-9]*) (sha256:[0-9a-f]{64})$`)
	noneLineRE = regexp.MustCompile(`^\s+\S+ none (\S.*)$`)
)

func parseZipFact(line string) (zipFact, bool) {
	p := platformRE.FindStringSubmatch(line)
	if p == nil {
		return zipFact{}, false
	}
	if m := noneLineRE.FindStringSubmatch(line); m != nil {
		return zipFact{platform: p[1], none: m[1]}, true
	}
	m := zipLineRE.FindStringSubmatch(line)
	if m == nil {
		return zipFact{}, false
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	return zipFact{platform: p[1], size: n, sum: m[2]}, err == nil
}

// zipFacts reads the lines of the platforms in the list file rel of a pack, by
// the source above them. A pack without the file has none.
func zipFacts(root, rel string) (map[string][]zipFact, []string, error) {
	lines, err := readLines(filepath.Join(root, rel))
	if os.IsNotExist(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	out := map[string][]zipFact{}
	var problems []string
	source := ""
	for i, l := range lines {
		switch {
		case strings.TrimSpace(l) == "" || strings.HasPrefix(strings.TrimSpace(l), "#"):
		case !indented(l):
			source, _, _ = strings.Cut(l, " ")
		default:
			f, ok := parseZipFact(l)
			if !ok || source == "" {
				problems = append(problems, fmt.Sprintf("%s:%d: %q is not <platform> <bytes> <sha256: and 64 hex digits> or <platform> none <reason>, below the line of its package; the platforms are %s", rel, i+1, l, strings.Join(platforms, " and ")))
				continue
			}
			out[source] = append(out[source], f)
		}
	}
	return out, problems, nil
}

func indented(line string) bool { return strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") }

// indexDigest is the digest pack gives the package that holds the zips of
// facts: a package's index names each zip by its size and SHA-256 alone.
func indexDigest(facts []zipFact) (string, error) {
	var descs []descriptor
	for _, f := range facts {
		if f.none != "" {
			continue
		}
		_, d, err := target(f.platform, descriptor{MediaType: mtZip, Digest: f.sum, Size: f.size})
		if err != nil {
			return "", err
		}
		descs = append(descs, d)
	}
	b, err := providerIndex(descs)
	return digestOf(b), err
}

// checkZips judges the packages of one list (rules L6 and L7): each names every
// platform once and holds at least one zip, its digest is the index of those
// zips, and a zip of a package that a lock file pins is one whose sum the lock
// file holds: tofu wrote it there from the sums the authors signed.
func checkZips(rel string, entries []entry, facts map[string][]zipFact, lockSums map[string]map[string]bool) ([]string, error) {
	var out []string
	for _, e := range entries {
		name := fmt.Sprintf("%s: %s %s", rel, e.source, e.version)
		fs := facts[e.source]
		var have []string
		zips := 0
		for _, f := range fs {
			have = append(have, f.platform)
			if f.none == "" {
				zips++
				if sums := lockSums[e.source]; len(sums) > 0 && !sums[strings.TrimPrefix(f.sum, "sha256:")] {
					out = append(out, fmt.Sprintf("%s: the lock file holds no published sum %s for %s", name, f.sum, f.platform))
				}
			}
		}
		slices.Sort(have)
		if !slices.Equal(have, platforms) || zips == 0 {
			out = append(out, fmt.Sprintf("%s names the platforms %q; it needs one line for each of %q, and a zip for at least one", name, have, platforms))
			continue
		}
		d, err := indexDigest(fs)
		if err != nil {
			return nil, err
		}
		if d != e.digest {
			out = append(out, fmt.Sprintf("%s has the digest %s; the index of its zips is %s", name, e.digest, d))
		}
	}
	return out, nil
}

var lockHashRE = regexp.MustCompile(`^\s*"zh:([0-9a-f]{64})"`)

// addLockSums adds to sums the zh hashes of each provider block of a lock file:
// the published SHA-256 of the zip of every platform.
func addLockSums(root, rel string, sums map[string]map[string]bool) error {
	b, err := os.ReadFile(filepath.Clean(filepath.Join(root, rel)))
	if err != nil {
		return err
	}
	cur := ""
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	for sc.Scan() {
		if m := lockProviderRE.FindStringSubmatch(sc.Text()); m != nil {
			cur = normalize(m[1])
		} else if m := lockHashRE.FindStringSubmatch(sc.Text()); m != nil && cur != "" {
			if sums[cur] == nil {
				sums[cur] = map[string]bool{}
			}
			sums[cur][m[1]] = true
		}
	}
	return sc.Err()
}

// zipLines is what the workflow fetches: for each listed package, sorted, one
// line "<source> <version> <platform> <bytes> <sum>" per zip.
func zipLines(root string) ([]string, []string, error) {
	packs, err := readPacks(root)
	if err != nil {
		return nil, nil, err
	}
	lists, problems, err := packLists(root, packs)
	if err != nil || len(problems) > 0 {
		return nil, problems, err
	}
	seen := map[string]bool{}
	var out []string
	for _, p := range packs {
		rel := p.dir + "/" + packListName
		facts, more, err := zipFacts(root, rel)
		if err != nil || len(more) > 0 {
			return nil, more, err
		}
		for _, e := range lists[rel] {
			for _, f := range facts[e.source] {
				l := fmt.Sprintf("%s %s %s %d %s", e.source, e.version, f.platform, f.size, f.sum)
				if f.none == "" && !seen[l] {
					seen[l] = true
					out = append(out, l)
				}
			}
		}
	}
	slices.Sort(out)
	return out, nil, nil
}

// extends reports whether the index in the file next holds every manifest of
// the index in the file have, descriptor for descriptor, and more: only then
// may the tag of a published package move from have to next. A machine that the
// package served before is served the same bytes after it.
func extends(have, next string) (bool, error) {
	read := func(file string) ([]string, error) {
		b, err := os.ReadFile(filepath.Clean(file))
		if err != nil {
			return nil, err
		}
		var m manifest
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		if m.MediaType != mtIndex || m.ArtifactType != atProvider || len(m.Manifests) == 0 {
			return nil, fmt.Errorf("%s is not the index of an OpenTofu provider", file)
		}
		var out []string
		for _, d := range m.Manifests {
			one, err := json.Marshal(d)
			if err != nil {
				return nil, err
			}
			out = append(out, string(one))
		}
		return out, nil
	}
	old, err := read(have)
	if err != nil {
		return false, err
	}
	all, err := read(next)
	if err != nil {
		return false, err
	}
	for _, d := range old {
		if !slices.Contains(all, d) {
			return false, nil
		}
	}
	return len(all) > len(old), nil
}
