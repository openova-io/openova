// Package natstest gives the tests of this module the NATS server that the
// platform runs: the version is read from the values of the chart
// platform/nats-jetstream, so a test never runs against another server than a
// Sovereign does. Only test files import it.
package natstest

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"

	"gopkg.in/yaml.v3"
)

const chartValues = "platform/nats-jetstream/chart/values.yaml"

// imageTag is the form of the server's image tag: the version, the variant and
// the digest of the image index.
var imageTag = regexp.MustCompile(`^(\d+\.\d+\.\d+)-alpine@sha256:[0-9a-f]{64}$`)

// Version returns the version of the server in the values of the chart, for
// example "2.15.4".
func Version(t testing.TB) string {
	t.Helper()
	raw, err := readFromRoot(chartValues)
	if err != nil {
		t.Fatal(err)
	}
	v, err := versionOf(raw)
	if err != nil {
		t.Fatalf("%s: %v", chartValues, err)
	}
	return v
}

func versionOf(values []byte) (string, error) {
	var doc struct {
		NATS struct {
			Container struct {
				Image struct {
					Tag string `yaml:"tag"`
				} `yaml:"image"`
			} `yaml:"container"`
		} `yaml:"nats"`
	}
	if err := yaml.Unmarshal(values, &doc); err != nil {
		return "", err
	}
	m := imageTag.FindStringSubmatch(doc.NATS.Container.Image.Tag)
	if m == nil {
		return "", fmt.Errorf("nats.container.image.tag is %q, not <version>-alpine@sha256:<digest>", doc.NATS.Container.Image.Tag)
	}
	return m[1], nil
}

// readFromRoot reads a file of the repository, found from the folder of the
// test upwards.
func readFromRoot(name string) ([]byte, error) {
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	for {
		raw, err := os.ReadFile(filepath.Join(dir, name)) // #nosec G304 -- a constant name in the repository of the test
		if err == nil || !os.IsNotExist(err) {
			return raw, err
		}
		up := filepath.Dir(dir)
		if up == dir {
			return nil, fmt.Errorf("%s is in no folder above the test", name)
		}
		dir = up
	}
}

// Binary returns the path of the server's program. It is built with go install
// once per version, and kept in the temporary folder of the machine for the
// other test programs. The build ends with a rename, so that two test programs
// that build it at the same time never run a half-written file.
func Binary(t testing.TB) string {
	t.Helper()
	version := Version(t)
	bin := filepath.Join(os.TempDir(), "openova-nats-server-"+version)
	if _, err := os.Stat(bin); err == nil {
		return bin
	}
	dir, err := os.MkdirTemp("", "nats-server-build-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	module := "github.com/nats-io/nats-server/v2@v" + version
	cmd := exec.Command("go", "install", module) // #nosec G204 -- the version matched imageTag
	cmd.Dir = dir                                // outside every module
	// The server may ask for a newer Go than this module does: auto lets the go
	// command fetch it.
	cmd.Env = append(os.Environ(), "GOBIN="+dir, "GOFLAGS=", "GOWORK=off", "GOTOOLCHAIN=auto")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go install %s: %v\n%s", module, err, out)
	}
	if err := os.Rename(filepath.Join(dir, "nats-server"), bin); err != nil {
		t.Fatal(err)
	}
	return bin
}
