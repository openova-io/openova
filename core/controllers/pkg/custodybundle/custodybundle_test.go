package custodybundle

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// raftStore refuses an entry the way the store's Raft storage does, and keeps
// the order of its writes.
type raftStore struct {
	kv     map[string]map[string]any
	puts   []string
	failAt int // the number of the write that fails, from 1; 0 = none
}

const maxEntry = 1 << 20

var errStore = errors.New("put failed due to value being too large")

func (s *raftStore) Get(_ context.Context, path string) (map[string]any, error) {
	return s.kv[path], nil
}

func (s *raftStore) Put(_ context.Context, path string, data map[string]any) error {
	s.puts = append(s.puts, path)
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if len(s.puts) == s.failAt || len(raw)+len(path)+256 >= maxEntry {
		return errStore
	}
	if s.kv == nil {
		s.kv = map[string]map[string]any{}
	}
	s.kv[path] = data
	return nil
}

// bundle returns n files of 40 KiB that do not compress, the same for a seed.
func bundle(n, seed int) map[string]string {
	files := map[string]string{}
	for i := 0; i < n; i++ {
		block := sha256.Sum256(fmt.Appendf(nil, "%d/%d", seed, i))
		var b []byte
		for len(b) < 40<<10 {
			b = append(b, block[:]...)
			block = sha256.Sum256(block[:])
		}
		files[fmt.Sprintf("region-%d/é/terraform-%d.tfstate", i%4, i)] = base64.StdEncoding.EncodeToString(b)
	}
	return files
}

func who() map[string]any { return map[string]any{"deploymentId": "dep-1", "releaseToken": "t"} }

func TestABundleOfAnySizeIsReadBackWhole(t *testing.T) {
	for _, n := range []int{1, 5, 60, 400} { // the last one is about 21 MiB
		s := &raftStore{}
		files := bundle(n, 1)
		if err := Write(context.Background(), s, who(), files); err != nil {
			t.Fatalf("%d files: %v", n, err)
		}
		if last := s.puts[len(s.puts)-1]; last != Path {
			t.Fatalf("%d files: the last write is %s, not the index", n, last)
		}
		index := s.kv[Path]
		if index["deploymentId"] != "dep-1" || index["releaseToken"] != "t" {
			t.Fatalf("%d files: the index does not say whose bundle it is", n)
		}
		got, err := Files(context.Background(), index, s.Get)
		if err != nil || !reflect.DeepEqual(got, files) {
			t.Fatalf("%d files: not read back whole: %v", n, err)
		}
	}
}

func TestAHalfWrittenBundleIsNeverTheOneTheIndexNames(t *testing.T) {
	ctx := context.Background()
	s := &raftStore{}
	first, second := bundle(30, 1), bundle(30, 2)
	if err := Write(ctx, s, who(), first); err != nil {
		t.Fatal(err)
	}
	writes := len(s.puts)
	// Each write of the second bundle fails once, the index last.
	for at := 1; at <= writes; at++ {
		c := &raftStore{kv: map[string]map[string]any{}, failAt: at}
		for k, v := range s.kv {
			c.kv[k] = v
		}
		if err := Write(ctx, c, who(), second); !errors.Is(err, errStore) {
			t.Fatalf("write %d failed and Write says %v", at, err)
		}
		got, err := Files(ctx, c.kv[Path], c.Get)
		if err != nil || !reflect.DeepEqual(got, first) {
			t.Fatalf("after the failed write %d the index does not name the first bundle: %v", at, err)
		}
		// The repeat goes on where it stopped.
		c.failAt, c.puts = 0, nil
		if err := Write(ctx, c, who(), second); err != nil {
			t.Fatal(err)
		}
		if want := writes - at + 1; len(c.puts) != want {
			t.Fatalf("the repeat after write %d wrote %d entries, not %d", at, len(c.puts), want)
		}
		if got, err := Files(ctx, c.kv[Path], c.Get); err != nil || !reflect.DeepEqual(got, second) {
			t.Fatalf("the repeat after write %d is not whole: %v", at, err)
		}
	}
}

func TestARepeatWritesOnlyTheIndex(t *testing.T) {
	s := &raftStore{}
	for i := 0; i < 2; i++ {
		s.puts = nil
		if err := Write(context.Background(), s, who(), bundle(30, 1)); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(s.puts, []string{Path}) {
		t.Fatalf("the repeat wrote %d entries", len(s.puts))
	}
}

func TestABundleThatIsNotWholeIsAnError(t *testing.T) {
	ctx := context.Background()
	errGet := errors.New("no leader")
	for name, tc := range map[string]struct {
		damage func(s *raftStore, index map[string]any, part string)
		want   string
	}{
		"a part is missing":    {func(s *raftStore, _ map[string]any, p string) { delete(s.kv, p) }, "part 2 of"},
		"a part is another":    {func(s *raftStore, _ map[string]any, p string) { s.kv[p] = map[string]any{"data": "AAAA"} }, "are not the"},
		"a part is no base64":  {func(s *raftStore, _ map[string]any, p string) { s.kv[p] = map[string]any{"data": "%"} }, "not base64"},
		"fewer parts":          {func(_ *raftStore, i map[string]any, _ string) { i["parts"] = "2" }, "number of bytes"},
		"no number of parts":   {func(_ *raftStore, i map[string]any, _ string) { delete(i, "parts") }, "number of parts"},
		"far too many parts":   {func(_ *raftStore, i map[string]any, _ string) { i["parts"] = "4097" }, "number of parts"},
		"no digest":            {func(_ *raftStore, i map[string]any, _ string) { i["sha256"] = "../../x" }, "no digest"},
		"a form of the future": {func(_ *raftStore, i map[string]any, _ string) { i["form"] = "parts/v2" }, "does not read"},
	} {
		t.Run(name, func(t *testing.T) {
			s := &raftStore{}
			if err := Write(ctx, s, who(), bundle(30, 1)); err != nil {
				t.Fatal(err)
			}
			tc.damage(s, s.kv[Path], s.puts[1])
			files, err := Files(ctx, s.kv[Path], s.Get)
			if files != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %d files and the error %v, want %q", len(files), err, tc.want)
			}
		})
	}
	// A store that does not answer stays recognizable: the caller waits.
	s := &raftStore{}
	if err := Write(ctx, s, who(), bundle(1, 1)); err != nil {
		t.Fatal(err)
	}
	_, err := Files(ctx, s.kv[Path], func(context.Context, string) (map[string]any, error) { return nil, errGet })
	if !errors.Is(err, errGet) {
		t.Fatalf("the store's own error is lost: %v", err)
	}
}

func TestTheFormOfAnEarlierHandOverIsRead(t *testing.T) {
	files := bundle(3, 1)
	raw, err := json.Marshal(files)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Files(context.Background(), map[string]any{"deploymentId": "dep-1", "files": string(raw)}, nil)
	if err != nil || !reflect.DeepEqual(got, files) {
		t.Fatalf("the one-entry form is not read: %v", err)
	}
	if _, err := Files(context.Background(), map[string]any{"files": "{"}, nil); err == nil {
		t.Fatal("a cut one-entry bundle was read")
	}
}

func TestAFieldOfTheIndexCannotBeReplaced(t *testing.T) {
	for _, k := range []string{"form", "parts", "bytes", "sha256", "files"} {
		if err := Write(context.Background(), &raftStore{}, map[string]any{k: "x"}, bundle(1, 1)); err == nil {
			t.Fatalf("the field %s was replaced", k)
		}
	}
}

// List and Remove make raftStore a Remover; removals counts in puts as well, so
// failAt ends a removal too.
func (s *raftStore) List(_ context.Context, path string) ([]string, error) {
	seen, names := map[string]bool{}, []string{}
	for p := range s.kv {
		rest, below := strings.CutPrefix(p, path+"/")
		if !below {
			continue
		}
		name, _, folder := strings.Cut(rest, "/")
		if folder {
			name += "/"
		}
		if !seen[name] {
			seen[name], names = true, append(names, name)
		}
	}
	return names, nil
}

func (s *raftStore) Remove(_ context.Context, path string) error {
	s.puts = append(s.puts, path)
	if len(s.puts) == s.failAt {
		return errStore
	}
	delete(s.kv, path)
	return nil
}

// TestARemovedBundleLeavesNothing: the parts of an earlier hand-over go too,
// nothing outside the bundle does, a removal that ends anywhere leaves no index,
// and the repeat finishes it.
func TestARemovedBundleLeavesNothing(t *testing.T) {
	ctx := context.Background()
	s := &raftStore{}
	for seed := 1; seed <= 2; seed++ {
		if err := Write(ctx, s, who(), bundle(30, seed)); err != nil {
			t.Fatal(err)
		}
	}
	entries := len(s.kv)
	s.kv[Path+"-other"] = map[string]any{"a": "1"}
	for at := 1; at <= entries+1; at++ {
		c := &raftStore{kv: map[string]map[string]any{}, failAt: at}
		for k, v := range s.kv {
			c.kv[k] = v
		}
		if err := Remove(ctx, c); (err != nil) != (at <= entries) {
			t.Fatalf("a removal of %d entries with number %d refused says %v", entries, at, err)
		}
		if at > 1 && c.kv[Path] != nil {
			t.Fatalf("removal %d was refused and the index is still there", at)
		}
		c.failAt = 0
		if err := Remove(ctx, c); err != nil || len(c.kv) != 1 {
			t.Fatalf("the repeat after removal %d leaves %d entries: %v", at, len(c.kv)-1, err)
		}
	}
}
