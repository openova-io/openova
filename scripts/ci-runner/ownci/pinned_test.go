package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The tests that run parts of the runner's scripts run them with the yq the runner machines have.
// Another version answers differently: yq 4.44.3 writes join("\t") as a backslash and a t, 4.53.2
// as a tab, so a list that was right on a build host stopped every workflow with a caller on the
// runner. A runner machine (/etc/ownci) tests with the yq it has, which is the one it will use;
// every other host with the version of versions.env, fetched once and checked when its own differs.

// hostPath is PATH as the tests were started with, when the pinned yq was put in front of it.
var hostPath string

func TestMain(m *testing.M) {
	if err := usePinnedYq(); err != nil {
		fmt.Fprintf(os.Stderr, "the tests need the yq of scripts/ci-runner/versions.env: %v\n", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func usePinnedYq() error {
	if _, err := os.Stat("/etc/ownci"); err == nil {
		return nil
	}
	b, err := os.ReadFile("../versions.env")
	if err != nil {
		return err
	}
	pins := map[string]string{}
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(l, "="); ok {
			pins[k] = v
		}
	}
	version, sum := pins["YQ_VERSION"], pins["YQ_SHA256"]
	if version == "" || sum == "" {
		return fmt.Errorf("versions.env names no YQ_VERSION or no YQ_SHA256")
	}
	if out, err := exec.Command("yq", "--version").Output(); err == nil && strings.HasSuffix(strings.TrimSpace(string(out)), " "+version) {
		return nil
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return fmt.Errorf("yq %s is not on PATH, and versions.env has its checksum for linux/amd64 alone", version)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(cache, "ownci-test", "yq-"+version)
	yq := filepath.Join(dir, "yq")
	if !hasSum(yq, sum) {
		if err := fetchChecked("https://github.com/mikefarah/yq/releases/download/"+version+"/yq_linux_amd64", yq, sum); err != nil {
			return err
		}
	}
	hostPath = os.Getenv("PATH")
	return os.Setenv("PATH", dir+string(os.PathListSeparator)+hostPath)
}

func hasSum(path, sum string) bool {
	b, err := os.ReadFile(path) // #nosec G304 -- the tests' own copy of yq
	if err != nil {
		return false
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]) == sum
}

// fetchChecked writes url's content to path, whole and with the checksum sum, or not at all.
func fetchChecked(url, path, sum string) error {
	resp, err := (&http.Client{Timeout: 2 * time.Minute}).Get(url)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "fetch-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = io.Copy(f, resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if !hasSum(f.Name(), sum) {
		return fmt.Errorf("%s does not have the checksum %s", url, sum)
	}
	err = os.Chmod(f.Name(), 0o700) // #nosec G302 -- a program the tests start
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
