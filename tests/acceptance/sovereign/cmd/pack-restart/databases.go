package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The bounds of restart-databases.txt: how long all its reads may take, the
// lines kept of each read, the bytes kept of each line, and the bytes kept of
// the file. Only databasesLimit and readLimit are time; the step has five
// minutes beyond the limits of its own steps.
const (
	databasesLimit = 4 * time.Minute
	databaseLines  = 200
	databaseLine   = 1000
	databaseBytes  = 1 << 20
)

const clusterResource = "clusters.postgresql.cnpg.io"

// clusterStatus are the fields of a Cluster's status that say why an instance
// is not ready. The rest of the object is not written.
var clusterStatus = []string{"phase", "phaseReason", "currentPrimary", "currentPrimaryTimestamp", "targetPrimary",
	"targetPrimaryTimestamp", "instances", "readyInstances", "instancesStatus", "instancesReportedState",
	"healthyPVC", "initializingPVC", "danglingPVC", "unusablePVC", "conditions"}

// logins are the forms in which a login could stand in a log line or an event.
var logins = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(passw(?:or)?d\w*\\?["']?\s*[=:]\s*)\S+`),
	regexp.MustCompile(`(?i)(passw(?:or)?d\s+\\?')[^']*`),
	regexp.MustCompile(`(://[^/\s:@]+:)[^@\s]+`),
}

// databaseReport collects the sections of restart-databases.txt.
type databaseReport struct{ b bytes.Buffer }

// section writes title and text, login values masked, each line and the number
// of lines bounded: of a log the last lines count, of a description the first.
func (r *databaseReport) section(title, text string, last bool) {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if left := len(lines) - databaseLines; left > 0 {
		if last {
			lines = lines[left:]
		} else {
			lines = lines[:databaseLines]
		}
		title += fmt.Sprintf(" (%d more lines left out)", left)
	}
	say(&r.b, "--- %s\n", title)
	for _, l := range lines {
		for _, re := range logins {
			l = re.ReplaceAllString(l, "${1}***")
		}
		if len(l) > databaseLine {
			l = strings.ToValidUTF8(l[:databaseLine], "") + " [cut]"
		}
		say(&r.b, "%s\n", l)
	}
}

// databases writes to restart-databases.txt, for each database cluster that
// runs fewer ready pods than want, what says why: the status of the Cluster,
// the description, the last log lines and the previous container's of each
// instance that is not ready, and the events of the namespace. It prints one
// line for each such cluster. It changes no verdict: what it cannot read, it
// writes down.
func (t *tool) databases(ctx context.Context, dir, kc, node string, since time.Time, want map[string]int) {
	ctx, cancel := context.WithTimeout(ctx, databasesLimit)
	defer cancel()
	r := &databaseReport{}
	cur, err := t.readPods(ctx, kc)
	if err != nil {
		r.section("the pods cannot be read, so every database cluster is listed", err.Error(), false)
	}
	have := running(cur, node, since)
	var owners []string
	for owner, n := range want {
		if p := strings.Split(owner, "/"); len(p) == 3 && p[1] == "Cluster" && have[owner] < n {
			owners = append(owners, owner)
		}
	}
	sort.Strings(owners)
	if len(owners) == 0 {
		say(&r.b, "every database cluster runs as many ready pods as before the restart\n")
	}
	events := map[string]bool{}
	for _, owner := range owners {
		p := strings.Split(owner, "/")
		ns, name := p[0], p[2]
		say(&r.b, "=== database cluster %s/%s: %d of %d ready pods\n", ns, name, have[owner], want[owner])
		t.say("database cluster %s/%s: %s", ns, name, t.cluster(ctx, r, kc, ns, name))
		for _, i := range cur.Pods {
			if i.Owner == owner && running(snapshot{Pods: []pod{i}}, node, since)[owner] == 0 {
				t.instance(ctx, r, kc, ns, i)
			}
		}
		if !events[ns] {
			events[ns] = true
			t.text(ctx, r, kc, "events of namespace "+ns, true, "-n", ns, "get", "events", "--sort-by=.lastTimestamp")
		}
	}
	b := r.b.Bytes()
	if len(b) > databaseBytes {
		b = append(b[:databaseBytes:databaseBytes], "\n[cut: the file is full]\n"...)
	}
	path := filepath.Join(dir, "restart-databases.txt")
	if err := os.WriteFile(filepath.Clean(path), b, 0o600); err != nil {
		t.say("the evidence of the databases cannot be written: %v", err)
	}
}

// text writes what one kubectl read prints, or why it failed.
func (t *tool) text(ctx context.Context, r *databaseReport, kc, title string, last bool, args ...string) {
	out, err := t.kubectl(ctx, kc, args...)
	text := string(out)
	if err != nil {
		text += "\ncannot be read: " + err.Error()
	}
	r.section(title, text, last)
}

// cluster writes the status of a Cluster and returns it in one line.
func (t *tool) cluster(ctx context.Context, r *databaseReport, kc, ns, name string) string {
	title := "status of Cluster " + ns + "/" + name
	out, err := t.kubectl(ctx, kc, "-n", ns, "get", clusterResource, name, "-o", "json")
	var c kube.Object
	if err == nil {
		err = json.Unmarshal(out, &c)
	}
	if err != nil {
		r.section(title, "cannot be read: "+err.Error(), false)
		return "its status cannot be read"
	}
	status := map[string]any{}
	for _, f := range clusterStatus {
		if v := c.Get("status", f); v != nil {
			status[f] = v
		}
	}
	b, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		b = []byte(err.Error())
	}
	r.section(title, string(b), false)
	archiving := condition(c, "ContinuousArchiving").Str("status")
	if archiving == "" {
		archiving = "not reported"
	}
	return fmt.Sprintf("phase %q, primary %s, target primary %s, continuous archiving %s; restart-databases.txt says more",
		c.Str("status", "phase"), c.Str("status", "currentPrimary"), c.Str("status", "targetPrimary"), archiving)
}

// instance writes the description and the logs of an instance that is not ready.
func (t *tool) instance(ctx context.Context, r *databaseReport, kc, ns string, p pod) {
	name := strings.TrimPrefix(p.Name, ns+"/")
	t.text(ctx, r, kc, "describe pod "+p.Name, false, "-n", ns, "describe", "pod", name)
	tail := fmt.Sprintf("--tail=%d", databaseLines)
	for _, c := range p.Containers {
		t.text(ctx, r, kc, "log of "+p.Name+"/"+c.Name, true, "-n", ns, "logs", name, "-c", c.Name, tail)
		if c.Restarts > 0 {
			t.text(ctx, r, kc, "log of the previous "+p.Name+"/"+c.Name, true, "-n", ns, "logs", name, "-c", c.Name, tail, "--previous")
		}
	}
}
