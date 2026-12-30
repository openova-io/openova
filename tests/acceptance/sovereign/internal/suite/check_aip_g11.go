package suite

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Checks AIP-G22, Exemplar agents installed (AIP-243), and AIP-G11,
// Exemplar agents pass their evaluation sets. bp-agents-service-management
// (products/agents-service-management) installs three kagent agents: the
// correlator, the investigator and the scribe. Both checks read the
// Organization release of the Blueprint in the Organization conformance, next
// to the agent conformance-probe of check AIP-G08, and start alike, in the
// first region:
//   - every Agent of aipG11Agents in the namespace conformance is Ready
//     within wait; a missing Agent is waited for like one that is not Ready;
//   - an agent token of Organization conformance is minted for each of the
//     agents, as check AIP-G07 does; none is ever recorded, and an agent gets
//     the token that names it and no other;
//   - a port forward reaches the A2A address of the Organization's kagent
//     controller, conformance/kagent-controller:8083.
//
// AIP-G22 then sends each agent one turn with its token as Bearer, and the
// turn must end COMPLETED; what the agent answered is recorded, not judged.
// AIP-G11 builds tools/guards/cmd/agent-eval from the tree at RepoRoot and
// runs it with --run against each agent with the evaluation set
// products/agents-service-management/evals/<agent>: exit 0, the set passed,
// passes the step; any other exit fails it with the last line agent-eval
// wrote. The token reaches agent-eval in a file of mode 0600 in a folder the
// check removes. A token lives 30 minutes and the three sets take longer, so
// the check mints a new token into the file every aipG11Renew while
// agent-eval runs, replacing the file whole; agent-eval reads the file before
// each request. The checks create nothing in the cluster; the forward is
// stopped by a deferred call, also when a later step fails.
const (
	aipG22ID = "AIP-G22"
	aipG11ID = "AIP-G11"
)

const (
	aipG11Ask    = "conformance: answer one turn"
	aipG11Evals  = "products/agents-service-management/evals"
	aipG11Guards = "tools/guards"
	aipG11Build  = 5 * time.Minute
	// aipG11Renew is how often the token of agent-eval is minted again: a
	// third of the 30 minutes a token lives, so one renewal may fail.
	aipG11Renew = 10 * time.Minute
)

// aipG11Agents are the agents bp-agents-service-management installs.
var aipG11Agents = []string{"correlator", "investigator", "scribe"}

type aipG22Check struct {
	a2a aipG08Check
}

type aipG11Check struct {
	a2a aipG08Check
	// build builds agent-eval from the tree at root into the file bin.
	build func(ctx context.Context, root, bin string) error
	// eval runs bin with args; the exit code of a run that ran is in the
	// result, never an error.
	eval func(ctx context.Context, bin string, args ...string) (int, string, error)
	// renew is how often the token is minted again while agent-eval runs;
	// 0 is aipG11Renew.
	renew time.Duration
}

func init() {
	a2a := aipG08Check{kubectl: kube.Region.Run, forward: portForward, mint: mintAgentToken,
		http: &http.Client{Timeout: 120 * time.Second}, wait: aipG08Ready, every: 2 * time.Second, tries: 10}
	RegisterCheck(aipG22Check{a2a: a2a})
	RegisterCheck(aipG11Check{a2a: a2a, build: aipG11GoBuild, eval: aipG11Exec, renew: aipG11Renew})
}

func (aipG22Check) ID() string { return aipG22ID }

func (aipG11Check) ID() string { return aipG11ID }

func (c aipG22Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if err := aipG11Needs(cc); err != nil {
		return err
	}
	bearers, addr, stop, ok := aipG11Open(ctx, c.a2a, cc, rec, aipG22ID, 1)
	defer stop()
	if !ok {
		return nil
	}
	for i, agent := range aipG11Agents {
		checkStep(rec, aipG22ID, 4+i, "a turn of the agent "+agent+" ends COMPLETED", func(ev Evidence) error {
			t, err := c.a2a.turn(ctx, aipG11Base(addr, agent), bearers[agent], aipG11Ask)
			ev["task"], ev["state"], ev["sends"], ev["answer"] = t.task, t.state, t.sends, aipG08Short(t.answer)
			if err != nil {
				return err
			}
			if t.state != aipG08Completed {
				return fmt.Errorf("the turn of %s ended %s (task %s): %q", agent, t.state, t.task, aipG08Short(t.status))
			}
			return nil
		})
	}
	return nil
}

func (c aipG11Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if err := aipG11Needs(cc); err != nil {
		return err
	}
	if cc.RepoRoot == "" {
		return errors.New("the run has no checkout of the tree to build agent-eval from and read the evaluation sets")
	}
	dir, err := os.MkdirTemp("", "aip-g11-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	bin := filepath.Join(dir, "agent-eval")
	if !checkStep(rec, aipG11ID, 1, "agent-eval builds from the tree ("+aipG11Guards+"/cmd/agent-eval)", func(ev Evidence) error {
		bctx, cancel := context.WithTimeout(ctx, aipG11Build)
		defer cancel()
		ev["module"] = aipG11Guards
		return c.build(bctx, cc.RepoRoot, bin)
	}) {
		return nil
	}
	bearers, addr, stop, ok := aipG11Open(ctx, c.a2a, cc, rec, aipG11ID, 2)
	defer stop()
	if !ok {
		return nil
	}
	every := c.renew
	if every <= 0 {
		every = aipG11Renew
	}
	// Every token is held from here on, also while another agent's set runs:
	// the three sets take longer than a token lives.
	tokens, err := aipG11Hold(ctx, c.a2a, cc, dir, bearers, every)
	if err != nil {
		return err
	}
	defer tokens.stop()
	for i, agent := range aipG11Agents {
		checkStep(rec, aipG11ID, 5+i, "the agent "+agent+" passes its evaluation set", func(ev Evidence) error {
			set := filepath.Join(cc.RepoRoot, filepath.FromSlash(aipG11Evals), agent)
			code, out, err := c.eval(ctx, bin, aipG11Args(set, aipG11Base(addr, agent), tokens.path(agent))...)
			if err != nil {
				return err
			}
			renewed, failed := tokens.state(agent)
			ev["set"], ev["exit"], ev["result"], ev["token_renewals"] = aipG11Evals+"/"+agent, code, lastLine(out), renewed
			if code != 0 {
				why := fmt.Sprintf("agent-eval --run exited %d for the %s: %s", code, agent, lastLine(out))
				if failed != nil {
					why += fmt.Sprintf("; the agent token could not be renewed: %v", failed)
				}
				return errors.New(why)
			}
			return nil
		})
	}
	return nil
}

// aipG11Tokens is the token of every agent in the file agent-eval reads for
// it, all minted again by one goroutine at each interval until stop.
type aipG11Tokens struct {
	dir     string // the folder of the files
	mu      sync.Mutex
	renewed map[string]int   // the renewals written, by agent
	failed  map[string]error // the last renewal that failed, by agent
	cancel  context.CancelFunc
	done    chan struct{}
}

// aipG11UntilStop is the timeout aipG11Hold gives the kit's poll: none of
// its own. The hold ends at stop, or when the check's context ends.
const aipG11UntilStop = time.Duration(math.MaxInt64)

// aipG11Hold writes the bearer of every agent to its file in the folder dir and
// mints a new token for each of them in the first region into it at each
// interval every, until stop. The interval is one call of the kit's wait helper
// poll for all agents; its first round, at once, mints nothing, as the files
// hold the bearers already.
func aipG11Hold(ctx context.Context, a aipG08Check, cc *CheckContext, dir string, bearers map[string]string, every time.Duration) (*aipG11Tokens, error) {
	t := &aipG11Tokens{dir: dir, renewed: map[string]int{}, failed: map[string]error{}, done: make(chan struct{})}
	for _, agent := range aipG11Agents {
		if err := aipG11Write(t.path(agent), bearers[agent]); err != nil {
			return nil, fmt.Errorf("the agent token of %s could not be written for agent-eval: %v", agent, err)
		}
	}
	hctx, cancel := context.WithCancel(ctx)
	t.cancel = cancel
	go func() {
		defer close(t.done)
		first := true
		// poll ends only with hctx, at stop: f never returns done or an
		// error, a renewal that failed is kept in t.failed.
		_, _ = poll(hctx, aipG11UntilStop, every, func() (bool, string, error) {
			if first {
				first = false
				return false, "", nil
			}
			for _, agent := range aipG11Agents {
				// A mint that hangs takes its share of the interval, not
				// the renewal of the agents after it.
				t.renew(hctx, a, cc, agent, every/time.Duration(len(aipG11Agents)))
			}
			return false, "", nil
		})
	}()
	return t, nil
}

// renew mints one new token for agent within the time limit into its file.
func (t *aipG11Tokens) renew(ctx context.Context, a aipG08Check, cc *CheckContext, agent string, limit time.Duration) {
	mctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	next, err := a.mint(mctx, cc, cc.Regions[0], agent)
	if err == nil {
		err = aipG11Write(t.path(agent), next)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err != nil {
		t.failed[agent] = err
	} else {
		t.renewed[agent]++
	}
}

// path is the file that holds the token of agent.
func (t *aipG11Tokens) path(agent string) string { return filepath.Join(t.dir, "bearer-"+agent) }

// stop ends the renewals and returns once no mint runs any more.
func (t *aipG11Tokens) stop() {
	t.cancel()
	<-t.done
}

// state is how many renewals were written for agent and the last that failed.
func (t *aipG11Tokens) state(agent string) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.renewed[agent], t.failed[agent]
}

// aipG11Write replaces the file path whole with token, mode 0600: a reader
// sees the old token or the new one, never a part.
func aipG11Write(path, token string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".bearer-")
	if err != nil {
		return err
	}
	_, werr := f.WriteString(token)
	if err := errors.Join(werr, f.Chmod(0o600), f.Close()); err != nil {
		_ = os.Remove(f.Name())
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		_ = os.Remove(f.Name())
		return err
	}
	return nil
}

// aipG11Needs refuses a run that has no region or no console address.
func aipG11Needs(cc *CheckContext) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	if cc.API == nil || cc.API.Base == "" {
		return errors.New("the run has no console address, which mints the agent token")
	}
	return nil
}

// aipG11Open runs steps n to n+2 of check id: every agent is Ready, a token
// is minted for each and the A2A address is reached. It returns the token of
// each agent, the forwarded address and the call that stops the forward, never nil; ok is
// false when a step failed.
func aipG11Open(ctx context.Context, a aipG08Check, cc *CheckContext, rec StepRecorder, id string, n int) (bearers map[string]string, addr string, stop func(), ok bool) {
	stop = func() {}
	region := cc.Regions[0]
	if !checkStep(rec, id, n, "the Agents "+strings.Join(aipG11Agents, ", ")+" of the namespace "+aipG07Org+" are Ready", func(ev Evidence) error {
		for _, agent := range aipG11Agents {
			last, err := poll(ctx, a.wait, a.every, func() (bool, string, error) {
				out, err := a.kubectl(region, ctx, nil, "-n", aipG07Org, "get", "agents.api.kagent.dev", agent, "-o",
					`jsonpath={range .status.conditions[?(@.type=="Ready")]}{.status}|{.reason}|{.message}{end}`)
				if err != nil {
					return false, strings.TrimSpace(err.Error()), nil
				}
				f := strings.SplitN(strings.TrimSpace(string(out)), "|", 3)
				if f[0] == "" {
					return false, "the Agent has no Ready condition", nil
				}
				f = append(f, "", "")
				return f[0] == "True", fmt.Sprintf("Ready %s (%s): %s", f[0], f[1], f[2]), nil
			})
			ev["ready_"+agent] = last
			if err != nil {
				return fmt.Errorf("the Agent %s/%s is not Ready: %v", aipG07Org, agent, err)
			}
		}
		return nil
	}) {
		return nil, "", stop, false
	}
	if !checkStep(rec, id, n+1, "an agent token of Organization "+aipG07Org+" is minted for each of the agents", func(ev Evidence) error {
		bearers = map[string]string{}
		for _, agent := range aipG11Agents {
			token, err := a.mint(ctx, cc, region, agent)
			if err != nil {
				return fmt.Errorf("the agent token of %s: %v", agent, err)
			}
			bearers[agent] = token
		}
		ev["token_minted"], ev["token_agents"] = true, aipG11Agents
		return nil
	}) {
		return nil, "", stop, false
	}
	if !checkStep(rec, id, n+2, "the A2A address of the Organization's agent runtime is reached", func(ev Evidence) error {
		got, end, err := a.forward(ctx, region, aipG07Org, aipG08Service, aipG08Port)
		if err != nil {
			return err
		}
		stop, addr = end, got
		ev["service"], ev["port"] = aipG07Org+"/"+aipG08Service, aipG08Port
		return nil
	}) {
		return nil, "", stop, false
	}
	return bearers, addr, stop, true
}

// aipG11Base is the A2A URL of agent behind the forwarded address addr.
func aipG11Base(addr, agent string) string {
	return "http://" + addr + "/agents/" + aipG07Org + "/" + agent
}

// aipG11Args is the command line of agent-eval that asks the agent at url
// the evaluation set in the folder set, with the bearer in the file held.
func aipG11Args(set, url, held string) []string {
	return []string{"--run", set, "--url", url, "--token-file", held, "--user", aipG08User}
}

// aipG11GoBuild builds agent-eval from the tree at root.
func aipG11GoBuild(ctx context.Context, root, bin string) error {
	cmd := exec.CommandContext(ctx, "go", "build", "-o", bin, "./cmd/agent-eval")
	cmd.Dir = filepath.Join(root, filepath.FromSlash(aipG11Guards))
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go build ./cmd/agent-eval in %s: %v: %s", aipG11Guards, err, lastLine(out.String()))
	}
	return nil
}

// aipG11Exec runs bin with args and returns its exit code and what it wrote.
func aipG11Exec(ctx context.Context, bin string, args ...string) (int, string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return 0, "", fmt.Errorf("agent-eval did not run: %v", err)
	}
	return cmd.ProcessState.ExitCode(), out.String(), nil
}
