package suite

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// s10Variables is the variables document of the region that holds s10Dir.
var s10Variables = strings.TrimSuffix(s10Dir, "infrastructure/nodepools/") + "root/sovereign-variables.yaml"

// s10BoundsLine is the line of a pool file of s10World with its bounds.
var s10BoundsLine = regexp.MustCompile(`(?m)^  bounds: (\d+) to (\d+)$`)

// s10Need is the load of steps 7 to 10 and the region's node autoscaler: it
// brings the machines of a pool with bounds to the number the load needs.
type s10Need struct {
	noGrow, noShrink bool // the autoscaler does not add, or not remove, a machine
	noImage          bool
	drains           int  // DELETE finds nodes of the pool this many times
	rewrites         bool // the autoscaler writes its count into the pool's file

	load       bool
	namespaces []string // those that stand
	sizes      []int    // the numbers of machines the load asked for
}

// file is the pool with bounds on main: its path, "" without one.
func (n *s10Need) file(s *s10World) string {
	for path, f := range s.files {
		if s10BoundsLine.MatchString(f.content) {
			return path
		}
	}
	return ""
}

func (n *s10Need) scaled(s *s10World) bool { return n.file(s) != "" }

// size brings the pool to want machines.
func (n *s10Need) size(s *s10World, want int) {
	n.sizes = append(n.sizes, want)
	if (want > len(s.machines) && n.noGrow) || (want < len(s.machines) && n.noShrink) {
		return
	}
	for len(s.machines) > want {
		s.machines = s.machines[:len(s.machines)-1]
	}
	for len(s.machines) < want {
		s.uids++
		s.machines = append(s.machines, cldG04Node{name: fmt.Sprintf("ip-10-0-0-%d", s.uids), uid: fmt.Sprintf("u-pool-%d", s.uids), pool: s.named, ready: true})
	}
	if n.rewrites {
		path := n.file(s)
		s.files[path] = g04File{sha: s.files[path].sha, content: g04ReplicasLine.ReplaceAllString(s.files[path].content, fmt.Sprintf("  replicas: %d", want+1))}
	}
}

// kubectl answers the calls of the load; done is false for every other call.
func (n *s10Need) kubectl(s *s10World, stdin io.Reader, args []string) (out []byte, done bool, err error) {
	joined := strings.Join(args, " ")
	switch {
	case strings.HasPrefix(joined, "-n kyverno get deploy -o jsonpath="):
		if n.noImage {
			return nil, true, nil
		}
		return []byte("registry.example/engine:v1\n"), true, nil
	case strings.HasPrefix(joined, "create namespace "):
		n.namespaces = append(n.namespaces, args[2])
		return nil, true, nil
	case strings.HasPrefix(joined, "delete namespace "):
		if len(n.namespaces) != 1 || n.namespaces[0] != args[2] {
			s.t.Errorf("%s of the namespaces %q", joined, n.namespaces)
		}
		n.namespaces = nil
		return nil, true, nil
	case strings.HasSuffix(joined, " apply -f -"):
		var o map[string]any
		if err := json.NewDecoder(stdin).Decode(&o); err != nil {
			s.t.Errorf("the load is not JSON: %v", err)
		}
		load := kube.Object(o)
		pod := kube.Object(load.Get("spec", "template", "spec").(map[string]any))
		selector, _ := pod.Get("nodeSelector").(map[string]any)
		apart, _ := pod.Get("affinity", "podAntiAffinity", "requiredDuringSchedulingIgnoredDuringExecution").([]any)
		if len(n.namespaces) != 1 || load.Namespace() != n.namespaces[0] || load.Get("spec", "replicas") != float64(1) || selector[cldG04PoolLabel] != s.named || len(apart) != 1 {
			s.t.Errorf("the load %v in the namespaces %q; want one Pod, apart from its like, on the pool %s", o, n.namespaces, s.named)
		}
		n.load = true
		n.size(s, 1)
		return nil, true, nil
	case strings.HasSuffix(joined, " scale deployment scale-by-need --replicas=2"):
		n.size(s, 2)
		return nil, true, nil
	case strings.HasSuffix(joined, " delete deployment scale-by-need"):
		n.load = false
		n.size(s, 0)
		return nil, true, nil
	}
	return nil, false, nil
}

func TestSOVG10ByNeed(t *testing.T) {
	const wait = "timed out after 100ms; last observed: "
	fixed := "create update update delete"
	all := fixed + " create update delete"
	rows := []struct {
		name    string
		world   func(s *s10World)
		want    string
		errs    []string
		commits string
		sizes   string
		left    int // the files left on main
	}{
		{name: "none, one, two, none", want: "PPPPPPPPPP", commits: all, sizes: "[1 2 0]"},
		{name: "the nodes are drained before the removal", world: func(s *s10World) { s.need.drains = 3 }, want: "PPPPPPPPPP", commits: all, sizes: "[1 2 0]"},
		{name: "the nodes never go", world: func(s *s10World) { s.need.drains = 1 << 30 }, want: "PPPPPPPPPF", commits: fixed + " create update", sizes: "[1 2 0]", left: 1,
			errs: []string{wait, "pool-not-empty"}},
		{name: "the commit turns the autoscaler on", world: func(s *s10World) { s.bad, s.badPut = "variables", 4 }, want: "PPPPPPPPPP", commits: all, sizes: "[1 2 0]"},
		{name: "the commit writes another file", world: func(s *s10World) { s.bad, s.badPut = "paths", 4 }, want: "PPPPPPFSSP", commits: all, sizes: "[]",
			errs: []string{"other.yaml\"]; want a commit of " + s10Dir}},
		{name: "bounds refused", world: func(s *s10World) { s.bad, s.badPut = "status", 4 }, want: "PPPPPPFSSP", commits: fixed, sizes: "[]",
			errs: []string{" with 0 replicas between 0 and 2 answered HTTP 500"}},
		{name: "the fixed pool failed", world: func(s *s10World) { s.bad, s.badPut = "status", 2 }, want: "PPFSSPPPPP", commits: "create update delete create update delete", sizes: "[1 2 0]",
			errs: []string{" with 2 replicas answered HTTP 500"}},
		{name: "no image", world: func(s *s10World) { s.need.noImage = true }, want: "PPPPPPPFSP", commits: all, sizes: "[]",
			errs: []string{"the load has no image"}},
		{name: "the pool does not grow", world: func(s *s10World) { s.need.noGrow = true }, want: "PPPPPPPFSP", commits: all, sizes: "[1]",
			errs: []string{wait, "; the pool has 0 nodes ["}},
		{name: "the pool does not shrink", world: func(s *s10World) { s.need.noShrink = true }, want: "PPPPPPPPFP", commits: all, sizes: "[1 2 0]",
			errs: []string{wait, "; the pool has 2 nodes ["}},
		{name: "the count written to Git", world: func(s *s10World) { s.need.rewrites = true }, want: "PPPPPPPPFP", commits: all, sizes: "[1 2 0]",
			errs: []string{", 1 replicas of ", " between 0 and 2; want the pool s10-150405-", ", 0 replicas between 0 and 2"}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			s := newS10World(t, "huawei")
			s.bounds = true
			if row.world != nil {
				row.world(s)
			}
			srv := httptest.NewServer(s)
			defer srv.Close()
			r := runCheck(t, "sov-g10", s10Check(s), &CheckContext{API: api.New(srv.URL, "s")})
			s.mu.Lock()
			defer s.mu.Unlock()
			got, _ := g04Statuses(r)
			failed := strings.Join(failedSteps(r), "\n")
			if got != row.want {
				t.Fatalf("steps %s; want %s; failed %s", got, row.want, failed)
			}
			rest := failed
			for _, part := range row.errs {
				_, after, found := strings.Cut(rest, part)
				if !found {
					t.Errorf("failed steps %q; want %q", failed, part)
				}
				rest = after
			}
			ops, sizes := []string{}, fmt.Sprint(append([]int{}, s.need.sizes...))
			for _, c := range s.commits {
				ops = append(ops, c.operation)
			}
			if strings.Join(ops, " ") != row.commits || sizes != row.sizes {
				t.Errorf("commits %q, sizes %s; want %q, %s", ops, sizes, row.commits, row.sizes)
			}
			if len(s.files) != row.left || len(s.machines) != 0 || len(s.need.namespaces) != 0 {
				t.Errorf("left behind: files %v, machines %v, namespaces %q", s.files, s.machines, s.need.namespaces)
			}
			if last := s.commits[len(s.commits)-1]; row.left == 0 && row.commits != fixed && !regexp.MustCompile(`/s10-150405-[0-9a-f]{4}-b\.yaml$`).MatchString(last.path) {
				t.Errorf("the last commit removes %s; want the pool with bounds", last.path)
			}
		})
	}
}

// TestSOVG10BoundsRoute: the steps of a pool with bounds are of the packs whose
// pools take them; another pack's run has the six steps of a fixed pool.
func TestSOVG10BoundsRoute(t *testing.T) {
	s := newS10World(t, "huawei")
	srv := httptest.NewServer(http.HandlerFunc(s.ServeHTTP))
	defer srv.Close()
	r := runCheck(t, "sov-g10", s10Check(s), &CheckContext{API: api.New(srv.URL, "s")})
	if got, _ := g04Statuses(r); got != "PPPPPP" || len(s.need.sizes) != 0 {
		t.Errorf("steps %s, sizes %v; want the six steps of a fixed pool", got, s.need.sizes)
	}
}
