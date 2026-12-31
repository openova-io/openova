package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/wordpress"
)

// Part two judges the end of a cutover as the owner of the installation. It
// holds no login to a cluster and no file of the parent but the logins that
// must be refused. Three witnesses speak, and none for another:
//
//   - the installation: the cutover status, its own report about its parent's
//     access, its regions, its front doors, an Application installed, opened and
//     removed;
//   - the parent: its custody report, read at the parent's own console;
//   - the regions' API servers: the parent's old logins must be refused.
//
// Part two signs in with a mailed code (owner_signin.go), waits for the end of
// the hand-over chain, runs the checks the manifest gives to part two and joins
// its results to the sealed record of part one (record_join.go).
//
// A clause that cannot be judged from here is a step of status SKIP whose
// error begins with NOT JUDGED. Such a check is never a pass.

// notJudged is the reason why a clause was not judged.
type notJudged string

func (n notJudged) Error() string { return string(n) }

// unread is a read that gave no answer, or an answer that says "later". It is
// tried again, a bounded number of times: a read that failed says nothing about
// the installation. An answer that is wrong is never tried again.
type unread struct{ error }

const (
	partTwoReads     = 3
	partTwoReadAgain = 10 * time.Second
)

// tryLater says whether an HTTP status is the server's "later".
func tryLater(status int) bool {
	return status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

// again calls f until its answer can be judged, at most partTwoReads times.
func (p *partTwo) again(ctx context.Context, f func() error) error {
	for n := 1; ; n++ {
		err := f()
		var u unread
		if !errors.As(err, &u) || n == partTwoReads || p.sleep(ctx, partTwoReadAgain) != nil {
			return err
		}
	}
}

// getOnce reads path of the console's API into v. A read without an answer, or with
// the answer "later", is an unread.
func getOnce(ctx context.Context, c *api.Client, path string, v any) (*api.Response, error) {
	res, err := c.Get(ctx, path, v)
	if err != nil && (res == nil || tryLater(res.Status)) {
		err = unread{err}
	}
	return res, err
}

func (cc *CheckContext) getOnce(ctx context.Context, path string, v any) (*api.Response, error) {
	return getOnce(ctx, cc.API, path, v)
}

// get reads path of the console's API into v, again after an unread answer.
func (p *partTwo) get(ctx context.Context, path string, v any) (*api.Response, error) {
	var res *api.Response
	err := p.again(ctx, func() (err error) {
		res, err = getOnce(ctx, p.r.api, path, v)
		return err
	})
	return res, err
}

// errChain is the end of a part two whose chain did not complete.
var errChain = errors.New("the hand-over chain did not complete")

// The words of the file <record dir>/chain: how the hand-over chain ended.
const (
	chainFile     = "chain"
	chainComplete = "complete"
	chainFailed   = "failed"
	chainHalted   = "halted"
	chainNotEnded = "not-ended"
)

const (
	partTwoPoll = 30 * time.Second
	// partTwoFailedFor is how long a failed step without a record of its
	// repetition stands before the chain counts as failed: the controller
	// writes the two one after the other.
	partTwoFailedFor = 10 * time.Minute
	// partTwoSignIns bounds the new sign-ins of the wait: the key renewal ends
	// one session and age may end two; a console that ends each one must not
	// be asked for a mail at every read.
	partTwoSignIns   = 5
	cutoverStatusAPI = "/api/v1/sovereign/cutover/status"
	cutoverStatusURL = "GET " + cutoverStatusAPI
)

// partTwoDeps are what a test puts in the place of the outside. The zero value
// is the real one.
type partTwoDeps struct {
	http  *http.Client                                             // the consoles and the front doors
	dial  func(ctx context.Context, addr string) (net.Conn, error) // the mailbox's server
	viaIP func(ip string) *http.Client                             // a client whose every call goes to ip
	site  func(host string) *wordpress.Site                        // the installed Application
	sleep sleeper
	now   func() time.Time
}

func (d partTwoDeps) filled(cfg Config) partTwoDeps {
	if d.http == nil {
		d.http = &http.Client{Timeout: time.Minute}
	}
	if d.viaIP == nil {
		d.viaIP = clientVia
	}
	if d.site == nil {
		d.site = func(host string) *wordpress.Site { return wordpress.New(host, cfg.InsecureAppTLS) }
	}
	if d.sleep == nil {
		d.sleep = zeroTouchHandoverSleep
	}
	if d.now == nil {
		d.now = time.Now
	}
	return d
}

// clientVia is a client that dials ip whatever host a URL names. The host's
// certificate is still required.
func clientVia(ip string) *http.Client {
	d := &net.Dialer{Timeout: 15 * time.Second}
	return &http.Client{Timeout: frontDoorTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				_, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				return d.DialContext(ctx, network, net.JoinHostPort(ip, port))
			}}}
}

// cutoverView is the answer of the cutover's status route.
type cutoverView struct {
	State           string            `json:"state"`
	CutoverComplete bool              `json:"cutoverComplete"`
	ParentAccess    json.RawMessage   `json:"parentAccess"` // parent_access.go
	Raw             map[string]string `json:"raw"`
}

// partTwo is one run of part two.
type partTwo struct {
	partTwoDeps
	r       *runner
	mail    ownerMailbox
	one     *partialRecord
	secrets *secretWriter

	before      string // the session of the first sign-in, before the end of the chain
	beforeKey   string // the id of the key that signed it, read right after it; "": not known
	beforeWhy   error  // why the keys of that time were not read
	status      cutoverView
	custody     *partTwoCustody
	custodyWhy  error             // why there is no custody report
	access      *partTwoAccess    // the installation's report about its parent's access
	accessWhy   error             // why there is none
	clusters    map[string]string // cluster id of the API's rows -> region id
	workload    string            // the id of the region that only carries workloads, by part one; "": none
	releaseRows []clusterRow
	steps       map[string]int // steps recorded per check
}

// secretWriter keeps the secrets of the run out of what it prints.
type secretWriter struct {
	w      io.Writer
	values []string
}

func (s *secretWriter) add(v string) {
	if v != "" {
		s.values = append(s.values, v)
	}
}

func (s *secretWriter) Write(p []byte) (int, error) {
	out := p
	for _, v := range s.values {
		out = bytes.ReplaceAll(out, []byte(v), []byte("[removed]"))
	}
	if _, err := s.w.Write(out); err != nil {
		return 0, err
	}
	return len(p), nil
}

// in reports whether text holds a secret of the run, also as JSON writes it.
func (s *secretWriter) in(text []byte) bool {
	for _, v := range s.values {
		quoted, _ := json.Marshal(v)
		if bytes.Contains(text, []byte(v)) || bytes.Contains(text, bytes.Trim(quoted, `"`)) {
			return true
		}
	}
	return false
}

// executePartTwo runs part two and returns the joined record.
func executePartTwo(ctx context.Context, cfg Config, out io.Writer, deps partTwoDeps) (_ *Run, err error) {
	// The old logins are deleted on every way out, also when part two refuses
	// to begin.
	defer func() {
		if rerr := removeOldLogins(cfg.OldLogins); rerr != nil {
			err = errors.Join(err, rerr)
		}
	}()
	one, err := loadPartial(cfg.Partial, cfg.PartialSHA256)
	if err != nil {
		return nil, err
	}
	manifest, err := LoadManifest(cfg.Manifest)
	if err != nil {
		return nil, err
	}
	checks, err := SelectPart(manifest, RunIn(cfg.RunIn), cfg.Part)
	if err != nil {
		return nil, err
	}
	holdHours, err := parseHoldHours(cfg.HoldHours)
	if err != nil {
		return nil, err
	}
	ids, parts := []string{}, map[string]string{}
	for _, c := range checks {
		ids, parts[c.ID()] = append(ids, c.ID()), manifest.entry(c.ID()).Part
	}
	if err := judgedInPartOne(one, ids, parts); err != nil {
		return nil, err
	}
	if err := parentIsAnother(cfg); err != nil {
		return nil, err
	}
	mail, err := readOwnerMailbox(cfg.OwnerMailbox)
	if err != nil {
		return nil, err
	}
	deps = deps.filled(cfg)
	mail.box.Dial = deps.dial
	secrets := &secretWriter{w: out}
	secrets.add(mail.box.Password)

	now := deps.now().UTC()
	r := &runner{cfg: cfg, out: secrets, regionIPs: one.RegionIPs, run: &Run{
		Schema: SchemaVersion, RunID: one.RunID, Env: cfg.Env, Console: cfg.Console, Mode: "run", StartedAt: now,
		Subject: Evidence{}, SuiteGitSHA: gitSHA(), RunIn: cfg.RunIn, Capabilities: splitList(cfg.Capabilities),
		Checks: []CheckResult{}, Candidate: Candidate{ID: cfg.CandidateID, Commit: headCommit(cfg.RepoRoot)},
		Producer: producerFromEnv(os.Getenv)}}
	r.A = kube.Region{ID: one.Regions[0]}
	r.single = len(one.Regions) == 1
	if !r.single {
		r.B = kube.Region{ID: one.Regions[1]}
	}
	p := &partTwo{partTwoDeps: deps, r: r, mail: mail, one: one, workload: workloadOf(one.Subject), secrets: secrets, steps: map[string]int{}}
	if err := errors.Join(joinable(one, r.run), one.oldEnough(checks, now)); err != nil {
		return nil, err
	}
	_, _ = fmt.Fprintf(secrets, "ACCEPTANCE part two  env=%s  run=%s  console=%s\n", cfg.Env, one.RunID, cfg.Console)

	if !p.signInFirst(ctx) {
		return nil, fmt.Errorf("part two could not sign in as the owner: nothing was judged and no record is written: %s",
			r.run.Steps[len(r.run.Steps)-1].Error)
	}
	if err := joinable(one, r.run); err != nil {
		return nil, err
	}
	word := p.awaitChain(ctx)
	if cfg.Record {
		if err := writeChain(cfg.RecordDir, word); err != nil {
			return nil, err
		}
	}
	if word != chainComplete {
		return nil, fmt.Errorf("%w: %s; no record is written", errChain, word)
	}

	ready := p.signInAgain(ctx) && p.regions(ctx) && p.sameRelease()
	if ready {
		p.application(ctx)
		p.readCustody(ctx)
		p.readAccess(ctx)
	} else {
		r.skip(partTwoJourney, "discovery (D0) failed")
	}
	cc := &CheckContext{RunIn: RunIn(cfg.RunIn), Regions: r.regions(), API: r.api, Candidate: r.run.Candidate,
		RepoRoot: cfg.RepoRoot, Deploy: &DeploymentInfo{ID: r.dep, PreviousWipeOrphans: -1, HoldHours: holdHours}, Caps: map[string]bool{}}
	if p.workload != "" {
		cc.Workload = &WorkloadRegion{Region: kube.Region{ID: p.workload}}
	}
	for _, c := range r.run.Capabilities {
		cc.Caps[c] = true
	}
	if p.custody != nil {
		cc.Deploy.ParentCustody = &p.custody.ParentCustody
	}
	r.runChecks(ctx, manifest, p.adapted(checks), cc, ready)

	r.run.FinishedAt = p.now().UTC()
	joined, err := joinParts(one, r.run, parts)
	if err != nil {
		return nil, err
	}
	text, err := json.Marshal(joined)
	if err != nil {
		return nil, err
	}
	if secrets.in(text) {
		return nil, errors.New("the record would hold a secret of the run: it is not written")
	}
	joined.PrintTable(secrets)
	if cfg.Record {
		path, err := joined.Write(cfg.RecordDir)
		if err != nil {
			return joined, fmt.Errorf("record: %w", err)
		}
		_, _ = fmt.Fprintf(secrets, "recorded %s\n", path)
	}
	return joined, nil
}

// parentIsAnother refuses a parent console that is the installation's own: it
// would then speak for its parent.
func parentIsAnother(cfg Config) error {
	if cfg.ParentConsole == "" {
		return nil
	}
	parent, err := url.Parse(cfg.ParentConsole)
	if err != nil || parent.Scheme != "https" || parent.Hostname() == "" {
		return errors.New("--parent-console is not an https address")
	}
	own, err := url.Parse(cfg.Console)
	if err != nil {
		return errors.New("--console is not an address")
	}
	base := strings.TrimPrefix(own.Hostname(), "console.")
	if parent.Hostname() == base || strings.HasSuffix(parent.Hostname(), "."+base) {
		return errors.New("--parent-console is an address of the installation itself: it cannot speak for its parent")
	}
	return nil
}

func writeChain(dir, word string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, chainFile), []byte(word+"\n"), 0o600)
}

// client is a client of the console at base with the session, without one when
// it is empty.
func (p *partTwo) client(base, session string) *api.Client {
	c := api.New(base, session)
	c.HTTP = p.http
	return c
}

// signInFirst signs in as the owner and learns which installation answers.
func (p *partTwo) signInFirst(ctx context.Context) bool {
	r, anonymous := p.r, p.client(p.r.cfg.Console, "")
	var open issuedCode
	if !r.step("D0", "D0.21", "the console mails the owner a sign-in code (POST /api/v1/auth/pin/issue)", func(ev Evidence) (err error) {
		open, err = p.mail.issue(ctx, anonymous, p.sleep, ev)
		return err
	}) {
		return false
	}
	if !r.step("D0", "D0.22", "the mailed code signs the owner in (POST /api/v1/auth/pin/verify)", func(ev Evidence) error {
		session, err := p.mail.session(ctx, anonymous, open, p.sleep, ev)
		p.hold(session)
		if p.before = session; err != nil {
			return err
		}
		// Only now: the key is replaced at the end of the chain. Without it the
		// old session is not judged; the sign-in itself stands.
		_, p.beforeKey, p.beforeWhy = p.signerOf(ctx, session)
		ev["kid_of_the_session"] = p.beforeKey
		return nil
	}) {
		return false
	}
	return r.step("D0", "D0.23", "the session is that of the owner, on this installation (GET /api/v1/whoami)", func(ev Evidence) error {
		var who whoami
		if err := p.again(ctx, func() (err error) {
			who, err = judgeOwner(ctx, r.api, p.mail.address, r.cfg.Console, nonEmpty(r.cfg.DeploymentID, p.one.DeploymentID), ev)
			return err
		}); err != nil {
			return err
		}
		r.dep, r.fqdn, r.run.DeploymentID = who.DeploymentID, who.SovereignFQDN, who.DeploymentID
		return nil
	})
}

// hold takes session as the one the run works with from now on.
func (p *partTwo) hold(session string) {
	if session != "" {
		p.secrets.add(session)
		p.r.api = p.client(p.r.cfg.Console, session)
	}
}

// awaitChain reads the cutover status until the chain ended or the wait is
// over, and returns the word for it. A read that fails does not end the wait:
// the console moves during the cutover. A session the installation ended on the
// way (it renews its signing key) is replaced by a new sign-in.
func (p *partTwo) awaitChain(ctx context.Context) string {
	word := chainNotEnded
	p.r.step("D0", "D0.24", "the hand-over chain ended complete ("+cutoverStatusURL+")", func(ev Evidence) error {
		limit := p.r.cfg.ChainWait
		if limit <= 0 {
			limit = 2 * time.Hour
		}
		deadline := p.now().Add(limit)
		var reads, signIns, codes int
		var last string
		var failedSince time.Time
		defer func() {
			ev["reads"], ev["signed_in_again"], ev["chain"] = reads, signIns, word
			for _, k := range []string{"phase", "currentStep", "failedStep", "autoRetryHalted", "cutoverFinishedAt"} {
				if v := p.status.Raw[k]; v != "" {
					ev[k] = v
				}
			}
		}()
		for {
			reads++
			view, code, err := p.readStatus(ctx)
			switch {
			case err != nil:
				last = err.Error()
			case code == http.StatusUnauthorized:
				last = "the session was ended"
				if signIns >= partTwoSignIns {
					return fmt.Errorf("the console ended %d sessions of the owner, each just after its sign-in", signIns)
				}
				if codes >= partTwoSignIns*signInCodes {
					return fmt.Errorf("the owner could not sign in again with %d codes; the console no longer takes the session of before", codes)
				}
				seen := Evidence{}
				session, err := p.mail.signIn(ctx, p.client(p.r.cfg.Console, ""), p.sleep, seen)
				asked, _ := seen["codes"].(int)
				codes += asked
				switch {
				case errors.Is(err, errCodeHandedOut):
					return err
				case err != nil:
					last = err.Error()
				default:
					p.hold(session)
					signIns++
				}
			case code != http.StatusOK:
				last = "HTTP " + strconv.Itoa(code)
			default:
				p.status = view
				last = "phase " + strconv.Quote(view.Raw["phase"])
				var failed bool
				if word, failed = chainWord(view.Raw); word != chainNotEnded {
					break
				}
				if !failed {
					failedSince = time.Time{}
				} else if failedSince.IsZero() {
					failedSince = p.now()
				} else if p.now().Sub(failedSince) >= partTwoFailedFor {
					word = chainFailed
				}
			}
			switch word {
			case chainComplete:
				return nil
			case chainNotEnded:
			default:
				return fmt.Errorf("the chain ended %s at step %q: %s", word, p.status.Raw["failedStep"], trunc(p.status.Raw["lastError"], 300))
			}
			if !p.now().Before(deadline) {
				return fmt.Errorf("the chain did not end within %s; last: %s", limit, last)
			}
			if err := p.sleep(ctx, partTwoPoll); err != nil {
				return fmt.Errorf("the wait was cut; last: %s", last)
			}
		}
	})
	return word
}

// readStatus reads the status route once.
func (p *partTwo) readStatus(ctx context.Context) (cutoverView, int, error) {
	var view cutoverView
	res, err := p.r.api.Do(ctx, http.MethodGet, cutoverStatusAPI, nil)
	if err != nil {
		return view, 0, withoutAddress(err)
	}
	if res.Status == http.StatusOK && (json.Unmarshal(res.Body, &view) != nil || view.Raw == nil) {
		return view, res.Status, errors.New("the status route answered without the status record (raw)")
	}
	return view, res.Status, nil
}

// chainWord reads the end of the chain from the status record. failed is true
// for a failed step that no record says will be repeated: it counts as an end
// only when it stands (partTwoFailedFor).
func chainWord(raw map[string]string) (word string, failed bool) {
	step := raw["failedStep"]
	switch {
	case raw["phase"] == zeroTouchHandoverIndependent:
		return chainComplete, false
	case step == "":
		return chainNotEnded, false
	case raw["autoRetryStep"] != step:
		return chainNotEnded, true
	case raw["autoRetryHalted"] == "true":
		return chainHalted, false
	}
	return chainNotEnded, false
}

// signInAgain takes a new session once the chain ended: what is judged then
// does not rest on a session the installation gave before.
func (p *partTwo) signInAgain(ctx context.Context) bool {
	return p.r.step("D0", "D0.25", "after the end of the chain a new mailed code signs the owner in, and the status is read with it", func(ev Evidence) error {
		session, err := p.mail.signIn(ctx, p.client(p.r.cfg.Console, ""), p.sleep, ev)
		if err != nil {
			return err
		}
		p.hold(session)
		if err := p.again(ctx, func() error {
			_, err := judgeOwner(ctx, p.r.api, p.mail.address, p.r.cfg.Console, p.r.dep, ev)
			return err
		}); err != nil {
			return err
		}
		if err := p.again(ctx, func() error {
			view, code, err := p.readStatus(ctx)
			if err != nil {
				return unread{err}
			}
			if code != http.StatusOK {
				err = fmt.Errorf("%s: HTTP %d", cutoverStatusURL, code)
				if tryLater(code) {
					return unread{err}
				}
				return err
			}
			p.status = view
			return nil
		}); err != nil {
			return err
		}
		if word, _ := chainWord(p.status.Raw); word != chainComplete {
			return fmt.Errorf("the status read again says %s", word)
		}
		return nil
	})
}

// until calls f every interval until it says it is done, or limit passed. The
// error then says what f saw last.
func (p *partTwo) until(ctx context.Context, limit, every time.Duration, f func() (done bool, saw string)) error {
	deadline := p.now().Add(limit)
	for {
		done, saw := f()
		if done {
			return nil
		}
		if !p.now().Before(deadline) {
			return fmt.Errorf("not within %s; last seen: %s", limit, saw)
		}
		if err := p.sleep(ctx, every); err != nil {
			return fmt.Errorf("the wait was cut (%w); last seen: %s", err, saw)
		}
	}
}

// judge records one step of a check of part two: PASS, FAIL, or, for an error
// notJudged, SKIP with NOT JUDGED and the reason.
func (p *partTwo) judge(check, name string, fn func(ev Evidence) error) {
	p.steps[check]++
	id := check + ".P" + strconv.Itoa(p.steps[check])
	began := time.Now().UTC()
	s := &Step{Journey: check, ID: id, Name: name, Status: Pass, StartedAt: began, Evidence: Evidence{}}
	err := fn(s.Evidence)
	s.FinishedAt = time.Now().UTC()
	s.DurationMs = s.FinishedAt.Sub(began).Milliseconds()
	var why notJudged
	switch {
	case errors.As(err, &why):
		s.Status, s.Error = Skip, "NOT JUDGED: "+err.Error()
	case err != nil:
		s.Status, s.Error = Fail, err.Error()
	}
	_, _ = fmt.Fprintf(p.r.out, "  %s %-6s %s %s\n", check, id, s.Status, trunc(nonEmpty(s.Error, evidenceLine(s.Evidence)), 200))
	p.r.run.Steps = append(p.r.run.Steps, s)
}

// partTwoRecorder records the steps of a check of the suite as steps of part
// two, so that none has the number of a step of part one.
type partTwoRecorder struct {
	p      *partTwo
	check  string
	before string  // why the reading before this one was not judged; "": there was none
	failed []error // the errors of this reading's steps
}

func (c *partTwoRecorder) Step(_, name string, fn func(ev Evidence) error) {
	c.p.judge(c.check, name, func(ev Evidence) error {
		if c.before != "" {
			ev["first_reading"] = c.before
		}
		err := fn(ev)
		if err != nil {
			c.failed = append(c.failed, err)
		}
		return err
	})
}

// cameThrough says whether every read of the check was answered. A check that also
// failed for an answer has been judged, and why is then nil.
func (c *partTwoRecorder) cameThrough() (why error) {
	for _, err := range c.failed {
		if u := (unread{}); !errors.As(err, &u) {
			return nil
		}
		why = err
	}
	return why
}

// aged runs a check that needs an age as the owner. When a read of it got no answer
// it is read once more, whole, and the second reading is the check's result: it
// states why the first one was not judged. An answer that is wrong stands at once.
func (p *partTwo) aged(ctx context.Context, c Check, cc *CheckContext) error {
	first, rec := len(p.r.run.Steps), &partTwoRecorder{p: p, check: c.ID()}
	err := c.Run(ctx, cc, rec)
	why := rec.cameThrough()
	if err != nil || why == nil || p.sleep(ctx, partTwoReadAgain) != nil {
		return err
	}
	_, _ = fmt.Fprintf(p.r.out, "  %s is read once more: a read of it got no answer\n", c.ID())
	p.r.run.Steps, p.steps[c.ID()] = p.r.run.Steps[:first], 0
	return c.Run(ctx, cc, &partTwoRecorder{p: p, check: c.ID(), before: why.Error()})
}

func (c *partTwoRecorder) Skip(_, name, reason string) {
	c.p.judge(c.check, name, func(Evidence) error { return notJudged(reason) })
}

// partTwoCheck is a check as part two judges it.
type partTwoCheck struct {
	id  string
	run func(ctx context.Context, cc *CheckContext) error
}

func (c partTwoCheck) ID() string { return c.id }

func (c partTwoCheck) Run(ctx context.Context, cc *CheckContext, _ StepRecorder) error {
	return c.run(ctx, cc)
}

// adapted gives for each selected check the way part two judges it. A check that
// needs an age reads only what the installation's owner can read (agedCheck), so
// part two runs it as it is (aged).
func (p *partTwo) adapted(checks []Check) []Check {
	known := map[string]func(context.Context, *CheckContext) error{
		zeroTouchHandoverID: p.handover, parentHoldsNothingID: p.parentHoldsNothing,
		independenceProofID: p.independence, parentSilentID: p.parentSilent,
		"FND-G04": p.releases, frontDoorsID: p.frontDoors,
	}
	out := make([]Check, 0, len(checks))
	for _, c := range checks {
		id := c.ID()
		run := known[id]
		if run == nil && needsAge(c) > 0 {
			run = func(ctx context.Context, cc *CheckContext) error { return p.aged(ctx, c, cc) }
		}
		if run == nil {
			run = func(context.Context, *CheckContext) error {
				p.judge(id, "the check is judged without a login to a cluster", func(Evidence) error {
					return notJudged("part two does not know how to judge " + id + " without a login to a cluster")
				})
				return nil
			}
		}
		out = append(out, partTwoCheck{id: id, run: run})
	}
	return out
}

// signerOf reads the keys the console serves and returns their ids, and the id
// of the one that signed session, "" when none of them did. A session of the
// console names no key in its header, so its signature is tried with each key.
func (p *partTwo) signerOf(ctx context.Context, session string) (kids []string, signer string, err error) {
	var set struct {
		Keys []map[string]any `json:"keys"`
	}
	if _, err := p.get(ctx, "/api/v1/auth/signers.jwks", &set); err != nil {
		return nil, "", err
	}
	kids = []string{}
	for _, k := range set.Keys {
		kid, _ := k["kid"].(string)
		kids = append(kids, kid)
		if strings.Count(session, ".") == 2 && verifyRS256(session, k) == nil {
			signer = kid
		}
	}
	return kids, signer, nil
}
