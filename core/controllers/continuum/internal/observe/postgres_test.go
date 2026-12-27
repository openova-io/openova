package observe

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
)

// These tests run PostgreSQL servers of their own and are skipped where none
// is installed. They hold what the reading and the chart's synchronous form
// assume of the server, with the names the operator gives: an instance has its
// own name, the peer region's Cluster the Cluster's name.

const (
	pinnedForm   = `FIRST 2 ("db-b","db-a-2")`
	releasedForm = `FIRST 1 ("db-a-2","db-a-3")`
	// waits is how long a write is watched to say that it is not confirmed.
	waits = 3 * time.Second
	// soon bounds what the server does within a second or two.
	soon = 30 * time.Second
)

// exporterQuery is what the exporter asks (CNPG's default query), with the
// connection's state for the test's own log.
const exporterQuery = `SELECT application_name,
	pg_wal_lsn_diff(pg_current_wal_lsn(), sent_lsn),
	pg_wal_lsn_diff(pg_current_wal_lsn(), flush_lsn),
	COALESCE(pg_wal_lsn_diff(pg_current_wal_lsn(), replay_lsn), 0), state
	FROM pg_stat_replication`

type pgLab struct {
	t        *testing.T
	bin, dir string
	port     int
}

type pgServer struct {
	lab  *pgLab
	name string
	port int
}

func newLab(t *testing.T) *pgLab {
	t.Helper()
	bin, err := exec.LookPath("initdb")
	if err != nil {
		if found, _ := filepath.Glob("/usr/lib/postgresql/*/bin/initdb"); len(found) > 0 {
			bin = found[len(found)-1]
		}
	}
	if bin == "" || os.Geteuid() == 0 {
		t.Skip("no PostgreSQL server programs here (or root, as whom they do not run)")
	}
	if bin, err = filepath.EvalSymlinks(bin); err != nil {
		t.Fatal(err)
	}
	// Not t.TempDir: a socket's path must stay under 108 bytes.
	dir, err := os.MkdirTemp("", "pg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return &pgLab{t: t, bin: filepath.Dir(bin), dir: dir, port: 54320}
}

// run starts one PostgreSQL program without the PG variables of the caller.
func (l *pgLab) run(ctx context.Context, program string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, filepath.Join(l.bin, program), args...) //nolint:gosec // PostgreSQL's own programs, named by the test
	cmd.Env = slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "PG") })
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (l *pgLab) must(program string, args ...string) {
	l.t.Helper()
	if out, err := l.run(context.Background(), program, args...); err != nil {
		l.t.Fatalf("%s: %v\n%s", program, err, out)
	}
}

func (l *pgLab) add(name string) *pgServer {
	l.port++
	s := &pgServer{lab: l, name: name, port: l.port}
	l.t.Cleanup(func() { _, _ = l.run(context.Background(), "pg_ctl", "-D", s.data(), "-m", "immediate", "stop") })
	return s
}

func (s *pgServer) data() string { return filepath.Join(s.lab.dir, s.name) }

func (s *pgServer) write(file, text string) {
	s.lab.t.Helper()
	f, err := os.OpenFile(filepath.Join(s.data(), file), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // a file of the test's own server
	if err != nil {
		s.lab.t.Fatal(err)
	}
	if _, err = f.WriteString(text); err != nil {
		s.lab.t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		s.lab.t.Fatal(err)
	}
}

func (l *pgLab) primary(name string) *pgServer {
	l.t.Helper()
	s := l.add(name)
	l.must("initdb", "-D", s.data(), "-A", "trust", "-U", "postgres")
	s.write("postgresql.conf", fmt.Sprintf("listen_addresses=''\nunix_socket_directories='%s'\n"+
		"wal_keep_size='256MB'\nwal_sender_timeout='5s'\nwal_receiver_timeout='5s'\nwal_receiver_status_interval='1s'\n"+
		"wal_retrieve_retry_interval='500ms'\nsynchronous_commit=on\nport=%d\n", l.dir, s.port))
	s.start()
	s.sql("create table t(i int primary key, x text)")
	return s
}

func (l *pgLab) standby(name string, of *pgServer) *pgServer {
	l.t.Helper()
	s := l.add(name)
	l.must("pg_basebackup", "-h", l.dir, "-p", strconv.Itoa(of.port), "-U", "postgres", "-D", s.data(), "-X", "stream", "-c", "fast")
	s.write("postgresql.conf", fmt.Sprintf("port=%d\n", s.port))
	s.follow(of)
	s.start()
	l.eventually(name+" streams", func() bool {
		return of.sql("select count(*) from pg_stat_replication where state='streaming' and application_name='"+name+"'") == "1"
	})
	return s
}

// follow makes a stopped server a standby of the other one.
func (s *pgServer) follow(of *pgServer) {
	s.write("postgresql.auto.conf", fmt.Sprintf("primary_conninfo='host=%s port=%d user=postgres application_name=%s'\n", s.lab.dir, of.port, s.name))
	s.write("standby.signal", "")
}

func (s *pgServer) start() {
	s.lab.t.Helper()
	log := filepath.Join(s.lab.dir, s.name+".log")
	s.lab.eventually(s.name+" starts", func() bool {
		_, err := s.lab.run(context.Background(), "pg_ctl", "-D", s.data(), "-l", log, "-w", "-t", "20", "start")
		return err == nil
	})
}

func (s *pgServer) stop() { s.lab.must("pg_ctl", "-D", s.data(), "-m", "immediate", "-w", "stop") }

// kill ends the server as the loss of its node does: nothing is written or
// sent any more.
func (s *pgServer) kill() {
	s.lab.t.Helper()
	b, err := os.ReadFile(filepath.Join(s.data(), "postmaster.pid"))
	if err != nil {
		s.lab.t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.SplitN(string(b), "\n", 2)[0])
	if err != nil {
		s.lab.t.Fatal(err)
	}
	if err = syscall.Kill(pid, syscall.SIGKILL); err != nil {
		s.lab.t.Fatal(err)
	}
}

func (s *pgServer) promote() {
	s.lab.t.Helper()
	s.lab.must("pg_ctl", "-D", s.data(), "-w", "promote")
}

func (s *pgServer) query(ctx context.Context, q string) (string, error) {
	return s.lab.run(ctx, "psql", "-X", "-v", "ON_ERROR_STOP=1", "-h", s.lab.dir, "-p", strconv.Itoa(s.port), "-U", "postgres", "-Atc", q)
}

func (s *pgServer) sql(q string) string {
	s.lab.t.Helper()
	out, err := s.query(context.Background(), q)
	if err != nil {
		s.lab.t.Fatalf("%s: %s: %v\n%s", s.name, q, err, out)
	}
	return out
}

// set changes one setting the way the operator does: file and reload.
func (s *pgServer) set(name, value string) {
	s.lab.t.Helper()
	s.sql("alter system set " + name + " = '" + value + "'")
	s.sql("select pg_reload_conf()")
	s.lab.eventually(name+" is applied", func() bool { return s.sql("show "+name) == value })
}

// insert begins one write and gives the time at which it was confirmed.
func (s *pgServer) insert(i int) <-chan time.Time {
	done := make(chan time.Time, 1)
	go func() {
		if _, err := s.query(context.Background(), fmt.Sprintf("insert into t values (%d, 'w')", i)); err == nil {
			done <- time.Now()
		}
	}()
	return done
}

func confirmed(done <-chan time.Time, within time.Duration) bool {
	select {
	case <-done:
		return true
	case <-time.After(within):
		return false
	}
}

// read is the server's connections through the exporter's query and readStream,
// for a Cluster whose writes wait for the peer.
func (s *pgServer) read(peer string, locals ...string) (transition.StandbyStream, string) {
	s.lab.t.Helper()
	raw := s.sql(exporterQuery)
	var rows []conn
	for _, line := range strings.Fields(raw) {
		f := strings.Split(line, "|")
		if f[2] == "" {
			f[2] = "NaN"
		}
		if f[1] == "" {
			f[1] = "NaN"
		}
		rows = append(rows, conn{f[0], f[1], f[2], f[3]})
	}
	out := transition.StandbyStream{Peer: peer, Pinned: true}
	readStream(strings.NewReader(metrics("0", strconv.Itoa(len(rows)), rows...)), locals, &out)
	return out, raw
}

func (l *pgLab) eventually(what string, ok func() bool) {
	l.t.Helper()
	for end := time.Now().Add(soon); !ok(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			l.t.Fatalf("not within %s: %s", soon, what)
		}
	}
}

// An old writer comes back with writes the present one does not have. Whatever
// its last writes left behind, it is at no moment read as following, also not
// when the present writer has passed its WAL end.
func TestPostgres_AnOldWriterThatCameBackDoesNotFollow(t *testing.T) {
	for name, tail := range map[string][]string{
		"a short tail":                 {"insert into t select i, 'only here' from generate_series(1001,1200) i"},
		"a tail over several segments": {"insert into t select i, repeat('x',500) from generate_series(1001,81000) i"},
		"a tail that ends its segment": {"insert into t select i, 'only here' from generate_series(1001,1200) i", "select pg_switch_wal()"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t)
			a := l.primary("db-a")
			b := l.standby("db-b", a)
			a.sql("insert into t select i, 'both' from generate_series(1,1000) i")
			l.eventually("the standby has the rows", func() bool { return b.sql("select count(*) from t") == "1000" })
			b.set("primary_conninfo", "")
			l.eventually("the standby is cut off", func() bool { return a.sql("select count(*) from pg_stat_replication") == "0" })
			for _, q := range tail {
				a.sql(q)
			}
			a.kill()
			b.promote()
			b.sql("insert into t select i, 'new writer' from generate_series(2001,2020) i")
			a.follow(b)
			a.start()

			seen, mostAhead := map[string]bool{}, int64(0)
			watch := func(d time.Duration) {
				for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
					s, raw := b.read("db-a")
					seen[raw] = true
					if s.Streams == transition.True {
						t.Fatalf("read as following: %+v from %s", s, raw)
					}
					mostAhead = max(mostAhead, s.AheadBytes)
				}
			}
			watch(8 * time.Second)
			b.sql("insert into t select i, repeat('y',500) from generate_series(100001,190000) i")
			watch(4 * time.Second)
			t.Logf("rows seen: %q, at most %d bytes ahead", slices.Collect(maps.Keys(seen)), mostAhead)
		})
	}
}

// What the chart's synchronous form does when a party falls away.
func TestPostgres_WhoMustConfirmAWrite(t *testing.T) {
	l := newLab(t)
	a := l.primary("db-a-1")
	a2, a3, b := l.standby("db-a-2", a), l.standby("db-a-3", a), l.standby("db-b", a)
	id := 0
	write := func() <-chan time.Time { id++; return a.insert(id) }
	mustWait := func(why string, w <-chan time.Time) {
		t.Helper()
		if confirmed(w, waits) {
			t.Fatal("confirmed although " + why)
		}
	}
	// freed says how long the waiting write still stood after the change.
	freed := func(why string, w <-chan time.Time, change func()) {
		t.Helper()
		from := time.Now()
		change()
		if !confirmed(w, soon) {
			t.Fatal("still waits after " + why)
		}
		t.Logf("%s: confirmed %s later", why, time.Since(from).Round(10*time.Millisecond))
	}
	back := func(s *pgServer) {
		t.Helper()
		s.start()
		l.eventually(s.name+" follows again", func() bool {
			r, _ := a.read(s.name)
			return r.Streams == transition.True && r.LagBytes == 0
		})
	}

	a.set("synchronous_standby_names", pinnedForm)
	if !confirmed(write(), soon) {
		t.Fatal("not confirmed with every instance there")
	}

	// The peer receives and does not apply: its disk has the write.
	b.sql("select pg_wal_replay_pause()")
	if !confirmed(write(), soon) {
		t.Fatal("a peer that has the write on disk does not confirm it")
	}
	l.eventually("the reading shows what is not applied", func() bool {
		s, _ := a.read("db-b")
		return s.Streams == transition.True && s.LagBytes == 0 && s.ApplyLagBytes > 0
	})
	a.set("synchronous_commit", "remote_apply")
	w := write()
	mustWait("the peer does not apply, at the level remote_apply", w)
	b.sql("select pg_wal_replay_resume()")
	if !confirmed(w, soon) {
		t.Fatal("not confirmed after the peer applied it")
	}
	a.set("synchronous_commit", "on")

	// The named local instance falls away: the operator names the other one.
	a2.stop()
	w = write()
	mustWait("the named local instance is away", w)
	if s, raw := a.read("db-b", "db-a-2", "db-a-3"); s.Streams != transition.True || !slices.Equal(s.LocalMissing, []string{"db-a-2"}) {
		t.Fatalf("the reading does not name the missing instance: %+v from %s", s, raw)
	}
	freed("the other local instance is named", w, func() { a.set("synchronous_standby_names", `FIRST 2 ("db-b","db-a-3")`) })
	back(a2)
	a.set("synchronous_standby_names", pinnedForm)

	// The peer falls away: every write waits until the pin is released.
	b.stop()
	w = write()
	mustWait("the peer is away", w)
	if s, raw := a.read("db-b", "db-a-2", "db-a-3"); s.Streams != transition.False || len(s.LocalMissing) != 0 {
		t.Fatalf("the reading does not say that the peer is away: %+v from %s", s, raw)
	}
	freed("the release", w, func() { a.set("synchronous_standby_names", releasedForm) })

	// Why one local name and not all: two local ones would stand in for the peer.
	a.set("synchronous_standby_names", `FIRST 2 ("db-b","db-a-2","db-a-3")`)
	if !confirmed(write(), soon) {
		t.Fatal("two local names no longer stand in for the peer: the chart may name them all")
	}
	back(b)

	// Why a local one at all: with the peer alone a write is confirmed that no
	// local instance has.
	a2.stop()
	a3.stop()
	a.set("synchronous_standby_names", `FIRST 1 ("db-b")`)
	if !confirmed(write(), soon) {
		t.Fatal("the peer alone does not confirm")
	}
	back(a2)
	back(a3)
}

// The primary's node dies under load: every confirmed write is on the local
// instance that takes over and on the peer.
func TestPostgres_TheLossOfThePrimaryUnderLoadLosesNoConfirmedWrite(t *testing.T) {
	l := newLab(t)
	a := l.primary("db-a-1")
	a2, b := l.standby("db-a-2", a), l.standby("db-b", a)
	a.set("synchronous_standby_names", pinnedForm)

	var mu sync.Mutex
	var acked []string
	var load sync.WaitGroup
	for w := range 8 {
		load.Go(func() {
			for i := w*100000 + 1; ; i++ {
				if _, err := a.query(context.Background(), fmt.Sprintf("insert into t values (%d, repeat('z',2000))", i)); err != nil {
					return
				}
				mu.Lock()
				acked = append(acked, strconv.Itoa(i))
				mu.Unlock()
			}
		})
	}
	time.Sleep(5 * time.Second)
	a.kill()
	load.Wait()
	a2.promote()
	if len(acked) < 50 {
		t.Fatalf("only %d writes were confirmed: no load", len(acked))
	}
	for _, s := range []*pgServer{a2, b} {
		have := strings.Fields(s.sql("select i from t"))
		in := map[string]bool{}
		for _, i := range have {
			in[i] = true
		}
		lost := 0
		for _, i := range acked {
			if !in[i] {
				lost++
			}
		}
		if lost > 0 {
			t.Errorf("%s: %d of %d confirmed writes are not there", s.name, lost, len(acked))
		}
		t.Logf("%s: %d confirmed, %d rows", s.name, len(acked), len(have))
	}

	// The peer follows the new primary, or it has WAL the new primary never
	// got: then it is read as what it is, and nothing between.
	b.stop()
	b.follow(a2)
	b.start()
	time.Sleep(waits)
	s, raw := a2.read("db-b")
	t.Logf("the peer behind the new primary: %+v from %q", s, raw)
	a2.sql("insert into t values (-1, 'after')")
	arrives := func() bool { return b.sql("select count(*) from t where i = -1") == "1" }
	if s.Streams == transition.True {
		l.eventually("the peer that is read as following gets the next write", arrives)
	} else if time.Sleep(waits); arrives() {
		t.Errorf("the peer gets the writes and is read as not following: %+v from %q", s, raw)
	}
}
