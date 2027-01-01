package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// signersFile holds the public keys of the release writer, one `release-writer <key>` a line (the
// allowed-signers format of ssh-keygen). The check reads it from main BEFORE the push, so a push
// cannot bring the key it is judged by.
const signersFile = ".github/release-writer.allowed_signers"

// gateRecord is a gate record of the foundation gate: no release-owned line, whoever writes it.
var gateRecord = regexp.MustCompile(`^docs/ledger/acceptance/[^/]+\.json$`)

// The release-owned version lines, as the pull-request check judges them
// (scripts/check-release-owned-lines.py, rules R1, R2, R3 and R5).
var (
	ownedChart     = regexp.MustCompile(`^(platform|products)/[^/]+/chart/Chart\.yaml$`)
	ownedBlueprint = regexp.MustCompile(`^(platform/[^/]+/blueprint\.yaml|products/[^/]+/blueprint\.yaml|products/[^/]+/chart/blueprint\.yaml)$`)
	ownedSlot      = regexp.MustCompile(`^clusters/_template/bootstrap-kit/[^/]+\.yaml$`)
)

const ownedUmbrella = "products/catalyst/chart/Chart.yaml"

// runPushCheck is the subcommand push-check, rule P4 of FND-143. It judges every first-parent
// commit of <before>..<after> by what the commit IS, never by the name the push carries (the runner
// passes one name for every push):
//
//   - a commit that changes no release-owned line passes (a tracker refresh, a gate record, code);
//   - the cut's one commit (the trailer `Candidate-Cut:` AND the SSH signature of the release
//     writer, checked against signersFile of main before the push) passes; the trailer alone is
//     refused, since anyone can type it;
//   - a move of image pins of direct-pin manifests of the kit (directPin) passes when the release
//     writer signed it;
//   - the squash commit GitHub made for a merged pull request passes: its release-owned lines were
//     judged before the merge by the pull-request check. It is recognised by what a push cannot
//     type: GitHub's API names the pull request merged into main as this very commit AND the commit
//     carries GitHub's own verified signature (githubMerge);
//   - every other commit that changes a release-owned line is refused.
//
// The check runs after the push has landed: it reports, it does not prevent. A commit GitHub's API
// could not judge is UNANSWERED, never passed; after the first such answer the API is not asked
// again. -verdicts writes `<commit> TAB pass|refused|unanswered TAB <why>`, plus the reset (RFC
// 3339 or `unknown`) when the rate limit is spent; ownci push-judge reads it. Exit 2 when a commit
// is unanswered (or the range cannot be read), 1 when one is refused, 0 when none is.
func runPushCheck(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("push-check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	repo := fs.String("repo", ".", "a checkout that holds the commits")
	before := fs.String("before", "", "main before the push")
	after := fs.String("after", "", "main after the push")
	verdicts := fs.String("verdicts", "", "a file for one verdict a commit (the runner reads it)")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *before == "" || *after == "" {
		say(stderr, "usage: release-cut push-check -repo <dir> -before <sha> -after <sha> [-verdicts <file>]\n")
		return 2
	}
	g := gitRepo{dir: filepath.Clean(*repo)}
	signers, err := readSigners(g, *before)
	if err != nil {
		say(stderr, "release-cut push-check: %v\n", err)
		return 2
	}
	defer func() { _ = os.Remove(signers) }()
	out, err := g.run("rev-list", "--first-parent", "--reverse", *before+".."+*after)
	if err != nil {
		say(stderr, "release-cut push-check: %v\n", err)
		return 2
	}
	var api *githubAPI
	var apiErr error
	merged := func(c string) (int, string, error) {
		if apiErr != nil {
			return 0, "", apiErr
		}
		if api == nil {
			a, err := githubFromEnv()
			if err != nil {
				apiErr = err
				return 0, "", err
			}
			api = &a
		}
		pr, note, err := api.githubMerge(c)
		if err != nil {
			apiErr = err
		}
		return pr, note, err
	}
	var lines strings.Builder
	judged, refused, unanswered := 0, 0, 0
	for _, c := range strings.Fields(out) {
		judged++
		v, err := judgeCommit(g, c, signers, merged)
		switch {
		case err != nil:
			unanswered++
			why := oneLine(err.Error())
			say(stderr, "release-cut push-check: UNANSWERED %s %s (FND-143)\n", short(c), why)
			var limit rateLimited
			if errors.As(err, &limit) {
				fmt.Fprintf(&lines, "%s\tunanswered\t%s\t%s\n", c, why, limit.until())
			} else {
				fmt.Fprintf(&lines, "%s\tunanswered\t%s\n", c, why)
			}
		case v.refused != "":
			refused++
			say(stderr, "release-cut push-check: REFUSED %s %s (FND-143)\n", short(c), v.refused)
			fmt.Fprintf(&lines, "%s\trefused\t%s\n", c, oneLine(v.refused))
		default:
			if v.note != "" {
				say(stdout, "release-cut push-check: %s %s\n", short(c), v.note)
			}
			fmt.Fprintf(&lines, "%s\tpass\t%s\n", c, oneLine(v.note))
		}
	}
	if *verdicts != "" {
		if err := os.WriteFile(*verdicts, []byte(lines.String()), 0o600); err != nil {
			say(stderr, "release-cut push-check: %v\n", err)
			return 2
		}
	}
	if unanswered > 0 {
		say(stderr, "release-cut push-check: %d of %d commit(s) unanswered, %d refused: they could not be judged (see each line); the runner judges the push again at its next poll\n", unanswered, judged, refused)
		return 2
	}
	if refused > 0 {
		say(stderr, "release-cut push-check: %d of %d commit(s) refused; the push has landed, this is a report\n", refused, judged)
		return 1
	}
	say(stdout, "release-cut push-check: %d commit(s) judged, none refused\n", judged)
	return 0
}

// oneLine makes a reason fit one field of a verdict line: no tab, no line break.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// verdict is the judgment of one commit: refused says why it is refused, note why it passed when
// that is worth a line.
type verdict struct{ refused, note string }

// readSigners writes signersFile of the commit to a temporary file and returns its path; a commit
// without it gives an empty file, so no signature is good.
func readSigners(g gitRepo, commit string) (string, error) {
	data, err := g.run("cat-file", "blob", commit+":"+signersFile)
	if err != nil {
		data = ""
	}
	f, err := os.CreateTemp("", "release-writer-signers-")
	if err != nil {
		return "", err
	}
	if _, err := f.WriteString(data); err != nil {
		_ = f.Close()
		return "", err
	}
	return f.Name(), f.Close()
}

// signedByWriter: git judges the commit's signature good (%G? = G) against the release writer's keys.
func signedByWriter(g gitRepo, c, signers string) (bool, error) {
	out, err := g.line("-c", "gpg.ssh.allowedSignersFile="+signers, "log", "-1", "--format=%G?", c)
	if err != nil {
		return false, err
	}
	return out == "G", nil
}

// judgeCommit judges one commit (runPushCheck); merged recognises the merge of a pull request and
// is asked only for a commit that changes release-owned lines and is no signed cut or move.
func judgeCommit(g gitRepo, c, signers string, merged func(string) (int, string, error)) (verdict, error) {
	signed, err := signedByWriter(g, c, signers)
	if err != nil {
		return verdict{}, err
	}
	cut, err := g.line("log", "-1", "--format=%(trailers:key=Candidate-Cut,valueonly)", c)
	if err != nil {
		return verdict{}, err
	}
	if cut != "" {
		if signed {
			return verdict{note: "the cut of " + cut + ", signed by the release writer"}, nil
		}
		return verdict{refused: "carries Candidate-Cut: but is not signed by the release writer"}, nil
	}
	joined, err := g.line("log", "-1", "--format=%(trailers:key="+joinTrailer+",valueonly)", c)
	if err != nil {
		return verdict{}, err
	}
	if joined != "" {
		return judgeJoin(g, c, joined, signed, signers)
	}
	owned, changed, err := ownedChanges(g, c)
	if err != nil {
		return verdict{}, err
	}
	if len(owned) == 0 {
		return verdict{}, nil
	}
	direct := true
	for _, sp := range changed {
		status, p, _ := strings.Cut(sp, "\t")
		why, err := directMove(g, c, status, p)
		if err != nil {
			return verdict{}, err
		}
		if why != "" {
			direct = false
			break
		}
	}
	if direct && signed {
		return verdict{note: "moves image pins of direct-pin manifests, signed by the release writer"}, nil
	}
	pr, why, err := merged(c)
	if err != nil {
		return verdict{}, err
	}
	if pr > 0 {
		return verdict{note: "is the merge of pull request #" + strconv.Itoa(pr) + ": its release-owned lines were judged by the pull-request check"}, nil
	}
	if direct {
		return verdict{refused: "moves image pins of direct-pin manifests but is not signed by the release writer, and " + why}, nil
	}
	return verdict{refused: "changes release-owned lines (" + strings.Join(owned, "; ") + ") and is no signed cut, no signed move of direct pins and no merge of a pull request: " + why}, nil
}

// judgeJoin judges a commit that names the cut it joins to main (join.go): it is signed by the release
// writer, and its second parent is that cut, signed too.
func judgeJoin(g gitRepo, c, joined string, signed bool, signers string) (verdict, error) {
	if !signed {
		return verdict{refused: "carries " + joinTrailer + ": but is not signed by the release writer"}, nil
	}
	parents, err := g.line("log", "-1", "--format=%P", c)
	if err != nil {
		return verdict{}, err
	}
	if f := strings.Fields(parents); len(f) != 2 || f[1] != joined {
		return verdict{refused: "carries " + joinTrailer + ": " + short(joined) + ", which is not its second parent"}, nil
	}
	cut, err := g.line("log", "-1", "--format=%(trailers:key=Candidate-Cut,valueonly)", joined)
	if err != nil {
		return verdict{}, err
	}
	good, err := signedByWriter(g, joined, signers)
	if err != nil {
		return verdict{}, err
	}
	if cut == "" || !good {
		return verdict{refused: "joins " + short(joined) + ", which is no cut signed by the release writer"}, nil
	}
	return verdict{note: "joins the cut of " + cut + " to main, signed by the release writer"}, nil
}

// ownedChanges returns the release-owned lines the commit changes (owned) and every path it
// changes other than a gate record (changed, as "<status>\t<path>"). Release-owned are the version
// lines of rules R1, R2, R3 and R5 and every image pin (pinLines) of a YAML file of platform/,
// products/ or clusters/.
func ownedChanges(g gitRepo, c string) ([]string, []string, error) {
	out, err := g.run("diff", "--no-renames", "--name-status", "-z", c+"^1", c)
	if err != nil {
		return nil, nil, err
	}
	f := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	var owned, changed []string
	for i := 0; i+1 < len(f); i += 2 {
		status, p := f[i], f[i+1]
		if gateRecord.MatchString(p) {
			continue
		}
		changed = append(changed, status+"\t"+p)
		old, oerr := g.run("cat-file", "blob", c+"^1:"+p)
		now, nerr := g.run("cat-file", "blob", c+":"+p)
		if status != "M" {
			// An added or deleted file: owned when it is a version site or holds an image pin.
			if versionSite(p) || (pinSite(p) && (oerr == nil && anyPin(old) || nerr == nil && anyPin(now))) {
				owned = append(owned, p+": "+strings.ToLower(status)+" a file with release-owned lines")
			}
			continue
		}
		if oerr != nil {
			return nil, nil, oerr
		}
		if nerr != nil {
			return nil, nil, nerr
		}
		owned = append(owned, versionChanges(p, old, now)...)
		if pinSite(p) && imagePinLines(old) != imagePinLines(now) {
			owned = append(owned, p+": image pins")
		}
	}
	return owned, changed, nil
}

// versionSite: the path holds a release-owned version line.
func versionSite(p string) bool {
	return ownedChart.MatchString(p) || ownedBlueprint.MatchString(p) || ownedSlot.MatchString(p)
}

// versionChanges ports the rules R1, R2, R3 and R5 of the pull-request check to one changed file.
func versionChanges(p, old, now string) []string {
	var keys []string
	switch {
	case ownedChart.MatchString(p):
		if yamlValue(old, "type:") != "library" {
			keys = append(keys, "version:")
			if p == ownedUmbrella {
				keys = append(keys, "appVersion:")
			}
		}
	case ownedBlueprint.MatchString(p):
		if yamlValue(old, "kind:") == "Blueprint" {
			keys = append(keys, "  version:")
		}
	case ownedSlot.MatchString(p):
		keys = append(keys, "      version:")
	}
	var out []string
	for _, k := range keys {
		if yamlValue(old, k) != yamlValue(now, k) {
			out = append(out, p+": "+strings.TrimSpace(k))
		}
	}
	return out
}

// yamlValue is the value of the first line that begins with key, unquoted, as value() of the
// pull-request check; "" when no line does.
func yamlValue(text, key string) string {
	m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(key) + `[ \t]*([^\n#]*)`).FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	return strings.Trim(strings.Trim(strings.TrimSpace(m[1]), `"`), `'`)
}

// pinSite: a YAML file where the cut writes image pins.
func pinSite(p string) bool {
	if !strings.HasSuffix(p, ".yaml") && !strings.HasSuffix(p, ".yml") {
		return false
	}
	return strings.HasPrefix(p, "platform/") || strings.HasPrefix(p, "products/") || strings.HasPrefix(p, "clusters/")
}

// imagePinLines is the file's image-pin lines in their order.
func imagePinLines(text string) string {
	lines := splitLines(text)
	var b strings.Builder
	for i, is := range pinLines(lines) {
		if is {
			b.WriteString(lines[i] + "\n")
		}
	}
	return b.String()
}

func anyPin(text string) bool { return imagePinLines(text) != "" }

// directMove returns why the change of p in c is not a move of image pins of a direct-pin manifest
// of the kit, or "".
func directMove(g gitRepo, c, status, p string) (string, error) {
	if status != "M" {
		return "not a direct pin: status " + status, nil
	}
	old, err := g.run("cat-file", "blob", c+"^1:"+p)
	if err != nil {
		return "", err
	}
	if !directPin(p, old) {
		return "not a direct-pin manifest of the kit", nil
	}
	now, err := g.run("cat-file", "blob", c+":"+p)
	if err != nil {
		return "", err
	}
	ol, nl := splitLines(old), splitLines(now)
	if len(ol) != len(nl) {
		return "the number of lines changed", nil
	}
	pins := pinLines(ol)
	for i := range ol {
		if ol[i] == nl[i] {
			continue
		}
		if !pins[i] || masked(ol[i]) != masked(nl[i]) {
			return "line " + strconv.Itoa(i+1) + " is not an image pin that moved", nil
		}
	}
	return "", nil
}

// githubAPI reads the repository through GitHub's REST API: GITHUB_API_URL (default
// https://api.github.com), GITHUB_REPOSITORY and GITHUB_TOKEN, which every push run of the runner
// already has (scripts/ci-runner/push-secrets.txt): no new secret.
type githubAPI struct {
	base, repo, token string
	client            *http.Client
}

func githubFromEnv() (githubAPI, error) {
	a := githubAPI{
		base:   strings.TrimSuffix(os.Getenv("GITHUB_API_URL"), "/"),
		repo:   os.Getenv("GITHUB_REPOSITORY"),
		token:  strings.TrimSpace(os.Getenv("GITHUB_TOKEN")),
		client: &http.Client{Timeout: 30 * time.Second},
	}
	if a.base == "" {
		a.base = "https://api.github.com"
	}
	if a.repo == "" || a.token == "" {
		return a, errors.New("GITHUB_REPOSITORY and GITHUB_TOKEN are needed to recognise the merge of a pull request")
	}
	return a, nil
}

func (a githubAPI) get(p string, v any) error {
	req, err := http.NewRequest(http.MethodGet, a.base+"/repos/"+a.repo+"/"+p, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if reset, ok := limitReset(resp.StatusCode, resp.Header, body, time.Now()); ok {
			return rateLimited{msg: fmt.Sprintf("GET %s: HTTP %d: the rate limit of GitHub's API is spent", p, resp.StatusCode), reset: reset}
		}
		return fmt.Errorf("GET %s: HTTP %d", p, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(v)
}

// rateLimited is the answer of GitHub's API that its rate limit is spent; reset is when it said the
// limit resets, zero when the answer names no time.
type rateLimited struct {
	msg   string
	reset time.Time
}

func (e rateLimited) Error() string { return e.msg }

// until is the fourth field of an unanswered verdict line: the reset in RFC 3339 (UTC), or
// `unknown` when GitHub named none.
func (e rateLimited) until() string {
	if e.reset.IsZero() {
		return "unknown"
	}
	return e.reset.UTC().Format(time.RFC3339)
}

// limitReset says whether a failed answer is GitHub's rate limit and when it resets. Only status 403
// or 429 counts, with Retry-After, X-RateLimit-Remaining 0 and X-RateLimit-Reset, or the message
// (no time: zero). Any other status is no rate limit: a 503 with Retry-After is retried at the
// next poll.
func limitReset(status int, h http.Header, body []byte, now time.Time) (time.Time, bool) {
	if status != http.StatusForbidden && status != http.StatusTooManyRequests {
		return time.Time{}, false
	}
	if s, err := strconv.ParseInt(strings.TrimSpace(h.Get("Retry-After")), 10, 64); err == nil && s >= 0 {
		return now.Add(time.Duration(s) * time.Second), true
	}
	if h.Get("X-RateLimit-Remaining") == "0" {
		if s, err := strconv.ParseInt(strings.TrimSpace(h.Get("X-RateLimit-Reset")), 10, 64); err == nil && s > 0 {
			return time.Unix(s, 0), true
		}
		return time.Time{}, true
	}
	if strings.Contains(strings.ToLower(string(body)), "rate limit") {
		return time.Time{}, true
	}
	return time.Time{}, false
}

// githubMerge returns the number of the pull request GitHub merged into main as the commit c, or 0
// and why c is not one. Both must hold, and neither can be typed by a push: the API associates a
// pull request into main, merged, whose merge commit is c; and c carries GitHub's own verified
// signature as its committer GitHub <noreply@github.com>.
func (a githubAPI) githubMerge(c string) (int, string, error) {
	var pulls []struct {
		Number         int     `json:"number"`
		MergeCommitSHA string  `json:"merge_commit_sha"`
		MergedAt       *string `json:"merged_at"`
		Base           struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	if err := a.get("commits/"+c+"/pulls", &pulls); err != nil {
		return 0, "", err
	}
	pr := 0
	for _, p := range pulls {
		if p.MergeCommitSHA == c && p.MergedAt != nil && p.Base.Ref == "main" {
			pr = p.Number
		}
	}
	if pr == 0 {
		return 0, "GitHub names no pull request merged into main as this commit", nil
	}
	var commit struct {
		Commit struct {
			Committer struct {
				Email string `json:"email"`
			} `json:"committer"`
			Verification struct {
				Verified bool `json:"verified"`
			} `json:"verification"`
		} `json:"commit"`
	}
	if err := a.get("commits/"+c, &commit); err != nil {
		return 0, "", err
	}
	if !commit.Commit.Verification.Verified || commit.Commit.Committer.Email != "noreply@github.com" {
		return 0, "pull request #" + strconv.Itoa(pr) + " names it, but it does not carry GitHub's verified signature", nil
	}
	return pr, "", nil
}
