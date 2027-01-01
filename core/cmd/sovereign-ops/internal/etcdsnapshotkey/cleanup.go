package etcdsnapshotkey

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bringup"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/bucket"
)

// The clean-up of ADR-0071 (amendment): every server keeps its snapshots in
// etcd/<region>/<node>/, and k3s only ever prunes the folder of a server that
// runs. This removes the folder of a server that is gone, and the older files
// that lie directly in etcd/<region>/.
//
// It is a mark and sweep whose every doubt means "keep". One server of the
// region acts; it decides from the Node list and one listing, proves that a
// newer snapshot of this very cluster can be read to its end, decides again,
// and only then deletes, one exact key after the other.

const (
	// CleanupMark is the annotation of the control-plane Node that did the last
	// clean-up of the region: the time, and what was removed or why not.
	CleanupMark = "catalyst.openova.io/etcd-snapshot-cleanup"

	// keepGone is how long the snapshots of a server that is gone stay after its
	// newest one: as long as the backups of the databases (ADR-0036).
	keepGone = 30 * 24 * time.Hour

	// young is how old the newest snapshot of a server that uploads may be: two
	// times of the schedule.
	young = 24 * time.Hour

	controlPlane = "node-role.kubernetes.io/control-plane"
	notes        = ".metadata" // the folder in which k3s keeps a note on each snapshot
	clusterID    = "X-Amz-Meta-K3s-Cluster-Id"
	maxMark      = 1000
)

// Replaced by the tests.
var (
	storage      = &http.Client{}
	cleanupLimit = 8 * time.Minute
)

var (
	regionFolder = regexp.MustCompile(`^etcd/([^/]+)(?:/([^/]+))?$`)
	snapshotName = regexp.MustCompile(`^(.+)-([0-9]{10})(\.zip)?$`)
)

// region is what the API server says of the region.
type region struct {
	nodes   map[string]bool // every Node, also one that does not answer
	servers []string        // the control-plane Nodes, by name
	actor   string          // the first of them that is Ready
	id      string          // the UID of kube-system, which k3s writes on each snapshot
	born    time.Time       // when this cluster's state began
}

func (h *host) region(ctx context.Context) (*region, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
			Status struct {
				Conditions []struct{ Type, Status string } `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := h.get(ctx, &list, "nodes"); err != nil {
		return nil, err
	}
	r := &region{nodes: map[string]bool{}}
	ready := map[string]bool{}
	for _, n := range list.Items {
		name := strings.ToLower(n.Metadata.Name)
		r.nodes[name] = true
		if _, ok := n.Metadata.Labels[controlPlane]; !ok {
			continue
		}
		r.servers = append(r.servers, name)
		for _, c := range n.Status.Conditions {
			ready[name] = ready[name] || c.Type == "Ready" && c.Status == "True"
		}
	}
	if !slices.Contains(r.servers, h.node) {
		return nil, fmt.Errorf("the list of Nodes does not name this server %s", h.node)
	}
	slices.Sort(r.servers)
	if i := slices.IndexFunc(r.servers, func(s string) bool { return ready[s] }); i >= 0 {
		r.actor = r.servers[i]
	}
	var ns struct {
		Metadata struct {
			UID     string    `json:"uid"`
			Created time.Time `json:"creationTimestamp"`
		} `json:"metadata"`
	}
	if err := h.get(ctx, &ns, "namespace", "kube-system"); err != nil {
		return nil, err
	}
	r.id, r.born = ns.Metadata.UID, ns.Metadata.Created
	if r.id == "" || r.born.IsZero() {
		return nil, errors.New("the namespace kube-system has no identity")
	}
	return r, nil
}

func (h *host) get(ctx context.Context, into any, what ...string) error {
	out, err := h.kubectl(ctx, append([]string{"get"}, append(what, "-o", "json", "--request-timeout=30s")...)...)
	if err != nil {
		return err
	}
	if json.Unmarshal(out, into) != nil {
		return fmt.Errorf("k3s kubectl get %s did not answer with JSON", what[0])
	}
	return nil
}

// stored is one snapshot in the bucket.
type stored struct {
	key, note   string // note is "" where there is none
	size        int64
	first, last time.Time // the earlier and the later of the name's time and the storage's
}

// shelf is the snapshots of one folder, oldest first.
type shelf []stored

func (s shelf) newest() stored { return s[len(s)-1] }

// fresh: a server that uploads has a snapshot that both clocks call young.
func (s shelf) fresh(t time.Time) bool {
	return slices.ContainsFunc(s, func(c stored) bool { return t.Sub(c.first) < young })
}

// shelves sorts a listing of prefix, etcd/<region>/, by the whole name of the
// folder; "" is the region's folder itself. What is no snapshot is counted and
// never touched.
func shelves(prefix string, listing []bucket.Object) (map[string]shelf, int, error) {
	out, noteOf, odd := map[string]shelf{}, map[string]string{}, 0
	for _, o := range listing {
		rest, ok := strings.CutPrefix(o.Key, prefix)
		if !ok || o.Modified.IsZero() {
			return nil, 0, fmt.Errorf("the listing of %s holds %q, or no time for it", prefix, o.Key)
		}
		folder, name := "", rest
		if i := strings.LastIndexByte(rest, '/'); i >= 0 {
			folder, name = rest[:i], rest[i+1:]
		}
		if folder == notes || strings.HasSuffix(folder, "/"+notes) {
			noteOf[prefix+strings.TrimPrefix(strings.TrimSuffix(folder, notes)+name, "/")] = o.Key
			continue
		}
		m := snapshotName.FindStringSubmatch(name)
		if m == nil || strings.Contains(folder, "/") || folder != "" && !strings.HasSuffix(m[1], "-"+folder) {
			if name != "" {
				odd++
			}
			continue
		}
		sec, err := strconv.ParseInt(m[2], 10, 64)
		if err != nil {
			return nil, 0, err
		}
		c := stored{key: o.Key, size: o.Size, first: time.Unix(sec, 0), last: o.Modified}
		if c.last.Before(c.first) {
			c.first, c.last = c.last, c.first
		}
		out[folder] = append(out[folder], c)
	}
	for _, s := range out {
		for i := range s {
			s[i].note = noteOf[s[i].key]
		}
		slices.SortFunc(s, func(a, b stored) int { return a.last.Compare(b.last) })
	}
	return out, odd, nil
}

// plan is what one look decides.
type plan struct {
	actor  string
	remove []stored
	proof  stored   // the newest snapshot of a server that is there; no key: none
	said   []string // what waits or stays, and why
	freed  []string // the folders remove empties
}

func (p *plan) same(o *plan) bool {
	return p.actor == o.actor && p.proof == o.proof && slices.Equal(p.remove, o.remove)
}

// look reads the region and its folder in the bucket and decides. It changes
// nothing, and any answer that is missing ends it with an error.
func (h *host) look(ctx context.Context, c *bucket.Client, prefix string) (*plan, error) {
	r, err := h.region(ctx)
	if err != nil {
		return nil, err
	}
	p := &plan{actor: r.actor}
	if r.actor != h.node {
		return p, nil
	}
	listing, err := c.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	all, odd, err := shelves(prefix, listing)
	if err != nil {
		return nil, err
	}
	if odd > 0 {
		p.said = append(p.said, fmt.Sprintf("%d objects are no snapshots and stay", odd))
	}
	t := now()
	for _, s := range r.servers {
		if l := all[s]; l.fresh(t) && l.newest().last.After(p.proof.last) {
			p.proof = l.newest()
		}
	}
	folders := make([]string, 0, len(all))
	for f := range all {
		folders = append(folders, f)
	}
	slices.Sort(folders)
	for _, f := range folders {
		if f != "" && r.nodes[f] {
			continue // the server is there, whether it answers or not
		}
		l, name := all[f], prefix+f
		reason, err := h.keep(ctx, c, r, all, f, t)
		if err != nil {
			return nil, err
		}
		if reason != "" {
			p.said = append(p.said, name+" stays: "+reason)
			continue
		}
		p.remove = append(p.remove, l...)
		p.freed = append(p.freed, fmt.Sprintf("%s (%d snapshots)", name, len(l)))
	}
	return p, nil
}

// keep is the reason why the snapshots of folder f stay, or "".
func (h *host) keep(ctx context.Context, c *bucket.Client, r *region, all map[string]shelf, f string, t time.Time) (string, error) {
	l := all[f]
	if until := l.newest().last.Add(keepGone); t.Before(until) {
		return "its newest snapshot is kept until " + until.UTC().Format(time.DateOnly), nil
	}
	if f == "" {
		// These may be the only snapshots of a server that is there.
		for _, s := range r.servers {
			if !all[s].fresh(t) {
				return "the server " + s + " has no snapshot of the last 24 hours in its own folder", nil
			}
		}
	}
	for _, s := range l {
		if s.first.Before(r.born) {
			return "it holds a snapshot from before this cluster began", nil
		}
		id, err := cluster(ctx, c, s.key)
		if err != nil {
			return "", err
		}
		if id != r.id {
			return "it holds a snapshot that does not name this cluster", nil
		}
	}
	return "", nil
}

func cluster(ctx context.Context, c *bucket.Client, key string) (string, error) {
	head, err := c.Header(ctx, key)
	return head.Get(clusterID), err
}

// readNewest reads the newest snapshot of the region to its end.
func (h *host) readNewest(ctx context.Context, c *bucket.Client, p *plan) error {
	if p.proof.key == "" {
		return errors.New("no server of the region has a snapshot of the last 24 hours in its own folder")
	}
	r, err := h.region(ctx)
	if err != nil {
		return err
	}
	id, err := cluster(ctx, c, p.proof.key)
	if err != nil {
		return err
	}
	if id != r.id {
		return fmt.Errorf("%s does not name this cluster", p.proof.key)
	}
	body, err := c.Open(ctx, p.proof.key)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	if err := bucket.WholeEtcd(body, p.proof.size); err != nil {
		return fmt.Errorf("%s: %w", p.proof.key, err)
	}
	return nil
}

// cleanup is the second part of the timer's run.
func (h *host) cleanup(ctx context.Context) ([]string, error) {
	f, err := h.read()
	if err != nil {
		return nil, err
	}
	work, cancel := context.WithTimeout(ctx, cleanupLimit)
	defer cancel()
	said, err := h.sweep(work, f)
	if err != nil {
		err = h.scrub(fmt.Errorf("etcd snapshots of servers that are gone: %w", err), f.pair)
		said = append(said, err.Error())
	}
	if len(said) == 0 {
		return nil, nil // another server acts
	}
	mark := now().UTC().Format(time.RFC3339) + " " + strings.Join(said, "; ")
	if len(mark) > maxMark {
		mark = strings.ToValidUTF8(mark[:maxMark], "") + "..."
	}
	// The status is written also when the time of the run is up.
	last, done := context.WithTimeout(context.WithoutCancel(ctx), putBackLimit)
	defer done()
	_, merr := h.kubectl(last, "annotate", "node", h.node, "--overwrite", CleanupMark+"="+mark)
	if err != nil {
		said = said[:len(said)-1]
	}
	return said, errors.Join(err, merr)
}

func (h *host) sweep(ctx context.Context, f *snapshotFile) ([]string, error) {
	text := func(name string) string { s, _ := f.rest[name].(string); return s }
	m := regionFolder.FindStringSubmatch(text("etcd-s3-folder"))
	if m == nil || m[2] != "" && m[2] != h.node {
		return nil, fmt.Errorf("%s names no folder etcd/<region>/%s", bringup.SnapshotFile, h.node)
	}
	for _, name := range []string{"etcd-s3-insecure", "etcd-s3-skip-ssl-verify"} {
		if v, ok := f.rest[name]; ok && v != false {
			return nil, fmt.Errorf("%s sets %s: nothing is removed over such a connection", bringup.SnapshotFile, name)
		}
	}
	c := &bucket.Client{Endpoint: "https://" + text("etcd-s3-endpoint"), Region: text("etcd-s3-region"), Bucket: text("etcd-s3-bucket"),
		AccessKey: f.pair[bringup.StorageAccessKey], SecretKey: f.pair[bringup.StorageSecretKey], HTTP: storage, Now: now}
	prefix := "etcd/" + m[1] + "/"
	p, err := h.look(ctx, c, prefix)
	if err != nil {
		return nil, fmt.Errorf("nothing is removed: %w", err)
	}
	if p.actor != h.node {
		return nil, nil
	}
	if len(p.remove) == 0 {
		return append(p.said, "nothing to remove in "+prefix), nil
	}
	if err := h.readNewest(ctx, c, p); err != nil {
		return p.said, fmt.Errorf("everything stays, the region's newest snapshot cannot be read: %w", err)
	}
	// The proof took its time: a server may be back, or stopped its uploads.
	again, err := h.look(ctx, c, prefix)
	if err != nil {
		return p.said, fmt.Errorf("nothing is removed: %w", err)
	}
	if !p.same(again) {
		return append(again.said, "the region changed during the look: nothing is removed in this run"), nil
	}
	return h.remove(ctx, c, prefix, p)
}

// remove deletes the snapshots of p, the oldest of a folder first and the note
// of each before it, and looks that they are gone. A run that is cut leaves
// whole snapshots with the newest among them; the next one goes on.
func (h *host) remove(ctx context.Context, c *bucket.Client, prefix string, p *plan) ([]string, error) {
	for i, s := range p.remove {
		for _, key := range []string{s.note, s.key} {
			if key == "" {
				continue
			}
			if err := c.Delete(ctx, key); err != nil {
				return p.said, fmt.Errorf("%d of %d snapshots are removed: %w", i, len(p.remove), err)
			}
		}
	}
	left, err := c.List(ctx, prefix)
	if err != nil {
		return p.said, fmt.Errorf("the snapshots are removed and not looked for again: %w", err)
	}
	for _, o := range left {
		if slices.ContainsFunc(p.remove, func(s stored) bool { return s.key == o.Key }) {
			return p.said, fmt.Errorf("%s is still there after its removal", o.Key)
		}
	}
	return append([]string{"removed " + strings.Join(p.freed, ", ") + "; " + p.proof.key + " was read whole before"}, p.said...), nil
}
