package supportsessions

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
)

func count(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

// TestRegister_HoldsAsLongAsASessionCanLive: nothing is deleted while it
// matters and nothing is left afterwards, also what a crash left behind.
func TestRegister_HoldsAsLongAsASessionCanLive(t *testing.T) {
	now, dir := time.Now(), filepath.Join(t.TempDir(), "register")
	r := Directory(dir)
	s := Session{ID: "jti:1", Email: "support+a@org.example", Initiator: "a@b.example", IssuedAt: now, Expires: now.Add(endedsessions.Lifetime)}
	m, err := r.Begin(now, " A@B.example ")
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{r.Keep(s, "id-of-a"), r.Keep(s, "id-of-a"), r.Confirm(now, m), r.Confirm(now, m)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	old := filepath.Join(dir, "new-half")
	if err := os.WriteFile(old, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(old, now.Add(-2*leftover), now.Add(-2*leftover)); err != nil {
		t.Fatal(err)
	}
	again := Directory(dir) // a restart
	if kept, ended, err := again.Look(s.Expires, s); !kept || !ended || err != nil {
		t.Errorf("at the session's last moment: kept %v, ended %v, %v; want both", kept, ended, err)
	}
	sessions, removals, err := again.Open(s.Expires)
	if err != nil || len(sessions) != 1 || !sessions[0].Expires.Equal(s.Expires) || sessions[0].Initiator != s.Initiator || sessions[0].Ended ||
		len(removals) != 1 || removals[0].Person != "a@b.example" {
		t.Errorf("open: %+v, %+v, %v", sessions, removals, err)
	}
	for _, err := range []error{r.End(s), r.Settle(s), r.Told(now, m)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	if sessions, removals, err := again.Open(now); len(sessions)+len(removals) != 0 || err != nil {
		t.Errorf("once all is done: %+v, %+v, %v; want nothing open", sessions, removals, err)
	}
	if _, _, err := again.Open(now.Add(3 * endedsessions.Lifetime)); err != nil || count(t, dir) != 0 {
		t.Errorf("a day later: %d files, %v; want none", count(t, dir), err)
	}
}

// TestRegister_NamesNobodyInAFileName: the names of the files tell no address
// and no session id.
func TestRegister_NamesNobodyInAFileName(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "register")
	r := Directory(dir)
	if _, err := r.Begin(time.Now(), "a@b.example"); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if info, err := entry.Info(); err != nil || info.Mode().Perm() != 0o600 || strings.Contains(entry.Name(), "@") {
			t.Errorf("%s: mode %v, %v; want 0600 and no address", entry.Name(), info.Mode(), err)
		}
	}
}

func foreignCount(t *testing.T) float64 {
	t.Helper()
	var m dto.Metric
	if err := foreignFiles.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetGauge().GetValue()
}

// TestRegister_SkipsAForeignName: a file whose name the register did not write
// answers no question and stands in the way of none; the metric counts it.
func TestRegister_SkipsAForeignName(t *testing.T) {
	now, dir := time.Now(), filepath.Join(t.TempDir(), "register")
	r, s := Directory(dir), Session{ID: "jti:1", Email: "a@b.example", IssuedAt: now, Expires: now.Add(time.Hour)}
	m, err := r.Begin(now, s.Email)
	if err != nil {
		t.Fatal(err)
	}
	foreign := []string{"a.b.c." + kindRemoved, digest(s.Email) + ".x.1." + kindRemoved, "short.1.0." + kindEnded,
		digest(s.ID) + ".1.0.another", digest(s.ID) + ".1.." + kindEnded, "lost+found"}
	for _, name := range foreign {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, ended, err := r.Look(now, s); ended || err != nil {
		t.Errorf("before the removal: ended %v, %v; want neither", ended, err)
	}
	if n := foreignCount(t); n != float64(len(foreign)) {
		t.Errorf("the metric says %v files; want %d", n, len(foreign))
	}
	if err := r.Confirm(now, m); err != nil {
		t.Fatal(err)
	}
	if _, ended, err := r.Look(now, s); !ended || err != nil {
		t.Errorf("after the removal: ended %v, %v; want ended", ended, err)
	}
	if _, removals, err := r.Open(now); len(removals) != 1 || err != nil {
		t.Errorf("open: %+v, %v; want the one removal", removals, err)
	}
	for _, name := range foreign {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Errorf("a foreign file is not the register's to delete: %v", err)
		}
	}
	if _, _, err := r.Look(now, s); err != nil || foreignCount(t) != 0 {
		t.Errorf("once they are gone: the metric says %v, %v; want 0", foreignCount(t), err)
	}
}

// TestRegister_AnswersNothingItCannotRead: no volume, a folder that is gone and
// a removal of nobody are errors.
func TestRegister_AnswersNothingItCannotRead(t *testing.T) {
	now, s := time.Now(), Session{ID: "jti:1"}
	if _, _, err := Directory(filepath.Join(t.TempDir(), "no-volume", "register")).Look(now, s); err == nil {
		t.Error("without a volume: no error")
	}
	dir := filepath.Join(t.TempDir(), "register")
	r := Directory(dir)
	if _, err := r.Begin(now, "  "); err == nil {
		t.Error("a removal of nobody: no error")
	}
	if _, _, err := r.Look(now, s); err != nil {
		t.Errorf("an empty register: %v", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Look(now, s); err == nil {
		t.Error("a folder that is gone: no error")
	}
}
