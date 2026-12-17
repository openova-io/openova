package cloudvalues

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// memStore is a store in memory; fail makes the read or the write of a path
// fail, and puts counts the writes.
type memStore struct {
	kv   map[string]map[string]interface{}
	fail map[string]bool
	puts int
}

func newStore() *memStore {
	return &memStore{kv: map[string]map[string]interface{}{}, fail: map[string]bool{}}
}

func (s *memStore) Get(_ context.Context, path string) (map[string]interface{}, error) {
	if s.fail["get "+path] {
		return nil, errors.New("store unavailable")
	}
	return s.kv[path], nil
}

func (s *memStore) Put(_ context.Context, path string, data map[string]interface{}) error {
	if s.fail["put "+path] {
		return errors.New("permission denied")
	}
	s.puts++
	s.kv[path] = data
	return nil
}

const huaweiMap = `values:
  - input: huawei_access_key
    readers: [velero/velero-objectstorage-credentials]
  - input: huawei_secret_key
    readers: [velero/s3-secret-key, machine-ops/cloud-credential]
`

const (
	ownAK = "own-ak-fixture-0001"
	ownSK = "own-sk-fixture-0002"
)

func inputs() map[string]string {
	return map[string]string{"huawei_access_key": ownAK, "huawei_secret_key": ownSK, "huawei_project_id": "p"}
}

func mustParse(t *testing.T, raw string) *Map {
	t.Helper()
	m, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestWriteEveryReaderInEveryRegion: each input reaches each of its reader
// paths in the own store and in each peer store, under key password.
func TestWriteEveryReaderInEveryRegion(t *testing.T) {
	own, peer := newStore(), newStore()
	written, kept, err := Write(context.Background(), mustParse(t, huaweiMap), inputs(), []Region{{"a", own}, {"b", peer}})
	if err != nil {
		t.Fatal(err)
	}
	if written != 6 || kept != 0 {
		t.Fatalf("written %d kept %d, want 6 and 0", written, kept)
	}
	for _, s := range []*memStore{own, peer} {
		want := map[string]string{
			"openova/apps/velero/velero-objectstorage-credentials/e1": ownAK,
			"openova/apps/velero/s3-secret-key/e1":                    ownSK,
			"openova/apps/machine-ops/cloud-credential/e1":            ownSK,
		}
		if len(s.kv) != len(want) {
			t.Fatalf("the store holds %d paths, want %d", len(s.kv), len(want))
		}
		for path, v := range want {
			if got, _ := s.kv[path][Key].(string); got != v || len(s.kv[path]) != 1 {
				t.Fatalf("%s holds %v, want the one key %s", path, s.kv[path], Key)
			}
		}
	}
}

// TestWriteSkipsAPathThatHoldsTheValue: a path that holds the value is not
// written again; a path that holds another value is.
func TestWriteSkipsAPathThatHoldsTheValue(t *testing.T) {
	own := newStore()
	own.kv["openova/apps/velero/velero-objectstorage-credentials/e1"] = map[string]interface{}{Key: ownAK}
	own.kv["openova/apps/velero/s3-secret-key/e1"] = map[string]interface{}{Key: "the bootstrap key"}
	written, kept, err := Write(context.Background(), mustParse(t, huaweiMap), inputs(), []Region{{"a", own}})
	if err != nil {
		t.Fatal(err)
	}
	if written != 2 || kept != 1 || own.puts != 2 {
		t.Fatalf("written %d kept %d puts %d, want 2, 1 and 2", written, kept, own.puts)
	}
	if got, _ := own.kv["openova/apps/velero/s3-secret-key/e1"][Key].(string); got != ownSK {
		t.Fatal("a path that held another value was not written")
	}
	written, kept, err = Write(context.Background(), mustParse(t, huaweiMap), inputs(), []Region{{"a", own}})
	if err != nil || written != 0 || kept != 3 || own.puts != 2 {
		t.Fatalf("a second run wrote %d (kept %d, puts %d, %v), want nothing", written, kept, own.puts, err)
	}
}

// TestNoMapWritesNothing: a pack without a map writes nothing.
func TestNoMapWritesNothing(t *testing.T) {
	m, err := Load(t.TempDir())
	if err != nil || m != nil {
		t.Fatalf("a pack without a map loads %v, %v; want nil, nil", m, err)
	}
	own := newStore()
	written, kept, err := Write(context.Background(), m, inputs(), []Region{{"a", own}})
	if err != nil || written != 0 || kept != 0 || own.puts != 0 {
		t.Fatalf("a pack without a map wrote %d, kept %d: %v", written, kept, err)
	}
}

// TestLoadReadsThePacksMap: the map is read from the pack's folder; a map
// that is not a file is an error, not an absent map.
func TestLoadReadsThePacksMap(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "workspaces"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, File), []byte(huaweiMap), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := Load(dir)
	if err != nil || m == nil || len(m.Values) != 2 {
		t.Fatalf("Load = %v, %v", m, err)
	}
	bad := t.TempDir()
	if err := os.MkdirAll(filepath.Join(bad, File), 0o700); err != nil {
		t.Fatal(err)
	}
	if m, err := Load(bad); err == nil || m != nil {
		t.Fatal("a map that cannot be read loaded as absent")
	}
}

// TestParseRefusesABadMap: an unknown key, an input without a name or a
// reader, and a reader that is not <namespace>/<name> are refused.
func TestParseRefusesABadMap(t *testing.T) {
	for name, raw := range map[string]string{
		"unknown key":     "values:\n  - input: a\n    readers: [velero/x]\n    to: [y]\n",
		"no input":        "values:\n  - readers: [velero/x]\n",
		"no reader":       "values:\n  - input: a\n",
		"reader no slash": "values:\n  - input: a\n    readers: [velero]\n",
		"reader escapes":  "values:\n  - input: a\n    readers: [../x]\n",
		"reader deeper":   "values:\n  - input: a\n    readers: [velero/x/y]\n",
		"reader dot":      "values:\n  - input: a\n    readers: [velero/x.y]\n",
		"empty file":      "",
		"no values":       "values: []\n",
	} {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("%s: the map was accepted", name)
		}
	}
}

// TestWriteFailures: an input the hand-over lacks, a failed read and a failed
// write stop the write with an error that holds no value; a failed read is
// never taken for an absent value.
func TestWriteFailures(t *testing.T) {
	m := mustParse(t, huaweiMap)
	lacking := inputs()
	delete(lacking, "huawei_secret_key")
	if _, _, err := Write(context.Background(), m, lacking, []Region{{"a", newStore()}}); err == nil {
		t.Fatal("an input the hand-over lacks was not an error")
	}
	for _, point := range []string{"get openova/apps/velero/s3-secret-key/e1", "put openova/apps/velero/s3-secret-key/e1"} {
		peer := newStore()
		peer.fail[point] = true
		_, _, err := Write(context.Background(), m, inputs(), []Region{{"a", newStore()}, {"b", peer}})
		if err == nil {
			t.Fatalf("%s: no error", point)
		}
		if strings.Contains(err.Error(), ownAK) || strings.Contains(err.Error(), ownSK) || !strings.Contains(err.Error(), "region b") {
			t.Fatalf("%s: the error %q holds a value or no region", point, err)
		}
		if strings.HasPrefix(point, "get") && peer.kv["openova/apps/velero/s3-secret-key/e1"] != nil {
			t.Fatal("a failed read was taken for an absent value")
		}
	}
}

// TestCheckNamesThePathThatLacksTheValue: Check passes only when every reader
// path of every region holds its input's value; otherwise it names the first
// that does not, without the value, and writes nothing.
func TestCheckNamesThePathThatLacksTheValue(t *testing.T) {
	m := mustParse(t, huaweiMap)
	own, peer := newStore(), newStore()
	regions := []Region{{"a", own}, {"b", peer}}
	if _, _, err := Write(context.Background(), m, inputs(), regions); err != nil {
		t.Fatal(err)
	}
	if missing, err := Check(context.Background(), m, inputs(), regions); err != nil || missing != "" {
		t.Fatalf("Check of a written map = %q, %v; want nothing missing", missing, err)
	}
	peer.kv["openova/apps/machine-ops/cloud-credential/e1"] = map[string]interface{}{Key: "the bootstrap key"}
	delete(own.kv, "openova/apps/velero/s3-secret-key/e1")
	puts := own.puts + peer.puts
	missing, err := Check(context.Background(), m, inputs(), regions)
	if err != nil || missing != "region a: openova/apps/velero/s3-secret-key/e1" {
		t.Fatalf("Check = %q, %v; want the own region's absent path", missing, err)
	}
	own.kv["openova/apps/velero/s3-secret-key/e1"] = map[string]interface{}{Key: ownSK}
	if missing, _ = Check(context.Background(), m, inputs(), regions); missing != "region b: openova/apps/machine-ops/cloud-credential/e1" {
		t.Fatalf("Check = %q; want the peer path that holds another value", missing)
	}
	if own.puts+peer.puts != puts {
		t.Fatal("Check wrote a value")
	}
	peer.fail["get openova/apps/machine-ops/cloud-credential/e1"] = true
	if _, err = Check(context.Background(), m, inputs(), regions); err == nil || strings.Contains(err.Error(), ownSK) {
		t.Fatalf("a failed read is %v; want an error without the value", err)
	}
	lacking := inputs()
	delete(lacking, "huawei_access_key")
	if _, err = Check(context.Background(), m, lacking, regions); err == nil {
		t.Fatal("an input the hand-over lacks was not an error")
	}
}
