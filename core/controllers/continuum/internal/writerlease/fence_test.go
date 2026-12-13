package writerlease

import (
	"context"
	"errors"
	"testing"

	"github.com/openova-io/openova/core/controllers/continuum/internal/controller"
)

type memStore struct {
	files  map[string]string
	writes []string
}

func (m *memStore) Read(_ context.Context, _ controller.Repo, path string) ([]byte, string, bool, error) {
	d, ok := m.files[path]
	return []byte(d), "sha-" + path, ok, nil
}

func (m *memStore) Write(_ context.Context, _ controller.Repo, path string, data []byte, _, _ string) error {
	m.files[path] = string(data)
	m.writes = append(m.writes, path)
	return nil
}

// The Continuum commits only while its region holds the writer lease; a
// refused write is the conflict answer, so the controller re-reads.
func TestFenceCommitsOnlyWhileHeld(t *testing.T) {
	ctx := context.Background()
	repo := controller.Repo{Owner: "openova", Name: "sovereign-regions"}
	for _, c := range []struct {
		name  string
		holds func() bool
		want  bool
	}{
		{"no lease wired", nil, false},
		{"lease not held", func() bool { return false }, false},
		{"lease held", func() bool { return true }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := &memStore{files: map[string]string{"a.yaml": "x"}}
			f := Fence{Store: m, Holds: c.holds}
			err := f.Write(ctx, repo, "b.yaml", []byte("y"), "", "msg")
			if c.want {
				if err != nil || len(m.writes) != 1 || m.files["b.yaml"] != "y" {
					t.Fatalf("held: err=%v writes=%v, want b.yaml written", err, m.writes)
				}
			} else if !errors.Is(err, controller.ErrConflict) || len(m.writes) != 0 {
				t.Fatalf("not held: err=%v writes=%v, want ErrConflict and no write", err, m.writes)
			}
			data, sha, found, err := f.Read(ctx, repo, "a.yaml")
			if err != nil || !found || string(data) != "x" || sha != "sha-a.yaml" {
				t.Fatalf("read through the fence: %q %q %v %v", data, sha, found, err)
			}
		})
	}
}
