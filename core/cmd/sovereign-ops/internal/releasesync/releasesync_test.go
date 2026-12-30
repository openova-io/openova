package releasesync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/closure"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// fakeClosure is the origin and the region's registry of a test: Copy marks a
// release as copied and verified, and MoveChannel, like closure-copy, moves a
// tag only to a release that is verified on the region's registry.
type fakeClosure struct {
	rel                                 *release.Release
	readErr, localErr, copyErr, moveErr error
	calls                               []string
	copied                              map[string]bool
	tags                                map[string]string
	platforms                           []string // what Copy and MoveChannel were told of the nodes
}

func newFake(rel *release.Release) *fakeClosure {
	return &fakeClosure{rel: rel, copied: map[string]bool{}, tags: map[string]string{"stable": "0.0.1"}}
}

func (f *fakeClosure) Read(_ context.Context, channel string) (*release.Release, error) {
	f.calls = append(f.calls, "read "+channel)
	if f.readErr != nil {
		return nil, f.readErr
	}
	return f.rel, nil
}

// Local names the release of the region's channel tag; a tag the map lacks
// does not exist.
func (f *fakeClosure) Local(_ context.Context, channel string) (string, bool, error) {
	f.calls = append(f.calls, "local "+channel)
	if f.localErr != nil {
		return "", false, f.localErr
	}
	v, ok := f.tags[channel]
	return v, ok, nil
}

func (f *fakeClosure) Copy(_ context.Context, v string, platforms []string) error {
	f.platforms = append(f.platforms, strings.Join(platforms, ","))
	f.calls = append(f.calls, "copy "+v)
	if f.copyErr != nil {
		return f.copyErr
	}
	f.copied[v] = true
	return nil
}

func (f *fakeClosure) MoveChannel(_ context.Context, v, channel string, platforms []string) error {
	f.platforms = append(f.platforms, strings.Join(platforms, ","))
	f.calls = append(f.calls, "move "+v+" "+channel)
	if f.moveErr != nil {
		return f.moveErr
	}
	if !f.copied[v] {
		return errors.New("the release " + v + " is not verified on the region's registry")
	}
	f.tags[channel] = v
	return nil
}

type fakeCluster struct {
	nodes []Node
	err   error
	reads int
}

func (f *fakeCluster) Nodes(context.Context) ([]Node, error) {
	f.reads++
	return f.nodes, f.err
}

// The copy and the move are told the platforms of the nodes that are there at
// that moment, so an image without the platform of a node that joined since the
// last copy is seen.
func TestHandsOnThePlatformsOfTheNodes(t *testing.T) {
	cl := newFake(rel002())
	k := &fakeCluster{nodes: []Node{{"a", "v1.31.4+k3s1", "linux/arm64"}, {"b", "v1.31.4+k3s1", "linux/amd64"}, {"c", "v1.31.4+k3s1", "linux/arm64"}}}
	if ev, err := Run(context.Background(), local("true"), cl, k, io.Discard); err != nil {
		t.Fatal(ev, err)
	}
	if want := []string{"linux/amd64,linux/arm64", "linux/amd64,linux/arm64"}; !slices.Equal(cl.platforms, want) {
		t.Errorf("told %q, want %q", cl.platforms, want)
	}
}

// rel002 is the release 0.0.2 of the channel stable, which takes an upgrade
// from 0.0.1.
func rel002() *release.Release {
	return &release.Release{SchemaVersion: "1", Version: "0.0.2", Channel: "stable", UpgradeFrom: []string{">=0.0.1 <0.0.2"},
		Kubernetes: release.Kubernetes{Minimum: "v1.30.0", Maximum: "v1.33.9"},
		Kit:        release.Kit{Path: "openova-io/release/kit", Digest: "sha256:" + strings.Repeat("a", 64)},
		Artifacts:  []release.Artifact{{Path: "openova-io/catalyst-api", Digest: "sha256:" + strings.Repeat("b", 64), Kind: "image"}}}
}

func cluster() *fakeCluster {
	return &fakeCluster{nodes: []Node{{Name: "n1", Kubelet: "v1.31.4+k3s1"}, {Name: "n2", Kubelet: "v1.31.4+k3s1"}}}
}

func local(auto string) Config {
	return Config{Consume: "local", Origin: "registry.origin.example", Channel: "stable", Auto: auto, Running: "0.0.1"}
}

// mustRefuse asserts a run that refused: success, one evidence line that
// starts with refused: and names want, the same line on the log, and no copy.
func mustRefuse(t *testing.T, ev []string, err error, log string, f *fakeClosure, want string) {
	t.Helper()
	if err != nil {
		t.Fatalf("a refusal is a run that succeeds, got %v", err)
	}
	if len(ev) != 1 || !strings.HasPrefix(ev[0], "refused: ") || !strings.Contains(ev[0], want) {
		t.Fatalf("evidence %q, want one refusal naming %q", ev, want)
	}
	if !strings.Contains(log, ev[0]) {
		t.Fatalf("log %q does not hold the refusal", log)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "copy") || strings.HasPrefix(c, "move") {
			t.Fatalf("a refused release was copied or tagged: %q", f.calls)
		}
	}
	if f.tags["stable"] != "0.0.1" {
		t.Fatalf("the channel tag moved to %q", f.tags["stable"])
	}
}

func TestRefusesDowngrade(t *testing.T) {
	for _, tc := range []struct{ name, next, running string }{
		{"a lower version", "0.0.2", "0.0.3"},
		{"a lower major", "1.9.9", "2.0.0"},
		{"the pre-release of the running version", "0.0.2-rc.1", "0.0.2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := rel002()
			r.Version, r.UpgradeFrom = tc.next, []string{">=0.0.0"}
			f, k, log := newFake(r), cluster(), &bytes.Buffer{}
			c := local("true")
			c.Running = tc.running
			ev, err := Run(context.Background(), c, f, k, log)
			mustRefuse(t, ev, err, log.String(), f, "is lower than the running version "+tc.running)
			if k.reads != 0 {
				t.Fatalf("a refused version read the nodes")
			}
		})
	}
}

func TestRefusesOutsideUpgradeFrom(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ranges []string
	}{
		{"a range above the running version", []string{">=0.0.5 <0.1.0"}},
		{"an empty list", nil},
		{"a range that does not parse", []string{"~0.0.1"}},
		{"an exact other version", []string{"0.0.0", "=0.0.3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := rel002()
			r.UpgradeFrom = tc.ranges
			f, log := newFake(r), &bytes.Buffer{}
			ev, err := Run(context.Background(), local("true"), f, cluster(), log)
			mustRefuse(t, ev, err, log.String(), f, "the running version 0.0.1 is in none of these ranges")
		})
	}
}

func TestTagMovesOnlyAfterVerify(t *testing.T) {
	t.Run("0.0.2 after 0.0.1", func(t *testing.T) {
		f := newFake(rel002())
		ev, err := Run(context.Background(), local("true"), f, cluster(), &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"read stable", "local stable", "copy 0.0.2", "move 0.0.2 stable"}; !reflect.DeepEqual(f.calls, want) {
			t.Fatalf("calls %q, want %q", f.calls, want)
		}
		if f.tags["stable"] != "0.0.2" || len(ev) != 2 || !strings.Contains(ev[1], "moved the channel tag stable") {
			t.Fatalf("tag %q, evidence %q", f.tags["stable"], ev)
		}
	})
	t.Run("a failed copy moves no tag", func(t *testing.T) {
		f := newFake(rel002())
		f.copyErr = ops.Transient(errors.New("blob upload: connection reset"))
		ev, err := Run(context.Background(), local("true"), f, cluster(), &bytes.Buffer{})
		if !errors.Is(err, ops.ErrTransient) || ev != nil {
			t.Fatalf("err %v evidence %q, want the transient copy failure", err, ev)
		}
		if want := []string{"read stable", "local stable", "copy 0.0.2"}; !reflect.DeepEqual(f.calls, want) || f.tags["stable"] != "0.0.1" {
			t.Fatalf("calls %q tag %q", f.calls, f.tags["stable"])
		}
	})
	t.Run("a failed move is a failed run", func(t *testing.T) {
		f := newFake(rel002())
		f.moveErr = errors.New("verify: digest mismatch")
		if ev, err := Run(context.Background(), local("true"), f, cluster(), &bytes.Buffer{}); err == nil || ev != nil {
			t.Fatalf("err %v evidence %q", err, ev)
		}
		if f.tags["stable"] != "0.0.1" {
			t.Fatalf("tag %q", f.tags["stable"])
		}
	})
}

func TestNoOpWhileOrigin(t *testing.T) {
	for _, c := range []Config{
		{Consume: "origin", Origin: "registry.origin.example", Channel: "stable", Auto: "true", Running: "0.0.1"},
		{Consume: "origin"},
	} {
		f, k := newFake(rel002()), cluster()
		ev, err := Run(context.Background(), c, f, k, &bytes.Buffer{})
		if err != nil || len(ev) != 1 || strings.HasPrefix(ev[0], "refused") {
			t.Fatalf("%+v: evidence %q err %v", c, ev, err)
		}
		if len(f.calls) != 0 || k.reads != 0 {
			t.Fatalf("%+v: an idle run read or copied: %q", c, f.calls)
		}
	}
}

// Offline media: with no origin a run takes the release a bundle loaded into
// the region's registry, under the same checks as one from the origin.
func TestOfflineBundle(t *testing.T) {
	offline := func() Config {
		c := local("true")
		c.Origin = ""
		return c
	}
	t.Run("no bundle loaded is nothing to do", func(t *testing.T) {
		f, k, log := newFake(rel002()), cluster(), &bytes.Buffer{}
		f.readErr = fmt.Errorf("the region's registry holds no release of the channel stable: %w", closure.ErrNoRelease)
		ev, err := Run(context.Background(), offline(), f, k, log)
		want := "nothing to do: no offline bundle loaded a release of the channel stable into the region's registry"
		if err != nil || !reflect.DeepEqual(ev, []string{want}) || log.String() != "release-sync: "+want+"\n" {
			t.Fatalf("evidence %q log %q err %v", ev, log.String(), err)
		}
		if !reflect.DeepEqual(f.calls, []string{"read stable"}) || k.reads != 0 {
			t.Fatalf("calls %q node reads %d", f.calls, k.reads)
		}
	})
	t.Run("a loaded release is verified and the tag moved", func(t *testing.T) {
		f := newFake(rel002())
		ev, err := Run(context.Background(), offline(), f, cluster(), &bytes.Buffer{})
		if err != nil || !reflect.DeepEqual(ev, []string{"verified the release 0.0.2 of the channel stable, which an offline bundle loaded, in the region's registry",
			"moved the channel tag stable of the region's registry to the release 0.0.2"}) {
			t.Fatalf("evidence %q err %v", ev, err)
		}
		if want := []string{"read stable", "local stable", "copy 0.0.2", "move 0.0.2 stable"}; !reflect.DeepEqual(f.calls, want) || f.tags["stable"] != "0.0.2" {
			t.Fatalf("calls %q tags %v", f.calls, f.tags)
		}
		// The loaded release this Sovereign runs is nothing to do, and the
		// line names the bundle as its source, never the origin.
		f, log, c := newFake(rel002()), &bytes.Buffer{}, offline()
		c.Running = "0.0.2"
		ev, err = Run(context.Background(), c, f, cluster(), log)
		want := "nothing to do: the release 0.0.2 of the channel stable, which an offline bundle loaded, is the release this Sovereign runs"
		if err != nil || !reflect.DeepEqual(ev, []string{want}) || log.String() != "release-sync: "+want+"\n" {
			t.Fatalf("evidence %q log %q err %v", ev, log.String(), err)
		}
		if !reflect.DeepEqual(f.calls, []string{"read stable"}) || len(f.copied) != 0 {
			t.Fatalf("calls %q copied %v", f.calls, f.copied)
		}
	})
	t.Run("a release that cannot be read is an error, never no bundle", func(t *testing.T) {
		f := newFake(rel002())
		unread := errors.New("the release 0.0.2 of the region's registry: the signature does not verify")
		f.readErr = unread
		if ev, err := Run(context.Background(), offline(), f, cluster(), &bytes.Buffer{}); !errors.Is(err, unread) || ev != nil {
			t.Fatalf("evidence %q err %v", ev, err)
		}
	})
	for _, c := range []struct{ at, want string }{
		{"0.0.2", "nothing to do: the channel tag stable of the region's registry is at the release 0.0.2, which an offline bundle loaded"},
		{"0.0.3", "held: the local channel is at 0.0.3, an offline bundle loaded 0.0.2"},
	} {
		t.Run("the region's tag at "+c.at, func(t *testing.T) {
			f := newFake(rel002())
			f.tags["stable"] = c.at
			ev, err := Run(context.Background(), offline(), f, cluster(), &bytes.Buffer{})
			if err != nil || !reflect.DeepEqual(ev, []string{c.want}) || f.tags["stable"] != c.at || len(f.copied) != 0 {
				t.Fatalf("evidence %q err %v tags %v copied %v", ev, err, f.tags, f.copied)
			}
		})
	}
}

func TestAutoFalseNeverMovesTheTag(t *testing.T) {
	f := newFake(rel002())
	for i := 0; i < 3; i++ {
		f.calls = nil
		ev, err := Run(context.Background(), local("false"), f, cluster(), &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"read stable", "local stable", "copy 0.0.2"}; !reflect.DeepEqual(f.calls, want) {
			t.Fatalf("run %d: calls %q", i, f.calls)
		}
		if len(ev) != 2 || !strings.Contains(ev[1], "RELEASE_AUTO is false") || f.tags["stable"] != "0.0.1" {
			t.Fatalf("run %d: evidence %q tag %q", i, ev, f.tags["stable"])
		}
	}
}

// Two runs in a row, as two schedules before the region rolls to the new
// release, end in the same state: the second finds the region's tag at the
// release and copies nothing.
func TestTwoRunsEndInOneState(t *testing.T) {
	f := newFake(rel002())
	first, err := Run(context.Background(), local("true"), f, cluster(), &bytes.Buffer{})
	if err != nil || len(first) != 2 || f.tags["stable"] != "0.0.2" {
		t.Fatalf("first %q err %v tags %v", first, err, f.tags)
	}
	f.calls = nil
	log := &bytes.Buffer{}
	second, err := Run(context.Background(), local("true"), f, cluster(), log)
	if err != nil {
		t.Fatal(err)
	}
	want := "nothing to do: the channel tag stable of the region's registry is at the release 0.0.2, which the origin offers"
	if !reflect.DeepEqual(second, []string{want}) || log.String() != "release-sync: "+want+"\n" {
		t.Fatalf("second %q log %q", second, log.String())
	}
	if !reflect.DeepEqual(f.calls, []string{"read stable", "local stable"}) || f.tags["stable"] != "0.0.2" || len(f.tags) != 1 {
		t.Fatalf("calls %q tags %v", f.calls, f.tags)
	}
}

// release003 is the release 0.0.3 of the channel stable, which takes an
// upgrade from 0.0.1.
func release003() *release.Release {
	r := rel002()
	r.Version, r.UpgradeFrom = "0.0.3", []string{">=0.0.1 <0.0.3"}
	return r
}

// A channel tag of the region is never moved back (review B2): the region
// took 0.0.3 on day 1 and has not rolled to it yet; on day 2 the origin
// re-points its channel to 0.0.2. The run holds, copies nothing and keeps
// the tag, with RELEASE_AUTO true or false, and still holds once the region
// runs 0.0.3.
func TestNeverMovesATagBack(t *testing.T) {
	f := newFake(release003())
	if _, err := Run(context.Background(), local("true"), f, cluster(), &bytes.Buffer{}); err != nil || f.tags["stable"] != "0.0.3" {
		t.Fatalf("day 1: err %v tags %v", err, f.tags)
	}
	f.rel = rel002()
	for _, auto := range []string{"true", "false"} {
		f.calls = nil
		log := &bytes.Buffer{}
		ev, err := Run(context.Background(), local(auto), f, cluster(), log)
		want := "held: the local channel is at 0.0.3, the origin offers 0.0.2"
		if err != nil || !reflect.DeepEqual(ev, []string{want}) || log.String() != "release-sync: "+want+"\n" {
			t.Fatalf("day 2, auto %s: evidence %q log %q err %v", auto, ev, log.String(), err)
		}
		if !reflect.DeepEqual(f.calls, []string{"read stable", "local stable"}) || f.tags["stable"] != "0.0.3" || f.copied["0.0.2"] {
			t.Fatalf("day 2, auto %s: calls %q tags %v copied %v", auto, f.calls, f.tags, f.copied)
		}
	}
	f.calls = nil
	c := local("true")
	c.Running = "0.0.3"
	ev, err := Run(context.Background(), c, f, cluster(), &bytes.Buffer{})
	if err != nil || len(ev) != 1 || !strings.Contains(ev[0], "is lower than the running version 0.0.3") || f.tags["stable"] != "0.0.3" {
		t.Fatalf("the region at 0.0.3: evidence %q err %v tags %v", ev, err, f.tags)
	}
	if !reflect.DeepEqual(f.calls, []string{"read stable"}) {
		t.Fatalf("the region at 0.0.3: calls %q", f.calls)
	}
}

func TestTheRegionsTag(t *testing.T) {
	t.Run("absent: the first run copies and moves", func(t *testing.T) {
		f := newFake(rel002())
		delete(f.tags, "stable")
		if _, err := Run(context.Background(), local("true"), f, cluster(), &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		if want := []string{"read stable", "local stable", "copy 0.0.2", "move 0.0.2 stable"}; !reflect.DeepEqual(f.calls, want) || f.tags["stable"] != "0.0.2" {
			t.Fatalf("calls %q tags %v", f.calls, f.tags)
		}
	})
	for _, auto := range []string{"true", "false"} {
		t.Run("equal, auto "+auto, func(t *testing.T) {
			f := newFake(rel002())
			f.tags["stable"] = "0.0.2"
			ev, err := Run(context.Background(), local(auto), f, cluster(), &bytes.Buffer{})
			if err != nil || len(ev) != 1 || !strings.HasPrefix(ev[0], "nothing to do: ") {
				t.Fatalf("evidence %q err %v", ev, err)
			}
			if !reflect.DeepEqual(f.calls, []string{"read stable", "local stable"}) || f.tags["stable"] != "0.0.2" {
				t.Fatalf("calls %q tags %v", f.calls, f.tags)
			}
		})
	}
	t.Run("a bill that cannot be read is an error, never absent", func(t *testing.T) {
		f := newFake(rel002())
		unread := errors.New("the channel tag stable of the region's registry: the signature does not verify")
		f.localErr = unread
		ev, err := Run(context.Background(), local("true"), f, cluster(), &bytes.Buffer{})
		if !errors.Is(err, unread) || ev != nil {
			t.Fatalf("evidence %q err %v", ev, err)
		}
		if !reflect.DeepEqual(f.calls, []string{"read stable", "local stable"}) || f.tags["stable"] != "0.0.1" {
			t.Fatalf("calls %q tags %v", f.calls, f.tags)
		}
	})
}

// The running version equal to the channel's release is the normal state:
// nothing to do, not a refusal, and nothing more is read.
func TestNothingToDoAtTheChannelsRelease(t *testing.T) {
	f, k, log := newFake(rel002()), cluster(), &bytes.Buffer{}
	c := local("true")
	c.Running = "0.0.2"
	ev, err := Run(context.Background(), c, f, k, log)
	want := "nothing to do: the channel stable offers the release 0.0.2, which this Sovereign runs"
	if err != nil || !reflect.DeepEqual(ev, []string{want}) || log.String() != "release-sync: "+want+"\n" {
		t.Fatalf("evidence %q log %q err %v", ev, log.String(), err)
	}
	if !reflect.DeepEqual(f.calls, []string{"read stable"}) || k.reads != 0 {
		t.Fatalf("calls %q node reads %d", f.calls, k.reads)
	}
}

// A channel the origin does not publish is a failed run (exit 1) that says so.
func TestAChannelTheOriginDoesNotPublish(t *testing.T) {
	f := newFake(rel002())
	f.readErr = fmt.Errorf("registry.origin.example/openova-io/release/bom:stable %w: the release is not on registry.origin.example", closure.ErrNoRelease)
	ev, err := Run(context.Background(), local("true"), f, cluster(), &bytes.Buffer{})
	if err == nil || ev != nil || !errors.Is(err, closure.ErrNoRelease) ||
		!strings.HasPrefix(err.Error(), "the origin registry.origin.example does not publish the channel stable: ") {
		t.Fatalf("evidence %q err %v", ev, err)
	}
	f.readErr = errors.New("GET bom:stable: HTTP 401")
	if _, err := Run(context.Background(), local("true"), f, cluster(), &bytes.Buffer{}); err == nil || strings.Contains(err.Error(), "does not publish") {
		t.Fatalf("another failed read: %v", err)
	}
}

func TestKubernetesRange(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kubelet string
		refused bool
	}{
		{"the minimum", "v1.30.0+k3s1", false},
		{"the maximum", "v1.33.9", false},
		{"below the minimum", "v1.29.12+k3s1", true},
		{"above the maximum", "v1.33.10+k3s1", true},
		{"a later minor", "v1.34.0+k3s1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, log := newFake(rel002()), &bytes.Buffer{}
			k := cluster()
			k.nodes = append(k.nodes, Node{Name: "n3", Kubelet: tc.kubelet})
			ev, err := Run(context.Background(), local("true"), f, k, log)
			if tc.refused {
				mustRefuse(t, ev, err, log.String(), f, "the node n3 runs Kubernetes "+tc.kubelet+", outside the range [v1.30.0, v1.33.9]")
				return
			}
			if err != nil || f.tags["stable"] != "0.0.2" {
				t.Fatalf("err %v tag %q", err, f.tags["stable"])
			}
		})
	}
}

func TestRunFailures(t *testing.T) {
	transient := ops.Transient(errors.New("GET /api/v1/nodes: HTTP 503"))
	for _, tc := range []struct {
		name string
		edit func(*Config, *fakeClosure, *fakeCluster)
		want string
	}{
		{"an unknown consume", func(c *Config, _ *fakeClosure, _ *fakeCluster) { c.Consume = "" }, `SOVEREIGN_CONSUME is ""`},
		{"an unknown channel", func(c *Config, _ *fakeClosure, _ *fakeCluster) { c.Channel = "lts" }, `RELEASE_CHANNEL is "lts"`},
		{"an empty channel", func(c *Config, _ *fakeClosure, _ *fakeCluster) { c.Channel = "" }, `RELEASE_CHANNEL is ""`},
		{"an unknown auto", func(c *Config, _ *fakeClosure, _ *fakeCluster) { c.Auto = "yes" }, `RELEASE_AUTO is "yes"`},
		{"an empty running version", func(c *Config, _ *fakeClosure, _ *fakeCluster) { c.Running = "" }, "RELEASE_RUNNING_VERSION is empty"},
		{"a running version that is no version", func(c *Config, _ *fakeClosure, _ *fakeCluster) { c.Running = "v0.0.1" }, `"v0.0.1" is not a semantic version`},
		{"a failed read", func(_ *Config, f *fakeClosure, _ *fakeCluster) { f.readErr = errors.New("no tag stable") }, "no tag stable"},
		{"a release that is no version", func(_ *Config, f *fakeClosure, _ *fakeCluster) { f.rel.Version = "next" }, `"next" is not a semantic version`},
		{"a release minimum that is no version", func(_ *Config, f *fakeClosure, _ *fakeCluster) { f.rel.Kubernetes.Minimum = "1.30" }, "kubernetes.minimum"},
		{"a release maximum that is no version", func(_ *Config, f *fakeClosure, _ *fakeCluster) { f.rel.Kubernetes.Maximum = "" }, "kubernetes.maximum"},
		{"a failed node read", func(_ *Config, _ *fakeClosure, k *fakeCluster) { k.err = transient }, "HTTP 503"},
		{"no node", func(_ *Config, _ *fakeClosure, k *fakeCluster) { k.nodes = nil }, "lists no node"},
		{"a node without a version", func(_ *Config, _ *fakeClosure, k *fakeCluster) { k.nodes[1].Kubelet = "" }, "the node n2"},
		{"a region's tag that is no version", func(_ *Config, f *fakeClosure, _ *fakeCluster) { f.tags["stable"] = "next" }, "the release of the channel tag stable of the region's registry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f, k := local("true"), newFake(rel002()), cluster()
			tc.edit(&c, f, k)
			ev, err := Run(context.Background(), c, f, k, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tc.want) || ev != nil {
				t.Fatalf("err %v evidence %q, want an error naming %q", err, ev, tc.want)
			}
			if k.err != nil && !errors.Is(err, ops.ErrTransient) {
				t.Fatalf("a transient node read lost its mark: %v", err)
			}
			for _, call := range f.calls {
				if call != "read stable" && call != "local stable" {
					t.Fatalf("a failed run copied: %q", f.calls)
				}
			}
		})
	}
}

func TestRefusesARunningCandidate(t *testing.T) {
	f, k, log := newFake(rel002()), cluster(), &bytes.Buffer{}
	c := local("true")
	c.Running = "20261201T101500Z-1a2b3c4"
	ev, err := Run(context.Background(), c, f, k, log)
	mustRefuse(t, ev, err, log.String(), f, "is a candidate of the release train")
	if len(f.calls) != 0 || k.reads != 0 {
		t.Fatalf("a candidate run read the origin: %q", f.calls)
	}
}

func TestConfigFrom(t *testing.T) {
	env := map[string]string{"SOVEREIGN_CONSUME": "local", "ORIGIN_REGISTRY_HOST": "o", "RELEASE_CHANNEL": "edge",
		"RELEASE_AUTO": "true", "RELEASE_RUNNING_VERSION": "1.2.3"}
	got := ConfigFrom(func(k string) string { return env[k] })
	if want := (Config{Consume: "local", Origin: "o", Channel: "edge", Auto: "true", Running: "1.2.3"}); got != want {
		t.Fatalf("got %+v", got)
	}
}
