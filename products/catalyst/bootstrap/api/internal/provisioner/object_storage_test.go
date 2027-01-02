package provisioner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// storeInside points the engine at a copy of the repository's packs in which
// the object store of the named providers is inside the Sovereign. Nothing
// else differs: each other file is the real one.
func storeInside(t *testing.T, names ...string) {
	t.Helper()
	real, err := filepath.Abs(ProvidersDir)
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	packs, err := os.ReadDir(real)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range packs {
		if err := os.Symlink(filepath.Join(real, p.Name()), filepath.Join(tmp, p.Name())); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range names {
		dst := filepath.Join(tmp, name)
		if err := os.Remove(dst); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dst, 0o700); err != nil {
			t.Fatal(err)
		}
		files, err := os.ReadDir(filepath.Join(real, name))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if f.Name() == "profile.yaml" {
				continue
			}
			if err := os.Symlink(filepath.Join(real, name, f.Name()), filepath.Join(dst, f.Name())); err != nil {
				t.Fatal(err)
			}
		}
		doc, err := os.ReadFile(filepath.Join(real, name, "profile.yaml")) //nolint:gosec // a pack of this repository
		if err != nil {
			t.Fatal(err)
		}
		const field = "objectStorage: {checksumAlgorithm:"
		if strings.Count(string(doc), field) != 1 {
			t.Fatalf("the profile of %s does not hold %q once", name, field)
		}
		said := strings.Replace(string(doc), field, "objectStorage: {inside: true, checksumAlgorithm:", 1)
		if err := os.WriteFile(filepath.Join(dst, "profile.yaml"), []byte(said), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	prev := ProvidersDir
	ProvidersDir = tmp
	t.Cleanup(func() { ProvidersDir = prev })
}

// TestCheckObjectStorage: a pack needs the store outside the Sovereign and
// its three values, as every cloud's pack does, and only a pack whose profile
// says that its store is inside is installed without them. Half an answer is
// refused for both, by the name of the value that is missing and without a
// word of the keys.
func TestCheckObjectStorage(t *testing.T) {
	const region, id, secret = "object storage region", "object storage access key", "object storage secret key"
	for name, c := range map[string]struct {
		inside bool
		drop   string // the values the request does not give
		want   string // the refusal, "" for an accepted request
	}{
		"outside, all three":      {false, "", ""},
		"outside, none":           {false, "ris", region},
		"outside, no region":      {false, "r", region},
		"outside, no access key":  {false, "i", id},
		"outside, no secret key":  {false, "s", secret},
		"inside, none":            {true, "ris", ""},
		"inside, all three":       {true, "", ""},
		"inside, a region alone":  {true, "is", id},
		"inside, no region":       {true, "r", region},
		"inside, no secret key":   {true, "s", secret},
		"inside, no bucket":       {true, "risb", "object storage bucket name is required"},
		"inside, a foreign name":  {true, "risB", "does not match S3 naming rules"},
		"outside, a foreign name": {false, "B", "does not match S3 naming rules"},
	} {
		t.Run(name, func(t *testing.T) {
			if c.inside {
				storeInside(t, "hetzner")
			}
			req := validBase()
			key, hidden := req.ObjectStorageAccessKey, req.ObjectStorageSecretKey
			for _, d := range c.drop {
				switch d {
				case 'r':
					req.ObjectStorageRegion = " "
				case 'i':
					req.ObjectStorageAccessKey = ""
				case 's':
					req.ObjectStorageSecretKey = ""
				case 'b':
					req.ObjectStorageBucket = ""
				case 'B':
					req.ObjectStorageBucket = "Not_A_Bucket"
				}
			}
			err := req.checkObjectStorage()
			if c.want == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			if strings.Contains(err.Error(), key) || strings.Contains(err.Error(), hidden) {
				t.Errorf("the refusal repeats a key: %v", err)
			}
		})
	}
}

// TestValidate_JudgesTheObjectStorage: the whole check of a request holds the
// rules above. The adapter of a cloud asks for its store's values on their own
// fields first, so the bucket's name shows that the engine's rule is reached.
func TestValidate_JudgesTheObjectStorage(t *testing.T) {
	good := validBase()
	good.Region = "fsn1"
	if err := good.Validate(); err != nil {
		t.Fatalf("refused: %v", err)
	}
	for name, spoil := range map[string]func(*Request){
		"a foreign name": func(r *Request) { r.ObjectStorageBucket = "Not_A_Bucket" },
		"none of the three values": func(r *Request) {
			r.ObjectStorageRegion, r.ObjectStorageAccessKey, r.ObjectStorageSecretKey = "", "", ""
		},
	} {
		req := validBase()
		req.Region = "fsn1"
		spoil(&req)
		if err := req.Validate(); err == nil || !strings.Contains(strings.ToLower(err.Error()), "object storage") {
			t.Errorf("%s: err = %v, want a refusal of the object storage", name, err)
		}
	}
}

// TestObjectStorageInside_EveryPackOfTheRequest: a Sovereign of two providers
// is without an outside store only when both packs bring one inside, and a
// pack nobody can read says nothing for it.
func TestObjectStorageInside_EveryPackOfTheRequest(t *testing.T) {
	for name, c := range map[string]struct {
		inside []string
		want   bool
	}{
		"neither": {nil, false}, "one": {[]string{"hetzner"}, false}, "the other": {[]string{"huawei"}, false},
		"both": {[]string{"hetzner", "huawei"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			storeInside(t, c.inside...)
			req := mixedRequest("")
			if got := req.objectStorageInside(); got != c.want {
				t.Errorf("inside = %t, want %t", got, c.want)
			}
		})
	}
	t.Run("unreadable", func(t *testing.T) {
		prev := ProvidersDir
		ProvidersDir = t.TempDir()
		t.Cleanup(func() { ProvidersDir = prev })
		req := validBase()
		if req.objectStorageInside() {
			t.Error("a pack without a readable profile counts as one that brings its store")
		}
	})
}

// TestOutputValues: the adapter is handed the value of each output, and a
// document that is none is refused without a word of what it holds.
func TestOutputValues(t *testing.T) {
	got, err := outputValues([]byte(`{"first_boot":{"sensitive":true,"type":"string","value":"doc"},"ips":{"value":["192.0.2.1"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got["first_boot"] != "doc" || len(got["ips"].([]any)) != 1 || len(got) != 2 {
		t.Errorf("outputs = %v", got)
	}
	for _, doc := range []string{`{"first_boot":"hidden-value"}`, `hidden-value`, `["hidden-value"]`, ""} {
		if _, err := outputValues([]byte(doc)); err == nil || strings.Contains(err.Error(), "hidden") {
			t.Errorf("document %q: err = %v, want a refusal that repeats nothing of it", doc, err)
		}
	}
}
