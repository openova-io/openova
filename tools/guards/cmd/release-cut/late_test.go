package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

// onWait makes each wait for the registry a call of f with its number (from 1), and returns the
// waits asked for.
func onWait(t *testing.T, f func(n int)) *[]time.Duration {
	t.Helper()
	was, waits := lateSleep, &[]time.Duration{}
	lateSleep = func(d time.Duration) {
		*waits = append(*waits, d)
		if f != nil {
			f(len(*waits))
		}
	}
	t.Cleanup(func() { lateSleep = was })
	return waits
}

const latePkg = "bp-catalyst-platform"

// publishTree is a checkout with the umbrella chart, for a Publish.
func publishTree(t *testing.T) string {
	t.Helper()
	setGitEnv(t)
	dir := t.TempDir()
	mustGit(t, dir, "init", "--quiet")
	pr := e2ePR(t)
	for _, name := range []string{umbrellaDir + "/Chart.yaml", umbrellaDir + "/Chart.lock", "scripts/lib/helm-dep-repos.sh", "scripts/helm-dep.sh"} {
		writeFile(t, dir, name, pr[name])
	}
	commitAll(t, dir, "umbrella")
	return dir
}

// The first push of a new package: the registry stores the manifest and answers the read of it with
// "not found". The same file is pushed again until the version is there, and nothing else is.
func TestPublishWhenTheRegistryIsLate(t *testing.T) {
	hash := strings.Repeat("ef", 32)
	held := func(ft *fakeTools, hash string) {
		ft.packages[latePkg] = map[string][]byte{"1.4.0": []byte("apiVersion: v2\nname: " + latePkg +
			"\nversion: 1.4.0\nannotations:\n  openova.io/content-hash: \"" + hash + "\"\n")}
	}
	for _, tc := range []struct {
		name    string
		late    int
		set     func(*fakeTools)
		onWait  func(ft *fakeTools, n int)
		wantErr string // "" for a version published and signed
		pushes  int    // the helm pushes asked for
		waits   int
	}{
		{name: "shown after two waits", late: 2, pushes: 3, waits: 2},
		{name: "never shown: the cut ends after the last wait", late: 99, wantErr: `"Tag"`, pushes: 6, waits: 5},
		{name: "the first push did write the version", late: 1, onWait: func(ft *fakeTools, _ int) { held(ft, hash) }, pushes: 1, waits: 1},
		{name: "the version came to hold other content", late: 1, onWait: func(ft *fakeTools, _ int) { held(ft, strings.Repeat("ab", 32)) },
			wantErr: "1.4.0", pushes: 1, waits: 1},
		{name: "a version that cannot be read is not pushed", late: 1, onWait: func(ft *fakeTools, n int) { ft.unreadable = n < 3 }, pushes: 2, waits: 3},
		{name: "a version that can never be read", late: 1, onWait: func(ft *fakeTools, _ int) { ft.unreadable = true },
			wantErr: "could not be read before its next push", pushes: 1, waits: 5},
		{name: "a refused push is not tried again", set: func(ft *fakeTools) { ft.readOnly = true }, wantErr: "exit status 1", pushes: 1},
		{name: "a push whose reply is lost is not tried again", set: func(ft *fakeTools) { ft.pushFails = true }, wantErr: "exit status 1", pushes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, ft := publishTree(t), newFakeTools()
			delete(ft.packages, latePkg) // never published
			ft.lateTags = tc.late
			if tc.set != nil {
				tc.set(ft)
			}
			waits := onWait(t, func(n int) {
				if tc.onWait != nil {
					tc.onWait(ft, n)
				}
			})
			var log bytes.Buffer
			run := ft.runner()
			reg := ociRegistry{repo: testRepo, org: "openova-io", signKey: "env://RELEASE_KEY", syft: "syft", tmp: t.TempDir(), log: &log,
				run: func(dir, name string, args ...string) (string, error) {
					out, err := run(dir, name, args...)
					if err != nil {
						err = errors.New(err.Error() + ": " + out) // as execRunner says a failure
					}
					return out, err
				}}
			err := reg.Publish(dir, umbrellaDir, "1.4.0", hash)
			if (err != nil) != (tc.wantErr != "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Publish = %v, want %q", err, tc.wantErr)
			}
			if got := ft.count("helm push "); got != tc.pushes || len(*waits) != tc.waits {
				t.Errorf("%d pushes and %d waits, want %d and %d:\n%s", got, len(*waits), tc.pushes, tc.waits, strings.Join(ft.log, "\n"))
			}
			if n := strings.Count(log.String(), "the registry does not show"); n != tc.waits {
				t.Errorf("%d waits said, want %d:\n%s", n, tc.waits, log.String())
			}
			signed := ft.count("cosign attest ") == 1
			if signed != (tc.wantErr == "") {
				t.Errorf("signed and attested: %v:\n%s", signed, strings.Join(ft.log, "\n"))
			}
		})
	}
}

// Two pushes of one file that end at two digests would be two charts under one version.
func TestPushRefusesASecondDigest(t *testing.T) {
	onWait(t, nil)
	one, two := "sha256:"+strings.Repeat("1", 64), "sha256:"+strings.Repeat("2", 64)
	for _, second := range []string{"Digest: " + two + "\n", "Error: failed to perform \"Tag\" on destination: " + two + ": not found\n"} {
		n := 0
		r := ociRegistry{repo: testRepo, org: "openova-io", run: func(_, name string, args ...string) (string, error) {
			if name == "gh" {
				return "gh: Not Found (HTTP 404)\n", errors.New("exit status 1")
			}
			if args[0] == "show" {
				return "Error: ghcr.io/openova-io/bp-new:1.0.0: not found\n", errors.New("exit status 1")
			}
			if n++; n == 1 {
				return "Error: failed to perform \"Tag\" on destination: " + one + ": not found\n", errors.New("exit status 1")
			}
			if strings.HasPrefix(second, "Error") {
				return second, errors.New("exit status 1")
			}
			return second, nil
		}}
		if _, _, err := r.push("", "bp-new-1.0.0.tgz", "bp-new", "1.0.0", "ab"); err == nil || !strings.Contains(err.Error(), "two digests") || n != 2 {
			t.Errorf("push = %v after %d pushes, want a refusal of the second digest", err, n)
		}
	}
}

// The registry refuses cosign the pull token of a package pushed a moment before. The same digest is
// signed and attested again; any other failure of cosign ends the cut at once.
func TestSignWhenTheRegistryIsLate(t *testing.T) {
	for _, tc := range []struct {
		name       string
		late, fail int
		wantErr    bool
		calls      int // cosign calls
		waits      int
	}{
		{"shown after two waits", 2, 0, false, 4, 2},
		{"never shown", 99, 0, true, 6, 5},
		{"another failure", 0, 1, true, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ft := newFakeTools()
			ft.lateSigns, ft.failAttest = tc.late, tc.fail
			waits := onWait(t, nil)
			text, tmp := ft.packages["bp-app"]["1.0.0"], t.TempDir()
			writeFile(t, tmp, "bp-app-1.0.0.tgz", string(text))
			reg := ociRegistry{repo: testRepo, org: "openova-io", signKey: "env://RELEASE_KEY", syft: "syft", tmp: tmp, run: ft.runner()}
			err := reg.sign("ghcr.io/openova-io/bp-app@"+digestOf(text), tmp+"/bp-app-1.0.0.tgz")
			if (err != nil) != tc.wantErr || ft.count("cosign ") != tc.calls || len(*waits) != tc.waits {
				t.Errorf("sign = %v with %d cosign calls and %d waits, want an error %v, %d and %d", err, ft.count("cosign "), len(*waits), tc.wantErr, tc.calls, tc.waits)
			}
		})
	}
}

// lateRead takes only the answers about this very package and digest.
func TestLateRead(t *testing.T) {
	digest := "sha256:" + strings.Repeat("1", 64)
	image := "ghcr.io/openova-io/bp-app@" + digest
	for out, want := range map[string]bool{
		"GET https://ghcr.io/token?scope=repository%3Aopenova-io%2Fbp-app%3Apull&service=ghcr.io: UNAUTHORIZED: authentication required":     true,
		"GET https://ghcr.io/v2/openova-io/bp-app/manifests/" + digest + ": MANIFEST_UNKNOWN: manifest unknown":                              true,
		"GET https://ghcr.io/token?scope=repository%3Aopenova-io%2Fbp-other%3Apull&service=ghcr.io: UNAUTHORIZED: authentication required":   false,
		"GET https://ghcr.io/token?scope=repository%3Aopenova-io%2Fbp-app%3Apush%2Cpull&service=ghcr.io: DENIED: requested access is denied": false,
		"GET https://ghcr.io/v2/openova-io/bp-app/manifests/sha256:2222: MANIFEST_UNKNOWN: manifest unknown":                                 false,
		"signing: getting key: decrypt: encrypted: decryption failed":                                                                        false,
	} {
		if got := lateRead(out, image); got != want {
			t.Errorf("lateRead(%q) = %v, want %v", out, got, want)
		}
	}
}

// The start check's own push is late like any other, and on the repository's own runner, whose list
// has no version ids, no delete is asked for and the note says that the probe stays.
func TestCheckLateAndWithoutVersionIDs(t *testing.T) {
	own := probeAt(t, 1766102400)
	waits := onWait(t, nil)
	ft := newFakeTools()
	ft.lateTags, ft.noIDs = 1, true
	r := ociRegistry{repo: testRepo, org: "openova-io", tmp: t.TempDir(), run: ft.runner()}
	note, err := r.Check()
	if err != nil || !strings.Contains(note, own+" and it stays there") || len(*waits) != 1 {
		t.Errorf("Check() = %q, %v after %d waits; want the note that the probe stays after one", note, err, len(*waits))
	}
	if n := ft.count("gh api --method DELETE"); n != 0 {
		t.Errorf("%d deletes asked for without an id:\n%s", n, strings.Join(ft.log, "\n"))
	}
	if left := probesLeft(ft); len(left) != 1 || left[0] != own {
		t.Errorf("probe versions left %q, want %q", left, own)
	}
}
