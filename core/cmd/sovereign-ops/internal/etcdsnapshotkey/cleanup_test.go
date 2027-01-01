package etcdsnapshotkey

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
)

const day = 24 * time.Hour

type object struct {
	body    []byte
	cluster string
	at      time.Time
}

type member struct {
	name          string
	server, ready bool
}

// place is one region: its Nodes, its cluster and the bucket, which other
// regions use too. The bucket lists three keys on a page.
type place struct {
	*cp
	members []member
	uid     string
	born    time.Time
	objects map[string]object
	listed  int             // pages answered so far
	fail    map[string]bool // "<method> <key>" or "page <n>" that the storage refuses
	calls   []string        // everything but listings
	opened  func()          // what happens while a snapshot is read
}

func snapshotBody() []byte {
	b := bytes.Repeat([]byte{7}, 1024)
	s := sha256.Sum256(b)
	return append(b, s[:]...)
}

// add puts a snapshot of node, taken age ago, and k3s's note on it in folder.
func (p *place) add(folder, node string, age time.Duration) string {
	at := p.clock.Add(-age)
	name := fmt.Sprintf("%s-%s-%d", scheduled, node, at.Unix())
	p.objects[folder+name] = object{snapshotBody(), p.uid, at.Add(time.Second)}
	p.objects[folder+".metadata/"+name] = object{[]byte("{}"), "", at.Add(time.Second)}
	return folder + name
}

// region is region a with the live servers cp-1 and cp-10, which upload, and
// the folder of cp-2, which is gone for 40 days. Region ab has the same bucket.
func regionA(t *testing.T) *place {
	t.Helper()
	p := &place{cp: node(t), uid: "this-cluster", objects: map[string]object{}, fail: map[string]bool{},
		members: []member{{"cp-1", true, true}, {"cp-10", true, true}, {"worker-1", false, true}}}
	p.born = p.clock.Add(-400 * day)
	for _, s := range []string{"cp-1", "cp-10"} {
		p.add("etcd/a/"+s+"/", s, 12*time.Hour)
		p.add("etcd/a/"+s+"/", s, time.Hour)
	}
	p.add("etcd/a/cp-2/", "cp-2", 41*day)
	p.add("etcd/a/cp-2/", "cp-2", 40*day)
	p.add("etcd/ab/cp-2/", "cp-2", 40*day)

	s3 := httptest.NewTLSServer(http.HandlerFunc(p.s3))
	oldStorage, inner := storage, run
	storage = s3.Client()
	run = func(ctx context.Context, root, program string, args ...string) ([]byte, []byte, error) {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if program == k3s && args[0] == "kubectl" && args[1] == "get" {
			return p.kubectl(args[2]), nil, nil
		}
		return inner(ctx, root, program, args...)
	}
	t.Cleanup(func() { s3.Close(); storage = oldStorage })
	p.write(bringup.SnapshotFile, strings.Replace(strings.Replace(text(first), "storage.example", strings.TrimPrefix(s3.URL, "https://"), 1), "etcd/a", "etcd/a/cp-1", 1))
	return p
}

func (p *place) kubectl(what string) []byte {
	if what != "nodes" {
		b, _ := json.Marshal(map[string]any{"metadata": map[string]any{"uid": p.uid, "creationTimestamp": p.born.UTC().Format(time.RFC3339)}})
		return b
	}
	items := []any{}
	for _, m := range p.members {
		labels, state := map[string]string{}, "Unknown"
		if m.server {
			labels[controlPlane] = "true"
		}
		if m.ready {
			state = "True"
		}
		items = append(items, map[string]any{"metadata": map[string]any{"name": m.name, "labels": labels},
			"status": map[string]any{"conditions": []any{map[string]string{"type": "MemoryPressure", "status": "False"}, map[string]string{"type": "Ready", "status": state}}}})
	}
	b, _ := json.Marshal(map[string]any{"items": items})
	return b
}

func (p *place) s3(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/bucket"), "/")
	if key == "" {
		p.listed++
		if p.fail[fmt.Sprintf("page %d", p.listed)] {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		p.list(w, r.URL.Query().Get("prefix"), r.URL.Query().Get("continuation-token"))
		return
	}
	call := r.Method + " " + key
	p.calls = append(p.calls, call)
	o, ok := p.objects[key]
	switch {
	case p.fail[call]:
		w.WriteHeader(http.StatusForbidden)
	case r.Method == http.MethodDelete:
		delete(p.objects, key)
		w.WriteHeader(http.StatusNoContent)
	case !ok:
		w.WriteHeader(http.StatusNotFound)
	default:
		if o.cluster != "" {
			w.Header().Set("x-amz-meta-k3s-cluster-id", o.cluster)
		}
		if r.Method == http.MethodGet && p.opened != nil {
			p.opened()
		}
		_, _ = w.Write(o.body)
	}
}

func (p *place) list(w io.Writer, prefix, after string) {
	keys := []string{}
	for k := range p.objects {
		if strings.HasPrefix(k, prefix) && k > after {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	cut := len(keys) > 3
	if cut {
		keys = keys[:3]
	}
	_, _ = fmt.Fprintf(w, "<ListBucketResult><IsTruncated>%v</IsTruncated>", cut)
	if cut {
		_, _ = fmt.Fprintf(w, "<NextContinuationToken>%s</NextContinuationToken>", keys[2])
	}
	for _, k := range keys {
		o := p.objects[k]
		_, _ = fmt.Fprintf(w, "<Contents><Key>%s</Key><Size>%d</Size><LastModified>%s</LastModified></Contents>", k, len(o.body), o.at.UTC().Format(time.RFC3339))
	}
	_, _ = io.WriteString(w, "</ListBucketResult>")
}

func (p *place) clean() (string, error) {
	p.t.Helper()
	ev, err := (&host{root: p.root, node: p.node}).cleanup(context.Background())
	p.noKey(strings.Join(ev, "; ") + fmt.Sprint(err) + p.marks[CleanupMark])
	return p.marks[CleanupMark], err
}

func (p *place) under(prefix string) (n int) {
	for k := range p.objects {
		if strings.HasPrefix(k, prefix) {
			n++
		}
	}
	return n
}

// keeps runs the clean-up and wants every object where it was.
func (p *place) keeps(want string, fails bool) {
	p.t.Helper()
	before := len(p.objects)
	status, err := p.clean()
	if len(p.objects) != before || slices.ContainsFunc(p.calls, func(c string) bool { return strings.HasPrefix(c, http.MethodDelete) }) {
		p.t.Errorf("something was deleted: %v", p.calls)
	}
	if !strings.Contains(status, want) || (err != nil) != fails {
		p.t.Errorf("status %q, error %v; want %q", status, err, want)
	}
}

func TestTheFolderOfAServerThatIsGoneIsRemoved(t *testing.T) {
	p := regionA(t)
	rest := len(p.objects) - 4
	// Through Main, as the unit of the timer calls it.
	p.bucket = []string{p.name("cp-1")}
	if _, err := Main(context.Background(), []string{"--timer", "--host", p.root, "--node", "cp-1"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if p.under("etcd/a/cp-2/") != 0 || len(p.objects) != rest || p.under("etcd/ab/") != 2 || p.under("etcd/a/cp-10/") != 4 {
		t.Fatalf("left: %d objects, calls %v", len(p.objects), p.calls)
	}
	deletes := slices.DeleteFunc(slices.Clone(p.calls), func(c string) bool { return !strings.HasPrefix(c, http.MethodDelete) })
	oldest, newest := p.clock.Add(-41*day).Unix(), p.clock.Add(-40*day).Unix()
	want := []string{fmt.Sprintf("DELETE etcd/a/cp-2/.metadata/etcd-snapshot-cp-2-%d", oldest), fmt.Sprintf("DELETE etcd/a/cp-2/etcd-snapshot-cp-2-%d", oldest),
		fmt.Sprintf("DELETE etcd/a/cp-2/.metadata/etcd-snapshot-cp-2-%d", newest), fmt.Sprintf("DELETE etcd/a/cp-2/etcd-snapshot-cp-2-%d", newest)}
	if !slices.Equal(deletes, want) {
		t.Fatalf("deletes %v, want %v", deletes, want)
	}
	if s := p.marks[CleanupMark]; !strings.Contains(s, "removed etcd/a/cp-2 (2 snapshots)") || !strings.HasPrefix(s, p.clock.UTC().Format(time.RFC3339)) {
		t.Fatalf("status %q", s)
	}
	p.calls = nil
	p.keeps("nothing to remove in etcd/a/", false)
}

func TestWhatKeepsAFolder(t *testing.T) {
	for name, tc := range map[string]struct {
		set   func(*place)
		want  string
		fails bool
	}{
		"the server is only away":              {func(p *place) { p.members = append(p.members, member{"cp-2", true, false}) }, "nothing to remove", false},
		"a Node of that name has another role": {func(p *place) { p.members = append(p.members, member{"cp-2", false, true}) }, "nothing to remove", false},
		"its newest snapshot is 29 days old":   {func(p *place) { p.add("etcd/a/cp-2/", "cp-2", 29*day) }, "etcd/a/cp-2 stays: its newest snapshot is kept until", false},
		"the storage got one of them later than its name says": {func(p *place) {
			k := p.add("etcd/a/cp-2/", "cp-2", 45*day)
			o := p.objects[k]
			o.at = p.clock.Add(-day)
			p.objects[k] = o
		}, "is kept until", false},
		"the cluster is younger than one of them": {func(p *place) { p.born = p.clock.Add(-40*day - time.Hour) }, "from before this cluster began", false},
		"one of them is of another cluster": {func(p *place) {
			k := p.add("etcd/a/cp-2/", "cp-2", 50*day)
			o := p.objects[k]
			o.cluster = "another"
			p.objects[k] = o
		}, "does not name this cluster", false},
		"one of them names no cluster": {func(p *place) {
			k := p.add("etcd/a/cp-2/", "cp-2", 50*day)
			o := p.objects[k]
			o.cluster = ""
			p.objects[k] = o
		}, "does not name this cluster", false},
		"the first page fails":  {func(p *place) { p.fail["page 1"] = true }, "nothing is removed: list etcd/a/", true},
		"the second page fails": {func(p *place) { p.fail["page 2"] = true }, "nothing is removed: list etcd/a/", true},
		"the storage does not say whose it is": {func(p *place) {
			p.fail["HEAD "+p.add("etcd/a/cp-2/", "cp-2", 50*day)] = true
		}, "nothing is removed: look at", true},
		"the newest snapshot of the region is cut": {func(p *place) {
			k := p.add("etcd/a/cp-10/", "cp-10", time.Minute)
			o := p.objects[k]
			o.body = o.body[:len(o.body)-512]
			p.objects[k] = o
		}, "everything stays, the region's newest snapshot cannot be read", true},
		"the newest snapshot of the region is refused": {func(p *place) {
			p.fail["GET "+p.add("etcd/a/cp-10/", "cp-10", time.Minute)] = true
		}, "everything stays", true},
		"the newest snapshot of the region is of another cluster": {func(p *place) {
			k := p.add("etcd/a/cp-10/", "cp-10", time.Minute)
			o := p.objects[k]
			o.cluster = "another"
			p.objects[k] = o
		}, "everything stays", true},
		"no server uploads any more": {func(p *place) {
			for k, o := range p.objects {
				o.at = o.at.Add(-2 * day)
				p.objects[k] = o
			}
		}, "no server of the region has a snapshot of the last 24 hours", true},
		"the server comes back during the look": {func(p *place) {
			p.opened = func() { p.members = append(p.members, member{"cp-2", true, true}) }
		}, "the region changed during the look", false},
		"the list fails at the second look": {func(p *place) {
			p.opened = func() { p.fail[fmt.Sprintf("page %d", p.listed+1)] = true }
		}, "nothing is removed: list", true},
		"the connection is not checked": {func(p *place) { p.write(bringup.SnapshotFile, p.file()+"etcd-s3-skip-ssl-verify: true\n") }, "nothing is removed over", true},
		"the file names another folder": {func(p *place) {
			p.write(bringup.SnapshotFile, strings.Replace(p.file(), "etcd/a/cp-1", "etcd/a/cp-2", 1))
		}, "names no folder", true},
		"this server is not in the list": {func(p *place) { p.members = p.members[1:] }, "does not name this server", true},
	} {
		t.Run(name, func(t *testing.T) {
			p := regionA(t)
			tc.set(p)
			p.keeps(tc.want, tc.fails)
		})
	}
}

// cp-1 and cp-10, region a and region ab: a name is compared whole.
func TestANameThatStartsAnotherOne(t *testing.T) {
	p := regionA(t)
	p.members = p.members[1:] // cp-1 is gone and cp-10 is there
	p.node = "cp-10"
	p.write(bringup.SnapshotFile, strings.Replace(p.file(), "etcd/a/cp-1", "etcd/a/cp-10", 1))
	for k := range p.objects {
		if strings.HasPrefix(k, "etcd/a/cp-1/") {
			delete(p.objects, k)
		}
	}
	p.add("etcd/a/cp-1/", "cp-1", 40*day)
	if _, err := p.clean(); err != nil {
		t.Fatal(err)
	}
	if p.under("etcd/a/cp-1/") != 0 || p.under("etcd/a/cp-10/") != 4 || p.under("etcd/ab/") != 2 {
		t.Fatalf("calls %v", p.calls)
	}

	// The other way: cp-1 is there and cp-10 is gone for a day only.
	p = regionA(t)
	p.members = slices.Delete(p.members, 1, 2)
	if _, err := p.clean(); err != nil {
		t.Fatal(err)
	}
	if p.under("etcd/a/cp-1/") != 4 || p.under("etcd/a/cp-10/") != 4 || p.under("etcd/a/cp-2/") != 0 {
		t.Fatalf("calls %v", p.calls)
	}
}

func TestTheOlderFilesOfTheRegionsFolder(t *testing.T) {
	flat := func(t *testing.T) *place {
		p := regionA(t)
		for k := range p.objects {
			if strings.HasPrefix(k, "etcd/a/cp-2/") {
				delete(p.objects, k)
			}
		}
		p.add("etcd/a/", "cp-1", 40*day)
		p.add("etcd/a/", "cp-3", 50*day)
		p.objects["etcd/a/readme"] = object{[]byte("x"), "", p.clock.Add(-90 * day)}
		return p
	}
	p := flat(t)
	status, err := p.clean()
	if err != nil || !strings.Contains(status, "removed etcd/a/ (2 snapshots)") || !strings.Contains(status, "1 objects are no snapshots and stay") {
		t.Fatalf("%q, %v", status, err)
	}
	if n := p.under("etcd/a/"); n != 9 { // the two live servers' eight, and the readme
		t.Fatalf("%d left, calls %v", n, p.calls)
	}

	for name, set := range map[string]func(*place){
		"a live server uploads nothing": func(p *place) {
			for k := range p.objects {
				if strings.HasPrefix(k, "etcd/a/cp-10/") {
					delete(p.objects, k)
				}
			}
			p.add("etcd/a/cp-10/", "cp-10", 25*time.Hour)
		},
		"a server is away and has no own folder": func(p *place) { p.members = append(p.members, member{"cp-3", true, false}) },
	} {
		t.Run(name, func(t *testing.T) {
			p := flat(t)
			set(p)
			p.keeps("has no snapshot of the last 24 hours in its own folder", false)
		})
	}
	t.Run("one of them is young", func(t *testing.T) {
		p := flat(t)
		p.add("etcd/a/", "cp-9", 3*day)
		p.keeps("etcd/a/ stays: its newest snapshot is kept until", false)
	})
}

func TestOneServerOfTheRegionActs(t *testing.T) {
	p := regionA(t)
	p.members = append(p.members, member{"cp-0", true, false}) // away: it cannot act
	p.node = "cp-10"
	p.write(bringup.SnapshotFile, strings.Replace(p.file(), "etcd/a/cp-1", "etcd/a/cp-10", 1))
	if status, err := p.clean(); err != nil || status != "" || p.listed != 0 {
		t.Fatalf("cp-10 acts: %q, %v", status, err)
	}
	p.members[0].ready = false // cp-1 does not answer: the next one acts
	if status, err := p.clean(); err != nil || !strings.Contains(status, "removed etcd/a/cp-2") {
		t.Fatalf("%q, %v", status, err)
	}
}

// A refused delete is said, and the newest snapshot of the folder is the last.
func TestARemovalThatIsCut(t *testing.T) {
	p := regionA(t)
	newest := fmt.Sprintf("etcd/a/cp-2/etcd-snapshot-cp-2-%d", p.clock.Add(-40*day).Unix())
	p.fail["DELETE "+newest] = true
	status, err := p.clean()
	if err == nil || !strings.Contains(status, "1 of 2 snapshots are removed") || p.under("etcd/a/cp-2/") != 1 {
		t.Fatalf("%q, %v, left %d", status, err, p.under("etcd/a/cp-2/"))
	}
	delete(p.fail, "DELETE "+newest)
	if _, err := p.clean(); err != nil || p.under("etcd/a/cp-2/") != 0 {
		t.Fatalf("the next run: %v, left %d", err, p.under("etcd/a/cp-2/"))
	}
}

// A file in the folder that is no snapshot of its server is not known, and stays.
func TestAnotherServersFileInTheFolderStays(t *testing.T) {
	p := regionA(t)
	other := p.add("etcd/a/cp-2/", "cp-10", 60*day)
	status, err := p.clean()
	if _, there := p.objects[other]; err != nil || !there || !strings.Contains(status, "removed etcd/a/cp-2 (2 snapshots)") || !strings.Contains(status, "1 objects are no snapshots") {
		t.Fatalf("%q, %v, calls %v", status, err, p.calls)
	}
}

// The status is written although the time of the run is up.
func TestTheStatusOutlivesTheRun(t *testing.T) {
	p := regionA(t)
	old := cleanupLimit
	cleanupLimit = time.Nanosecond
	defer func() { cleanupLimit = old }()
	p.keeps("nothing is removed", true)
}
