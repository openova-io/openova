// Package cloudvalues reads the map workspaces/cloud-values.yaml of a
// provider pack and writes the values it names to the secrets store of each
// region of the Sovereign.
//
// The map names, for each hand-over input (a sensitive variable of the pack's
// bootstrap module), the reader paths <reader namespace>/<value name> that
// read it after the hand-over. Write puts the input's value at
// openova/apps/<reader path>/e1, key password, of each region's store, and
// skips a path that already holds that value. A pack without a map has
// nothing to write. The values stay in memory: no value is in an error.
package cloudvalues

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"

	"sigs.k8s.io/yaml"
)

// File is the map's path below the pack's folder infra/providers/<pack>.
const File = "workspaces/cloud-values.yaml"

// Key is the key of a reader path's value.
const Key = "password"

// Map is a pack's map of hand-over inputs to reader paths.
type Map struct {
	Values []Value `json:"values"`
}

// Value is one input and the reader paths that read it.
type Value struct {
	Input   string   `json:"input"`
	Readers []string `json:"readers"`
}

var (
	readerPath = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?/[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	inputName  = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)
)

// Load reads the map of the pack folder dir. It returns nil when the pack has
// no map; any other failure to read it is an error.
func Load(dir string) (*Map, error) {
	raw, err := os.ReadFile(dir + "/" + File) // #nosec G304 -- the pack folder of the run's own tree
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", File, err)
	}
	return Parse(raw)
}

// Parse reads a map and checks each input name and reader path. A map that
// names no value is refused: a pack without values has no map.
func Parse(raw []byte) (*Map, error) {
	m := &Map{}
	if err := yaml.UnmarshalStrict(raw, m); err != nil {
		return nil, fmt.Errorf("%s is not a map of cloud values: %w", File, err)
	}
	if len(m.Values) == 0 {
		return nil, fmt.Errorf("%s names no value", File)
	}
	for i, v := range m.Values {
		if !inputName.MatchString(v.Input) {
			return nil, fmt.Errorf("%s: entry %d has no input name", File, i)
		}
		if len(v.Readers) == 0 {
			return nil, fmt.Errorf("%s: input %s has no reader path", File, v.Input)
		}
		for _, r := range v.Readers {
			if !readerPath.MatchString(r) {
				return nil, fmt.Errorf("%s: input %s: %q is not a reader path <namespace>/<name>", File, v.Input, r)
			}
		}
	}
	return m, nil
}

// ReaderPath is the store path of reader path r.
func ReaderPath(r string) string { return "openova/apps/" + r + "/e1" }

// Store reads and writes KV values of one region's secrets store. Get
// returns nil when the path holds no value.
type Store interface {
	Get(ctx context.Context, path string) (map[string]interface{}, error)
	Put(ctx context.Context, path string, data map[string]interface{}) error
}

// Region is one region's store.
type Region struct {
	Name  string
	Store Store
}

// Check reads each reader path of m in the store of each region and returns
// the first that does not hold its input's value from inputs, as "region
// <name>: <path>"; "" when every path holds it. It writes nothing, and no
// value is in what it returns.
func Check(ctx context.Context, m *Map, inputs map[string]string, regions []Region) (string, error) {
	if m == nil {
		return "", nil
	}
	for _, v := range m.Values {
		value, ok := inputs[v.Input]
		if !ok || value == "" {
			return "", fmt.Errorf("the hand-over inputs hold no value %s, which %s maps", v.Input, File)
		}
		for _, reg := range regions {
			for _, r := range v.Readers {
				path := ReaderPath(r)
				have, err := reg.Store.Get(ctx, path)
				if err != nil {
					return "", fmt.Errorf("region %s: read %s: %w", reg.Name, path, err)
				}
				if s, _ := have[Key].(string); s != value {
					return "region " + reg.Name + ": " + path, nil
				}
			}
		}
	}
	return "", nil
}

// Write writes each input of m from inputs to each of its reader paths in the
// store of each region, and returns the number of paths written and kept. An
// input of the map that inputs lacks, a failed read and a failed write are
// errors; none of them holds a value.
func Write(ctx context.Context, m *Map, inputs map[string]string, regions []Region) (written, kept int, err error) {
	if m == nil {
		return 0, 0, nil
	}
	for _, v := range m.Values {
		value, ok := inputs[v.Input]
		if !ok || value == "" {
			return written, kept, fmt.Errorf("the hand-over inputs hold no value %s, which %s maps", v.Input, File)
		}
		for _, reg := range regions {
			for _, r := range v.Readers {
				path := ReaderPath(r)
				have, err := reg.Store.Get(ctx, path)
				if err != nil {
					return written, kept, fmt.Errorf("region %s: read %s: %w", reg.Name, path, err)
				}
				if s, _ := have[Key].(string); s == value {
					kept++
					continue
				}
				if err := reg.Store.Put(ctx, path, map[string]interface{}{Key: value}); err != nil {
					return written, kept, fmt.Errorf("region %s: write %s: %w", reg.Name, path, err)
				}
				written++
			}
		}
	}
	return written, kept, nil
}
