package release

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/pivot"
	"github.com/openova-io/openova/core/controllers/pkg/custodybundle"
)

// bucketStates are the states a read of the Sovereign's own bucket finds: what
// a test put there (stored), and else each state of the custody bundle as the
// pivot took it over.
func (f *fixture) bucketStates(ctx context.Context) ([]pivot.StoredState, error) {
	if f.stored != nil {
		return f.stored, nil
	}
	rec := f.store.data[custodyPath]
	files, err := custodybundle.Files(ctx, rec, f.store.get)
	if err != nil {
		return nil, err
	}
	var out []pivot.StoredState
	for name, v := range files {
		if name != stateName && !strings.HasSuffix(name, "/"+stateName) {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return nil, err
		}
		st, err := pivot.StateOf(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, pivot.StoredState{Key: "bucket/" + name, File: name, Held: true, State: st, Recorded: st, Handed: st})
	}
	return out, nil
}

// freeze keeps the states of the bucket as they are now, whatever the custody
// bundle becomes, and returns the one of file.
func (f *fixture) freeze(t *testing.T, file string) *pivot.StoredState {
	t.Helper()
	all, err := f.bucketStates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	f.stored = all
	for i := range all {
		if all[i].File == file {
			return &all[i]
		}
	}
	t.Fatalf("the bucket holds no %s", file)
	return nil
}

// hand puts one state into the custody bundle, as the parent does when it sends
// a newer one, and with a new unit its variables.
func (f *fixture) hand(t *testing.T, file, lineage string, serial int) {
	t.Helper()
	var files map[string]string
	if err := json.Unmarshal([]byte(f.store.data[custodyPath]["files"].(string)), &files); err != nil {
		t.Fatal(err)
	}
	files[file] = base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf(`{"version":4,"serial":%d,"lineage":%q}`, serial, lineage)))
	if vars := strings.TrimSuffix(file, stateName) + varsName; files[vars] == "" {
		files[vars] = base64.StdEncoding.EncodeToString([]byte(unitVars))
	}
	b, _ := json.Marshal(files)
	f.store.data[custodyPath]["files"] = string(b)
}

const (
	unitFile  = "tofu-state/provisioner-access/terraform.tfstate"
	cloudFile = "dep-1~r1/terraform.tfstate"
	cloudUnit = "dep-1~r1/tofu-state/u/terraform.tfstate"
)

func allStates(t *testing.T) *fixture {
	f := twoClouds(t)
	f.withFiles(stateName, unitFile, cloudFile, cloudUnit)
	return f
}

// TestNoReleaseCallWithoutTheStateInTheOwnBucket: the parent's copy may be the
// only good one left, so the bucket is read right before the call. Whatever is
// wrong with one state there, of whichever cloud, the parent is not called,
// the error names the state and the pivot runs again.
func TestNoReleaseCallWithoutTheStateInTheOwnBucket(t *testing.T) {
	for _, file := range []string{stateName, unitFile, cloudFile, cloudUnit} {
		for name, harm := range map[string]func(*pivot.StoredState){
			"removed":         func(s *pivot.StoredState) { s.Held, s.State = false, pivot.State{} },
			"an older one":    func(s *pivot.StoredState) { s.State.Serial = 2 },
			"another lineage": func(s *pivot.StoredState) { s.State.Lineage = "lin-other" },
			"other resources": func(s *pivot.StoredState) { s.State.Sum = "other" },
			"never recorded":  func(s *pivot.StoredState) { s.Recorded = pivot.State{} },
		} {
			t.Run(name+" "+file, func(t *testing.T) {
				f := allStates(t)
				harm(f.freeze(t, file))
				_, err := run(context.Background(), f.cfg, f.d)
				if err == nil || f.calls != 0 || !strings.Contains(err.Error(), "bucket/"+file) || !strings.Contains(err.Error(), "is not asked to erase its copy") {
					t.Errorf("%v, %d calls of the parent", err, f.calls)
				}
				if st := f.status(); st[ownerwait.KeyPivotOwed] != "true" || st[subKey("release-call")] != "" {
					t.Errorf("the pivot is not owed, or the call counts as done: %v", st)
				}
			})
		}
	}
	t.Run("in the bundle and never pushed", func(t *testing.T) {
		f := allStates(t)
		f.freeze(t, unitFile)
		f.hand(t, "tofu-state/later/terraform.tfstate", "lin-1", 1)
		if _, err := run(context.Background(), f.cfg, f.d); err == nil || f.calls != 0 || !strings.Contains(err.Error(), "tofu-state/later/terraform.tfstate") || f.status()[ownerwait.KeyPivotOwed] != "true" {
			t.Errorf("%v, %d calls of the parent", err, f.calls)
		}
	})
	t.Run("newer than what was handed, with a later one recorded", func(t *testing.T) {
		f := allStates(t)
		s := f.freeze(t, unitFile)
		s.State.Serial, s.Recorded.Serial = 8, 8 // the Sovereign's own
		f.hand(t, unitFile, "lin-1", 7)
		if _, err := run(context.Background(), f.cfg, f.d); err == nil || f.calls != 0 || !strings.Contains(err.Error(), "bucket/"+unitFile) || f.status()[ownerwait.KeyPivotOwed] != "true" {
			t.Errorf("%v, %d calls of the parent", err, f.calls)
		}
	})
	t.Run("not read in time", func(t *testing.T) {
		f := allStates(t)
		f.cfg.readLimit = 10 * time.Millisecond
		f.d.states = func(ctx context.Context) ([]pivot.StoredState, error) {
			<-ctx.Done()
			return nil, errors.New("signal: killed")
		}
		if _, err := run(context.Background(), f.cfg, f.d); err == nil || f.calls != 0 || !errors.Is(err, ops.ErrTransient) {
			t.Errorf("%v, %d calls of the parent", err, f.calls)
		}
	})
	t.Run("not readable", func(t *testing.T) {
		f := allStates(t)
		f.d.states = func(context.Context) ([]pivot.StoredState, error) { return nil, ops.Transient(errors.New("no answer")) }
		if _, err := run(context.Background(), f.cfg, f.d); err == nil || f.calls != 0 || !errors.Is(err, ops.ErrTransient) || f.status()[ownerwait.KeyPivotOwed] != "" {
			t.Errorf("%v, %d calls of the parent", err, f.calls)
		}
	})
}

// TestANewerBundleIsTakenOverBeforeTheRelease: the parent sent a newer state
// after the take-over. The parent keeps its copy and the pivot is owed; once
// that has run, the release goes on and names the newer state. It is found also
// when it arrives while the bucket is read.
func TestANewerBundleIsTakenOverBeforeTheRelease(t *testing.T) {
	for _, during := range []bool{false, true} {
		for _, file := range []string{stateName, unitFile} {
			f := allStates(t)
			s := f.freeze(t, file)
			f.d.states = func(ctx context.Context) ([]pivot.StoredState, error) {
				if during {
					f.hand(t, file, "lin-1", 4)
				}
				return f.bucketStates(ctx)
			}
			if !during {
				f.hand(t, file, "lin-1", 4)
			}
			if _, err := run(context.Background(), f.cfg, f.d); err == nil || f.calls != 0 || f.status()[ownerwait.KeyPivotOwed] != "true" || !strings.Contains(err.Error(), "bucket/"+file) {
				t.Fatalf("%s: %v, %d calls of the parent", file, err, f.calls)
			}
			// The pivot's next run, as pivot.TestANewerBundleIsTakenOver has it.
			s.State.Serial, s.Recorded.Serial, s.Handed.Serial = 4, 4, 4
			if _, err := run(context.Background(), f.cfg, f.d); err != nil || f.calls != 1 || f.status()[ownerwait.KeyPivotOwed] != "" {
				t.Fatalf("%s: after the pivot: %v, %d calls of the parent", file, err, f.calls)
			}
			if want := map[string]float64{stateName: 4, unitFile: 3}[file]; f.body["stateSerial"] != want {
				t.Errorf("%s: the call names the serial %v, want %v", file, f.body["stateSerial"], want)
			}
		}
	}
}

// TestTheSovereignMayHaveWrittenItsStatesOn: a state its own Workspace changed
// since is newer than the parent's and no reason to stop. The call names the
// parent's serial, so a parent that wrote on as well still refuses it.
func TestTheSovereignMayHaveWrittenItsStatesOn(t *testing.T) {
	f := allStates(t)
	s := f.freeze(t, stateName)
	s.State.Serial, s.State.Sum = 9, "later"
	if _, err := run(context.Background(), f.cfg, f.d); err != nil || f.calls != 1 || f.body["stateSerial"] != float64(3) {
		t.Errorf("%v, %d calls of the parent, body %v", err, f.calls, f.body)
	}
}
