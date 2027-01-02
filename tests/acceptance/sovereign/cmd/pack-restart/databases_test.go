package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// Two instances of the database cluster n/db: db-1, on the restarted worker,
// was the primary and does not turn Ready again after the restart.
var (
	db1    = podSpec{ns: "n", name: "db-1", uid: "u5", node: "a-w1", kind: "Cluster", owner: "db", since: stamp(t0.Add(-time.Hour))}
	db2    = podSpec{ns: "n", name: "db-2", uid: "u6", node: "a-cp1", kind: "Cluster", owner: "db"}
	db1Old = set(db1, func(s *podSpec) { s.restarts = 1 }) // ready by the reading of before the restart only
)

const dbStatus = `{"spec":{"superuserSecret":{"name":"not-written"}},"status":{"phase":"Waiting for the instances to become active",
"currentPrimary":"db-2","targetPrimary":"db-2","instances":2,"readyInstances":1,"instancesStatus":{"healthy":["db-2"],"failed":["db-1"]},
"certificates":{"serverTLSSecret":"not-written"},"conditions":[{"type":"ContinuousArchiving","status":"False","message":"exit status 4"}]}}`

// dbPack is a pack whose database cluster comes back with one instance.
func dbPack(t *testing.T) *pack {
	t.Helper()
	p := newPack(t)
	p.pods = []string{listOf(web, dsOld, db1, db2), listOf(web, dsNew, db1Old, db2)}
	reply := p.f.reply
	p.f.reply = func(line string, c command) (string, error) {
		for k, err := range p.fail {
			if strings.Contains(line, k) {
				return "", err
			}
		}
		switch {
		case strings.Contains(line, " get "+clusterResource+" "):
			return dbStatus, nil
		case strings.Contains(line, " describe pod "):
			return "Name: db-1\nReady: False\n", nil
		case strings.Contains(line, " --previous"):
			return "the previous container\n", nil
		case strings.Contains(line, " logs "):
			return "while ensuring all WAL files are archived\n" +
				"ALTER ROLE app PASSWORD 'hunter1'\npassword=hunter2\n{\"password\":\"hunter3\"}\npostgres://app:hunter4@db\n", nil
		case strings.Contains(line, " get events "):
			return "Warning Unhealthy pod/db-1\n", nil
		}
		return reply(line, c)
	}
	return p
}

// A region that is not back because a database cluster is not whole says why.
func TestDatabasesSayWhyTheRegionIsNotBack(t *testing.T) {
	p := dbPack(t)
	if err := p.run(); err == nil || err.Error() != "region a did not come back within 600s of the restart of a-w1" {
		t.Fatalf("%v", err)
	}
	if got := p.read("restart-node.txt"); got != "not back after 600s:\n  n/Cluster/db runs 1 of 2 ready pods\nRESULT FAIL\n" {
		t.Fatalf("restart-node.txt:\n%s", got)
	}
	got := p.read("restart-databases.txt")
	for _, want := range []string{
		"=== database cluster n/db: 1 of 2 ready pods\n--- status of Cluster n/db\n",
		`"phase": "Waiting for the instances to become active"`, `"currentPrimary": "db-2"`, `"targetPrimary": "db-2"`,
		`"instancesStatus"`, `"message": "exit status 4"`,
		"--- describe pod n/db-1\nName: db-1\nReady: False\n",
		"--- log of n/db-1/main\nwhile ensuring all WAL files are archived\n",
		"--- log of the previous n/db-1/main\nthe previous container\n",
		"--- events of namespace n\nWarning Unhealthy pod/db-1\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("restart-databases.txt has no %q:\n%s", want, got)
		}
	}
	for _, no := range []string{"hunter", "not-written", "pod n/db-2", "n/web"} {
		if strings.Contains(got, no) {
			t.Errorf("restart-databases.txt holds %q:\n%s", no, got)
		}
	}
	line := `database cluster n/db: phase "Waiting for the instances to become active", primary db-2, target primary db-2, ` +
		"continuous archiving False; restart-databases.txt says more\n"
	if !strings.Contains(p.out.String(), line) {
		t.Errorf("no %q in\n%s", line, p.out.String())
	}
	if n := p.count(" logs db-1 -c main --tail=200"); n != 2 {
		t.Errorf("%d reads of the logs, want the container's and the previous one's", n)
	}
}

// A database cluster that lost an instance in the settle time says why as well.
func TestDatabasesSayWhyOneIsFewerAfter(t *testing.T) {
	p := dbPack(t)
	back := listOf(web, dsNew, set(db1Old, func(s *podSpec) { s.since = dsNew.since }), db2)
	p.pods = []string{p.pods[0], back, back, p.pods[1]}
	if err := p.run(); err == nil || !strings.HasPrefix(err.Error(), "the pods of region a crash, restart or are fewer") {
		t.Fatalf("%v", err)
	}
	if got := p.read("restart-databases.txt"); !strings.Contains(got, "--- describe pod n/db-1\n") {
		t.Fatalf("restart-databases.txt:\n%s", got)
	}
}

// What cannot be read is written down, and the verdict stays.
func TestDatabasesReadsThatFail(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		name, fail string
		want       []string
	}{
		{"the status", " get " + clusterResource, []string{"--- status of Cluster n/db\ncannot be read: boom", "--- describe pod n/db-1\nName"}},
		{"the description", " describe ", []string{"--- describe pod n/db-1\n\ncannot be read: boom", "--- log of n/db-1/main\nwhile"}},
		{"the logs", " logs ", []string{"--- log of n/db-1/main\n\ncannot be read: boom", "--- events of namespace n\nWarning"}},
		{"the events", " get events ", []string{"--- events of namespace n\n\ncannot be read: boom"}},
	} {
		p := dbPack(t)
		p.fail = map[string]error{tc.fail: boom}
		if err := p.run(); err == nil || err.Error() != "region a did not come back within 600s of the restart of a-w1" {
			t.Errorf("%s: %v", tc.name, err)
		}
		for _, want := range tc.want {
			if got := p.read("restart-databases.txt"); !strings.Contains(got, want) {
				t.Errorf("%s: no %q in\n%s", tc.name, want, got)
			}
		}
	}
	p := dbPack(t)
	p.fail = map[string]error{" get pods ": boom}
	p.tl.databases(context.Background(), p.dir, "kc", "a-w1", t0, map[string]int{"n/Cluster/db": 2, "n/StatefulSet/web": 1})
	got := p.read("restart-databases.txt")
	if !strings.Contains(got, "the pods cannot be read") || !strings.Contains(got, `"currentPrimary": "db-2"`) || strings.Contains(got, "web") {
		t.Errorf("unreadable pods:\n%s", got)
	}
}

func TestDatabasesWhole(t *testing.T) {
	p := newPack(t)
	p.nodeDown = true
	if p.run() == nil {
		t.Fatal("no failure")
	}
	if got := p.read("restart-databases.txt"); got != "every database cluster runs as many ready pods as before the restart\n" {
		t.Fatalf("restart-databases.txt:\n%s", got)
	}
}

func TestDatabasesAreBounded(t *testing.T) {
	var b strings.Builder
	for i := range databaseLines + 5 {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	tail, head := &databaseReport{}, &databaseReport{}
	tail.section("x", b.String(), true)
	head.section("x", b.String()+strings.Repeat("y", 10), false)
	if got := tail.b.String(); !strings.HasPrefix(got, "--- x (5 more lines left out)\nline 5\n") || !strings.HasSuffix(got, "line 204\n") {
		t.Errorf("the last lines:\n%s", got)
	}
	if got := head.b.String(); !strings.HasPrefix(got, "--- x (6 more lines left out)\nline 0\n") || !strings.HasSuffix(got, "line 199\n") {
		t.Errorf("the first lines:\n%s", got)
	}
	long := &databaseReport{}
	long.section("x", strings.Repeat("y", databaseLine+1), true)
	if want := "--- x\n" + strings.Repeat("y", databaseLine) + " [cut]\n"; long.b.String() != want {
		t.Errorf("a long line:\n%s", long.b.String())
	}
	// Twelve clusters of one instance each, whose every read prints more than the bounds.
	p := newPack(t)
	want, pods := map[string]int{}, []podSpec{}
	for i := range 12 {
		name := fmt.Sprintf("db%d", i)
		want["n/Cluster/"+name] = 2
		pods = append(pods, set(db1Old, func(s *podSpec) { s.owner, s.name = name, name+"-1" }))
	}
	wide := strings.Repeat(strings.Repeat("z", 2*databaseLine)+"\n", 2*databaseLines)
	p.f.reply = func(line string, _ command) (string, error) {
		switch {
		case strings.Contains(line, " get pods "):
			return listOf(pods...), nil
		case strings.Contains(line, " get namespaces "):
			return `{"items":[]}`, nil
		}
		return wide, nil
	}
	p.tl.databases(context.Background(), p.dir, "kc", "a-w1", t0, want)
	fi, err := os.Stat(p.at("restart-databases.txt"))
	if err != nil || fi.Size() > databaseBytes+100 || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	if !strings.HasSuffix(p.read("restart-databases.txt"), "[cut: the file is full]\n") {
		t.Error("the full file does not say that it is cut")
	}
}
