package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const pinFile = "products/catalyst/chart/values.yaml"

// pinValues is the image pin of a chart's values as the cut writes it.
func pinValues(tag string) string {
	return "image:\n  repository: ghcr.io/openova-io/openova/catalyst-api\n  tag: " + tag + "\n"
}

func runT(t *testing.T, args ...string) (stdout string, code int) {
	t.Helper()
	var out, errb bytes.Buffer
	code = run(args, &out, &errb)
	t.Logf("%s: exit %d\n%s%s", strings.Join(args, " "), code, out.String(), errb.String())
	return out.String(), code
}

// ghCommit is what the fake GitHub API knows of a commit: the pull request merged as it, and its
// signature as GitHub reports it.
type ghCommit struct {
	pr       int
	base     string
	merged   bool
	mergeSHA string // empty: the commit itself
	verified bool
	email    string
}

// fakeGitHub serves GET repos/o/r/commits/<sha>/pulls and GET repos/o/r/commits/<sha> from known
// and points push-check at it (GITHUB_API_URL, GITHUB_REPOSITORY, GITHUB_TOKEN); a commit it does
// not know has no pull request. It counts the requests.
func fakeGitHub(t *testing.T, known map[string]ghCommit) *int {
	t.Helper()
	calls := new(int)
	answer := githubAnswers(known)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		*calls++
		answer(rw, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("GITHUB_API_URL", srv.URL)
	t.Setenv("GITHUB_REPOSITORY", "o/r")
	t.Setenv("GITHUB_TOKEN", "test-token")
	return calls
}

// githubAnswers answers the two calls of push-check from known, as fakeGitHub serves them.
func githubAnswers(known map[string]ghCommit) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(rw, "no token", http.StatusUnauthorized)
			return
		}
		rest, ok := strings.CutPrefix(r.URL.Path, "/repos/o/r/commits/")
		if !ok {
			http.NotFound(rw, r)
			return
		}
		sha, pulls := strings.CutSuffix(rest, "/pulls")
		k, isKnown := known[sha]
		var body any
		switch {
		case pulls && !isKnown:
			body = []any{}
		case pulls:
			m := k.mergeSHA
			if m == "" {
				m = sha
			}
			var at any
			if k.merged {
				at = "2026-12-19T00:00:00Z"
			}
			body = []any{map[string]any{"number": k.pr, "merge_commit_sha": m, "merged_at": at, "base": map[string]any{"ref": k.base}}}
		default:
			body = map[string]any{"commit": map[string]any{"committer": map[string]any{"email": k.email}, "verification": map[string]any{"verified": k.verified}}}
		}
		_ = json.NewEncoder(rw).Encode(body)
	}
}

// limitResetEpoch is the X-RateLimit-Reset of the fake API's spent rate limit: 2027-01-01T00:00:00Z.
const limitResetEpoch = "1798761600"

// apiFault is a fault at commits/<c>/pulls (pulls) or commits/<c>: status 403 is the spent rate
// limit, 503 comes with Retry-After 120 (no rate limit), 0 is a refused connection.
type apiFault struct {
	name   string
	status int
	pulls  bool
}

// faultyGitHub points push-check at a GitHub API that answers known as fakeGitHub does, except
// that the call f names fails as f says. It counts the requests that reach it.
func faultyGitHub(t *testing.T, known map[string]ghCommit, f apiFault) *int {
	t.Helper()
	calls := new(int)
	answer := githubAnswers(known)
	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		*calls++
		pulls := strings.HasSuffix(r.URL.Path, "/pulls")
		switch {
		case f.status == 0 && !f.pulls && pulls:
			// The commit call comes next: nothing listens by then, and this connection closes.
			rw.Header().Set("Connection", "close")
			_ = srv.Listener.Close()
		case f.status == http.StatusTooManyRequests && pulls == f.pulls:
			// GitHub's secondary limit can say it in the body alone, with no header.
			rw.WriteHeader(f.status)
			_, _ = rw.Write([]byte(`{"message":"You have exceeded a secondary rate limit."}`))
			return
		case f.status != 0 && pulls == f.pulls:
			switch f.status {
			case http.StatusForbidden:
				rw.Header().Set("X-RateLimit-Remaining", "0")
				rw.Header().Set("X-RateLimit-Reset", limitResetEpoch)
			case http.StatusServiceUnavailable:
				// Y3: an error that carries Retry-After is not GitHub's rate limit.
				rw.Header().Set("Retry-After", "120")
			}
			http.Error(rw, "the fault of the test", f.status)
			return
		}
		answer(rw, r)
	})
	srv.Start()
	t.Cleanup(srv.Close)
	if f.status == 0 && f.pulls {
		srv.Close() // nothing listens at the first call
	}
	t.Setenv("GITHUB_API_URL", srv.URL)
	t.Setenv("GITHUB_REPOSITORY", "o/r")
	t.Setenv("GITHUB_TOKEN", "test-token")
	return calls
}

// verdictLines reads the -verdicts file as "<commit> <verdict>" lines, the why (and the time an
// unanswered commit can be asked again) left out.
func verdictLines(t *testing.T, file string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, l := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		f := strings.Split(l, "\t")
		if len(f) != 3 && (len(f) != 4 || f[1] != "unanswered") {
			t.Fatalf("a verdict line of %d fields: %q", len(f), l)
		}
		out = append(out, f[0]+" "+f[1])
	}
	return out
}

// pushFixture: main at base, then one commit after it made by commit.
func pushFixture(t *testing.T, commit func(work string) string) (work, before, after string) {
	t.Helper()
	setGitEnv(t)
	fakeGitHub(t, nil)
	_, work = scratchRemote(t)
	writeFile(t, work, pinFile, pinValues("abc1234"))
	before = commitAll(t, work, "base")
	return work, before, commit(work)
}

// directSite is a direct-pin manifest of the kit: it names an image of ours by tag.
const directSite = "clusters/_template/bootstrap-kit/06c-sync.yaml"

func directManifest(tag string) string {
	return "kind: CronJob\nspec:\n  template:\n    containers:\n      - name: sync\n        image: ghcr.io/openova-io/openova/sync:" + tag + "\n"
}

// writers is a checkout whose main lists the release writer's key in signersFile, with a direct-pin
// manifest; it signs with the release writer's key (writer) or another key (other) on demand. The
// GitHub API it is judged with knows the commits of known.
type writers struct {
	work, base, writer, other string
	known                     map[string]ghCommit
}

func writerFixture(t *testing.T) *writers {
	t.Helper()
	setGitEnv(t)
	_, work := scratchRemote(t)
	other := signingKey(t, work)
	otherKey := mustGit(t, work, "config", "user.signingkey")
	line := signingKey(t, work)
	w := &writers{work: work, writer: mustGit(t, work, "config", "user.signingkey"), other: otherKey, known: map[string]ghCommit{}}
	fakeGitHub(t, w.known)
	writeFile(t, work, signersFile, line+"\n")
	writeFile(t, work, pinFile, pinValues("abc1234"))
	writeFile(t, work, directSite, directManifest("1.0.0"))
	w.base = commitAll(t, work, "base")
	if other == line {
		t.Fatal("the two keys are equal")
	}
	return w
}

// commit commits every change, signed by the key (empty: not signed).
func (w *writers) commit(t *testing.T, key, msg string) string {
	t.Helper()
	mustGit(t, w.work, "add", "--all", ".")
	args := []string{"commit", "--quiet", "--allow-empty", "-m", msg}
	if key != "" {
		mustGit(t, w.work, "config", "user.signingkey", key)
		args = append(args, "-S")
	}
	mustGit(t, w.work, args...)
	return mustGit(t, w.work, "rev-parse", "HEAD")
}

func (w *writers) check(t *testing.T, before, after string) int {
	t.Helper()
	_, code := runT(t, "push-check", "-repo", w.work, "-before", before, "-after", after)
	return code
}

const cutMessage = "chore(release): cut 20261219T000000Z [skip ci]\n\nCandidate-Cut: 20261219T000000Z\nPending-Applied: none"

// Q5: the cut is recognised by the release writer's signature, not by the trailer: the trailer
// unsigned, or signed by another key, is refused; signed by the release writer it passes.
func TestPushCheckRefusesATrailerByAnotherIdentity(t *testing.T) {
	w := writerFixture(t)
	for _, c := range []struct {
		name, key string
		want      int
	}{
		{"not signed", "", 1},
		{"signed by another key", w.other, 1},
		{"signed by the release writer", w.writer, 0},
	} {
		mustGit(t, w.work, "reset", "--hard", "--quiet", w.base)
		writeFile(t, w.work, pinFile, pinValues("def5678"))
		after := w.commit(t, c.key, cutMessage)
		if got := w.check(t, w.base, after); got != c.want {
			t.Errorf("the trailer %s: exit %d, want %d", c.name, got, c.want)
		}
	}
}

// Q4 and Q5: a move of image pins of a direct-pin manifest of the kit passes signed by the release
// writer and only then; a change of another line of it, or of another file with it, is refused.
func TestPushCheckDirectPinMoves(t *testing.T) {
	w := writerFixture(t)
	for _, c := range []struct {
		name, key string
		files     map[string]string
		want      int
	}{
		{"a direct pin signed by the release writer", w.writer, map[string]string{directSite: directManifest("1.0.1")}, 0},
		{"a direct pin not signed", "", map[string]string{directSite: directManifest("1.0.1")}, 1},
		{"a direct pin signed by another key", w.other, map[string]string{directSite: directManifest("1.0.1")}, 1},
		{"another line of the manifest", w.writer, map[string]string{directSite: strings.Replace(directManifest("1.0.1"), "name: sync", "name: other", 1)}, 1},
		{"a held pin with it", w.writer, map[string]string{directSite: directManifest("1.0.1"), pinFile: pinValues("def5678")}, 1},
	} {
		mustGit(t, w.work, "reset", "--hard", "--quiet", w.base)
		for name, text := range c.files {
			writeFile(t, w.work, name, text)
		}
		after := w.commit(t, c.key, "deploy: sync [skip ci]")
		if got := w.check(t, w.base, after); got != c.want {
			t.Errorf("%s: exit %d, want %d", c.name, got, c.want)
		}
	}
}

// Q4 and Q5: without the trailer the writer's signature passes only a move of direct-pin image
// pins of the kit; any other change (outside the kit, line count, R5, beyond the value) is refused.
func TestPushCheckWriterSignedMoveIsOnlyADirectPin(t *testing.T) {
	w := writerFixture(t)
	const outside = "products/sync/deploy.yaml"
	for _, c := range []struct {
		name        string
		base, files map[string]string
	}{
		{"an image pin outside the kit", map[string]string{outside: directManifest("1.0.0")}, map[string]string{outside: directManifest("1.0.1")}},
		{"a line added", nil, map[string]string{directSite: directManifest("1.0.1") + "      - name: extra\n"}},
		{"the kit's chart version, no image pin", map[string]string{directSite: directManifest("1.0.0") + "      version: 1.0.0\n"}, map[string]string{directSite: directManifest("1.0.0") + "      version: 1.0.1\n"}},
		{"a pin line beyond its value", nil, map[string]string{directSite: strings.Replace(directManifest("1.0.1"), "/sync:", "/other:", 1)}},
	} {
		mustGit(t, w.work, "reset", "--hard", "--quiet", w.base)
		before := w.base
		if c.base != nil {
			for name, text := range c.base {
				writeFile(t, w.work, name, text)
			}
			before = w.commit(t, "", "base of the case")
		}
		for name, text := range c.files {
			writeFile(t, w.work, name, text)
		}
		after := w.commit(t, w.writer, "deploy: sync [skip ci]")
		if got := w.check(t, before, after); got != 1 {
			t.Errorf("%s, signed by the release writer: exit %d, want 1", c.name, got)
		}
	}
}

// The signers file is read from main BEFORE the push: a push that adds its own key is refused.
func TestPushCheckReadsTheSignersOfMainBeforeThePush(t *testing.T) {
	w := writerFixture(t)
	pub, err := os.ReadFile(w.other + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, w.work, signersFile, "release-writer "+string(pub))
	writeFile(t, w.work, pinFile, pinValues("def5678"))
	after := w.commit(t, w.other, cutMessage)
	if got := w.check(t, w.base, after); got != 1 {
		t.Fatalf("a push that brings its own key: exit %d, want 1", got)
	}
}

// P4: a hand push that moves a pin, not a cut and not the merge of a pull request, is refused.
func TestPushCheckRefusesAPushThatIsNotACut(t *testing.T) {
	work, before, after := pushFixture(t, func(w string) string {
		writeFile(t, w, pinFile, pinValues("def5678"))
		return commitAll(t, w, "deploy: bump [skip ci]")
	})
	if _, code := runT(t, "push-check", "-repo", work, "-before", before, "-after", after); code != 1 {
		t.Fatalf("a push that is not a cut: exit %d, want 1", code)
	}
}

// Item 3 of FND-143: a release started by hand that still wrote main (the lockstep commit of the
// old build job of blueprint-release: chart version, kit pin, Blueprint) is refused by P4.
func TestPushCheckRefusesAHandStartedRelease(t *testing.T) {
	work, before, after := pushFixture(t, func(w string) string {
		writeFile(t, w, appDir+"/Chart.yaml", "apiVersion: v2\nname: bp-app\nversion: 1.0.1\n")
		writeFile(t, w, kitDir+"/10-app.yaml", slot("app", "bp-app", "1.0.1"))
		writeFile(t, w, "platform/app/blueprint.yaml", blueprint("bp-app", "1.0.1"))
		return commitAll(t, w, "chore(release): bp-app 1.0.1 (lockstep) [skip ci]")
	})
	if _, code := runT(t, "push-check", "-repo", work, "-before", before, "-after", after); code != 1 {
		t.Fatalf("a release started by hand: exit %d, want 1", code)
	}
}

// A commit that changes no release-owned line passes whoever wrote it, and GitHub is not asked.
func TestPushCheckPassesWhatChangesNoReleaseOwnedLine(t *testing.T) {
	work, before, after := pushFixture(t, func(w string) string {
		writeFile(t, w, "docs/ledger/acceptance/gate-1.json", "{}\n")
		writeFile(t, w, "docs/ledger/acceptance/nested/gate-2.json", "{}\n")
		writeFile(t, w, "docs/ledger/TRACKER.md", "refreshed\n")
		writeFile(t, w, "products/catalyst/chart/templates/x.yaml", "kind: ConfigMap\n")
		return commitAll(t, w, "docs(tracker): auto-refresh [skip ci]")
	})
	t.Setenv("GITHUB_TOKEN", "")
	if _, code := runT(t, "push-check", "-repo", work, "-before", before, "-after", after); code != 0 {
		t.Fatalf("no release-owned line: exit %d, want 0", code)
	}
}

// V1: every commit is judged by what it is: a merged pull request's squash commit (named by GitHub
// AND GitHub-signed), a tracker refresh and a signed cut pass; a hand push of a pin is refused.
func TestPushCheckJudgesACommitByWhatItIs(t *testing.T) {
	w := writerFixture(t)
	merge := ghCommit{pr: 11009, base: "main", merged: true, verified: true, email: "noreply@github.com"}
	edit := func(f func(m ghCommit) ghCommit) ghCommit { return f(merge) }
	for _, c := range []struct {
		name  string
		file  string
		text  string
		key   string
		msg   string
		known *ghCommit
		want  int
	}{
		{"the merge of a pull request that moves a pin", pinFile, pinValues("def5678"), "", "feat: x (#11009)", &merge, 0},
		{"the merge of a pull request that bumps a chart", "platform/app/chart/Chart.yaml", "apiVersion: v2\nname: bp-app\nversion: 1.0.2\n", "", "fix: y (#11009)", &merge, 0},
		{"a merge-shaped hand push GitHub names no pull request for", pinFile, pinValues("def5678"), "", "feat: x (#11009)", nil, 1},
		{"a pull request named, but no verified signature", pinFile, pinValues("def5678"), "", "feat: x (#11009)", ptr(edit(func(m ghCommit) ghCommit { m.verified = false; return m })), 1},
		{"a pull request whose merge commit is another", pinFile, pinValues("def5678"), "", "feat: x (#11009)", ptr(edit(func(m ghCommit) ghCommit { m.mergeSHA = strings.Repeat("0", 40); return m })), 1},
		{"a pull request into another branch", pinFile, pinValues("def5678"), "", "feat: x (#11009)", ptr(edit(func(m ghCommit) ghCommit { m.base = "release/x"; return m })), 1},
		{"a pull request not merged", pinFile, pinValues("def5678"), "", "feat: x (#11009)", ptr(edit(func(m ghCommit) ghCommit { m.merged = false; return m })), 1},
		{"a verified commit whose committer is not GitHub", pinFile, pinValues("def5678"), "", "feat: x (#11009)", ptr(edit(func(m ghCommit) ghCommit { m.email = "someone@example.com"; return m })), 1},
		{"a tracker refresh", "docs/ledger/TRACKER.md", "refreshed\n", "", "docs(tracker): auto-refresh", nil, 0},
		{"a hand push of a pin with [skip ci]", pinFile, pinValues("def5678"), "", "deploy: bump [skip ci]", nil, 1},
		{"a hand push of a chart version", "platform/app/chart/Chart.yaml", "apiVersion: v2\nname: bp-app\nversion: 1.0.2\n", "", "chore: bump", nil, 1},
		{"a cut", pinFile, pinValues("def5678"), "writer", cutMessage, nil, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			for k := range w.known { // equal cases may give equal commits
				delete(w.known, k)
			}
			mustGit(t, w.work, "reset", "--hard", "--quiet", w.base)
			writeFile(t, w.work, "platform/app/chart/Chart.yaml", "apiVersion: v2\nname: bp-app\nversion: 1.0.1\n")
			before := w.commit(t, "", "base of the case")
			writeFile(t, w.work, c.file, c.text)
			key := ""
			if c.key == "writer" {
				key = w.writer
			}
			after := w.commit(t, key, c.msg)
			if c.known != nil {
				w.known[after] = *c.known
			}
			if got := w.check(t, before, after); got != c.want {
				t.Errorf("exit %d, want %d", got, c.want)
			}
		})
	}

	// One push of every shape that passes, then a hand push of a pin after them.
	mustGit(t, w.work, "reset", "--hard", "--quiet", w.base)
	writeFile(t, w.work, pinFile, pinValues("1111111"))
	w.known[w.commit(t, "", "feat: x (#11010)")] = merge
	writeFile(t, w.work, "docs/ledger/TRACKER.md", "refreshed\n")
	w.commit(t, "", "docs(tracker): auto-refresh")
	writeFile(t, w.work, pinFile, pinValues("2222222"))
	cut := w.commit(t, w.writer, cutMessage)
	if got := w.check(t, w.base, cut); got != 0 {
		t.Fatalf("a merge, a refresh and a cut: exit %d, want 0", got)
	}
	writeFile(t, w.work, pinFile, pinValues("3333333"))
	hand := w.commit(t, "", "deploy: bump [skip ci]")
	if got := w.check(t, w.base, hand); got != 1 {
		t.Fatalf("the same push with a hand push of a pin after them: exit %d, want 1", got)
	}

	// GitHub cannot be asked: the check cannot judge, it does not pass (exit 2); without -before
	// it does not run.
	t.Setenv("GITHUB_TOKEN", "")
	if got := w.check(t, cut, hand); got != 2 {
		t.Fatalf("no token for a commit with release-owned lines: exit %d, want 2", got)
	}
	if _, code := runT(t, "push-check", "-repo", w.work, "-after", hand); code != 2 {
		t.Fatalf("no -before: exit %d, want 2", code)
	}
}

func ptr(c ghCommit) *ghCommit { return &c }

// W2: when GitHub's API cannot answer at either call, the commit is UNANSWERED (exit 2), never
// passed as the merge of a pull request.
func TestPushCheckAPIThatCannotAnswerNeverPassesAMerge(t *testing.T) {
	merge := ghCommit{pr: 11009, base: "main", merged: true, verified: true, email: "noreply@github.com"}
	for _, f := range []apiFault{
		{"an HTTP 500 at the pulls call", http.StatusInternalServerError, true},
		{"an HTTP 500 at the commit call", http.StatusInternalServerError, false},
		{"the rate limit at the pulls call", http.StatusForbidden, true},
		{"the rate limit at the commit call", http.StatusForbidden, false},
		{"a rate limit said in the body alone", http.StatusTooManyRequests, false},
		{"a 503 with Retry-After at the pulls call", http.StatusServiceUnavailable, true},
		{"a 503 with Retry-After at the commit call", http.StatusServiceUnavailable, false},
		{"a refused connection at the pulls call", 0, true},
		{"a refused connection at the commit call", 0, false},
	} {
		t.Run(f.name, func(t *testing.T) {
			w := writerFixture(t)
			writeFile(t, w.work, pinFile, pinValues("def5678"))
			after := w.commit(t, "", "feat: x (#11009)")
			calls := faultyGitHub(t, map[string]ghCommit{after: merge}, f)
			tsv := filepath.Join(t.TempDir(), "verdicts.tsv")
			out, code := runT(t, "push-check", "-repo", w.work, "-before", w.base, "-after", after, "-verdicts", tsv)
			if code != 2 {
				t.Fatalf("exit %d, want 2", code)
			}
			if strings.Contains(out, "is the merge of pull request") {
				t.Fatalf("passed as the merge of a pull request:\n%s", out)
			}
			if got := verdictLines(t, tsv); len(got) != 1 || got[0] != after+" unanswered" {
				t.Fatalf("verdicts %q, want [%s unanswered]", got, after)
			}
			data, _ := os.ReadFile(filepath.Clean(tsv))
			fields := strings.Split(strings.TrimSuffix(string(data), "\n"), "\t")
			switch {
			case f.status == http.StatusForbidden:
				// X4: the time GitHub said its limit resets is the line's fourth field.
				if !strings.Contains(string(data), "rate limit") || len(fields) != 4 || fields[3] != "2027-01-01T00:00:00Z" {
					t.Errorf("the verdict does not name the rate limit and its reset 2027-01-01T00:00:00Z: %q", data)
				}
			case f.status == http.StatusTooManyRequests:
				// X4: the body names the limit but no time: the runner waits its unknown-reset hour.
				if !strings.Contains(string(data), "rate limit") || len(fields) != 4 || fields[3] != "unknown" {
					t.Errorf("the verdict does not name the rate limit with an unknown reset: %q", data)
				}
			case f.status == http.StatusServiceUnavailable:
				// Y3: a 503 with Retry-After is retried at the next poll, never a rate-limit wait.
				if strings.Contains(string(data), "rate limit") || len(fields) != 3 {
					t.Errorf("a 503 with Retry-After is judged a rate limit: %q", data)
				}
			case len(fields) != 3:
				t.Errorf("a verdict of no rate limit has %d fields, want 3: %q", len(fields), data)
			}
			want := 1 // the pulls call
			if !f.pulls {
				want = 2 // the pulls call answered, then the commit call
			}
			if f.status == 0 {
				want-- // the refused call never reaches the API
			}
			if *calls != want {
				t.Errorf("%d requests reached the API, want %d", *calls, want)
			}
		})
	}
}

// X4 and Y3: only a 403 or 429 whose headers or body say so is the rate limit; the reset is what
// the headers give (unknown from the body alone). A 503 with Retry-After is no rate limit.
func TestLimitResetReadsTheTimeGitHubGives(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name    string
		status  int
		headers map[string]string
		body    string
		limited bool
		until   string
	}{
		{"the primary limit with its reset", 403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": limitResetEpoch}, "", true, "2027-01-01T00:00:00Z"},
		{"the primary limit with no reset", 429, map[string]string{"X-RateLimit-Remaining": "0"}, "", true, "unknown"},
		{"the secondary limit's Retry-After", 403, map[string]string{"Retry-After": "120"}, `{"message":"You have exceeded a secondary rate limit."}`, true, "2026-12-19T10:02:00Z"},
		{"the secondary limit's Retry-After on a 429", 429, map[string]string{"Retry-After": "60"}, "", true, "2026-12-19T10:01:00Z"},
		{"the body alone", 403, nil, `{"message":"API rate limit exceeded for installation ID 1."}`, true, "unknown"},
		{"a remaining limit", 403, map[string]string{"X-RateLimit-Remaining": "4999", "X-RateLimit-Reset": limitResetEpoch}, `{"message":"Resource not accessible by integration"}`, false, ""},
		{"an error of no limit", 404, nil, `{"message":"Not Found"}`, false, ""},
		{"a 503 with Retry-After", 503, map[string]string{"Retry-After": "120"}, `{"message":"Service Unavailable"}`, false, ""},
		{"a 500 whose body and headers look like the limit", 500, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": limitResetEpoch}, `{"message":"API rate limit exceeded"}`, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := http.Header{}
			for k, v := range c.headers {
				h.Set(k, v)
			}
			reset, limited := limitReset(c.status, h, []byte(c.body), now)
			if limited != c.limited {
				t.Fatalf("limited %v, want %v", limited, c.limited)
			}
			if got := (rateLimited{reset: reset}).until(); limited && got != c.until {
				t.Errorf("until %q, want %q", got, c.until)
			}
		})
	}
}

// W1: every commit is judged and reported, oldest first; once the API has failed it is not asked
// again (later commits that need it are unanswered, the others keep their verdict); exit 2.
func TestPushCheckReportsEveryCommitOfThePush(t *testing.T) {
	w := writerFixture(t)
	merge := ghCommit{pr: 11009, base: "main", merged: true, verified: true, email: "noreply@github.com"}
	writeFile(t, w.work, pinFile, pinValues("1111111"))
	m1 := w.commit(t, "", "feat: x (#11010)")
	w.known[m1] = merge
	writeFile(t, w.work, "docs/ledger/TRACKER.md", "refreshed\n")
	refresh := w.commit(t, "", "docs(tracker): auto-refresh")
	writeFile(t, w.work, pinFile, pinValues("2222222"))
	hand := w.commit(t, "", cutMessage) // the trailer, unsigned: refused without asking GitHub
	writeFile(t, w.work, pinFile, pinValues("3333333"))
	m2 := w.commit(t, "", "feat: y (#11011)")
	w.known[m2] = merge
	tsv := filepath.Join(t.TempDir(), "verdicts.tsv")

	_, code := runT(t, "push-check", "-repo", w.work, "-before", w.base, "-after", m2, "-verdicts", tsv)
	want := []string{m1 + " pass", refresh + " pass", hand + " refused", m2 + " pass"}
	if got := verdictLines(t, tsv); code != 1 || strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("exit %d, verdicts %q; want exit 1, %q", code, got, want)
	}

	calls := faultyGitHub(t, w.known, apiFault{"", http.StatusInternalServerError, true})
	_, code = runT(t, "push-check", "-repo", w.work, "-before", w.base, "-after", m2, "-verdicts", tsv)
	want = []string{m1 + " unanswered", refresh + " pass", hand + " refused", m2 + " unanswered"}
	if got := verdictLines(t, tsv); code != 2 || strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("exit %d, verdicts %q; want exit 2, %q", code, got, want)
	}
	if *calls != 1 {
		t.Errorf("GitHub was asked %d times after it failed to answer, want once", *calls)
	}
}

// pendingFixture: main with a pin, release/pending that moves it (an image built for a merged
// change), and a pull request branched from main that changes another file.
func pendingFixture(t *testing.T, withPending bool) (pr string) {
	t.Helper()
	setGitEnv(t)
	origin, work := scratchRemote(t)
	writeFile(t, work, pinFile, "image:\n  tag: abc1234\n  pullPolicy: IfNotPresent\n")
	writeFile(t, work, "platform/x/chart/values.yaml", "tag: 1111111\n")
	main := commitAll(t, work, "main")
	mustGit(t, work, "push", "--quiet", "origin", "main:refs/heads/main")
	if withPending {
		writeFile(t, work, pinFile, "image:\n  tag: def5678\n  pullPolicy: IfNotPresent\n")
		writeFile(t, work, "platform/x/chart/values.yaml", "tag: 2222222\n")
		holdPins(t, work, "2026-12-18T00:00:00Z", "deploy: bump [skip ci]", pinFile, "platform/x/chart/values.yaml")
	}
	pr = filepath.Join(t.TempDir(), "pr")
	mustGit(t, filepath.Dir(pr), "clone", "--quiet", origin, pr)
	mustGit(t, pr, "checkout", "--quiet", "-b", "pr", main)
	mustGit(t, pr, "rm", "--quiet", "platform/x/chart/values.yaml")
	writeFile(t, pr, "docs/change.md", "the pull request\n")
	commitAll(t, pr, "the pull request")
	return pr
}

func readPin(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Clean(filepath.Join(dir, pinFile)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// C4 (decided as C1): for an image the pull request did not build, its pack and install use the
// pin held on release/pending, never main's older one; a file the pull request deletes is left out.
func TestPendingPinsTestsThePullRequestAgainstThePendingImages(t *testing.T) {
	pr := pendingFixture(t, true)
	out, code := runT(t, "pending-pins", "-repo", pr, "-depth", "5")
	if code != 0 || out != pinFile+"\n" {
		t.Fatalf("pending-pins: exit %d, printed %q, want %q", code, out, pinFile+"\n")
	}
	if got := readPin(t, pr); got != "image:\n  tag: def5678\n  pullPolicy: IfNotPresent\n" {
		t.Fatalf("the pull request's tree holds %q, want the pending pin", got)
	}
	if _, err := os.Stat(filepath.Join(pr, "platform/x/chart/values.yaml")); !os.IsNotExist(err) {
		t.Fatalf("a file the pull request deletes came back: %v", err)
	}
}

func TestPendingPinsWithoutPendingKeepsMainsPins(t *testing.T) {
	pr := pendingFixture(t, false)
	out, code := runT(t, "pending-pins", "-repo", pr)
	if code != 0 || out != "" || readPin(t, pr) != "image:\n  tag: abc1234\n  pullPolicy: IfNotPresent\n" {
		t.Fatalf("no release/pending: exit %d, printed %q", code, out)
	}
	if _, code := runT(t, "pending-pins", "-repo", pr, "extra"); code != 2 {
		t.Fatalf("an argument: exit %d, want 2", code)
	}
}

// F3 (C1, C4): every check that renders, installs or resolves a chart with the images it names
// writes the pending pins first; pin-sync-audit reads main's, since release/pending moves image
// tags only.
func TestWorkflowsReadThePinsTheRuleSays(t *testing.T) {
	const pending = `"$RUNNER_TEMP/release-cut" pending-pins -repo "$GITHUB_WORKSPACE"`
	for _, c := range []struct{ file, before string }{
		{"chart-tests-pr.yaml", "- name: Helm dependency build"},
		{"check-chart-annotations.yaml", "- name: Run hollow-chart guards (GUARD 1 + GUARD 2)"},
		{"check-controller-image-tag-freshness.yaml", "- name: Run controller-image-tag freshness check"},
		{"check-image-pins-resolvable.yaml", "- name: Resolve every chart-pinned openova-io image in ghcr.io"},
		{"conformance-local.yaml", "- name: Up (two regions)"},
		{"test-bp-openbao-fresh-prov.yaml", "- name: Install bp-openbao (the slot's shape, one replica)"},
		{"test-mesh-hermetic.yaml", "- name: Up (two regions)"},
		{"test-bootstrap-kit.yaml", ""},
	} {
		b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", ".github", "workflows", c.file))
		if err != nil {
			t.Fatal(err)
		}
		text, at := string(b), strings.Index(string(b), pending)
		switch {
		case c.before == "" && strings.Contains(text, "pending-pins"):
			t.Errorf("%s: pin-sync-audit reads main's chart pins; release/pending holds no chart version", c.file)
		case c.before != "" && (at < 0 || at > strings.Index(text, c.before)):
			t.Errorf("%s: the pending image pins are not written before %q", c.file, c.before)
		}
	}
}
