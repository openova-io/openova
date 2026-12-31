package pivot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ownerwait"
	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/storetls"
)

// parent-release asks the parent to erase its copy of every state, which
// cannot be undone. What state-push recorded says what was true when the
// Sovereign took the states over; StoreReader reads what is true now, from the
// Sovereign's own bucket and with the back end state-push writes through.

// State is what tells one copy of a state from another.
type State struct {
	Serial  uint64
	Lineage string
	Sum     string // of its resources, tfstate.sum; empty when it is not known
}

// StateOf reads the state document raw. A document without a serial or a
// lineage cannot be compared and is an error.
func StateOf(raw []byte) (State, error) {
	var has struct {
		Serial *uint64 `json:"serial"`
	}
	if err := json.Unmarshal(raw, &has); err != nil || has.Serial == nil {
		return State{}, errors.New("not a state: it has no serial")
	}
	s, err := parseState(raw)
	if err != nil {
		return State{}, err
	}
	return s.state()
}

func (s *tfstate) state() (State, error) {
	if s == nil {
		return State{}, errors.New("no state")
	}
	sum, err := s.sum()
	return State{Serial: s.Serial, Lineage: s.Lineage, Sum: sum}, err
}

// Behind says why s cannot take the place of o, and is empty when it can: s is
// of o's lineage, not older, and at the same serial it holds the same
// resources.
func (s State) Behind(o State) string {
	switch {
	case s.Lineage != o.Lineage:
		return fmt.Sprintf("is of lineage %s and not of %s", s.Lineage, o.Lineage)
	case s.Serial < o.Serial:
		return fmt.Sprintf("is at serial %d, older than %d", s.Serial, o.Serial)
	case s.Serial == o.Serial && s.Sum != "" && o.Sum != "" && s.Sum != o.Sum:
		return fmt.Sprintf("holds other resources at the same serial %d", s.Serial)
	}
	return ""
}

// StoredState is one state state-push moved, as the Sovereign's bucket holds
// it now.
type StoredState struct {
	Key      string // its key in the bucket
	File     string // its file in the custody bundle
	Held     bool   // whether the bucket holds a state at Key
	State    State  // what it holds there
	Recorded State  // what it held when state-push last ran
	Handed   State  // what the parent had handed over then
}

// StoreReader is what a step beside ownership-pivot needs to read the states
// in the Sovereign's bucket, with the meaning of the pivot's own flags.
type StoreReader struct {
	StatusNS, StatusName     string
	Workdir, TreeDir         string
	BaoAddr, BaoRole, CAFile string
	JWTFile, BucketSecret    string
	CLIConfig                string
	Tofu, Identity           string
}

// Read reads every state state-push recorded from the bucket. It writes
// nothing there.
func (o StoreReader) Read(ctx context.Context) ([]StoredState, error) {
	c, _, err := inCluster()
	if err != nil {
		return nil, err
	}
	cfg := config{statusNS: o.StatusNS, statusName: o.StatusName, workdir: o.Workdir, treeDir: o.TreeDir, baoAddr: o.BaoAddr,
		baoRole: o.BaoRole, caFile: o.CAFile, jwtFile: o.JWTFile, bucketSecret: o.BucketSecret, cliConfig: o.CLIConfig}
	return storedStates(ctx, cfg, wire(cfg, c, storetls.New(30*time.Second, cfg.caFile), o.Tofu, o.Identity))
}

func storedStates(ctx context.Context, cfg config, d deps) (out []StoredState, err error) {
	red := &redactor{}
	defer func() {
		if err != nil {
			var owed *ownerwait.PivotOwed
			missing := errors.As(err, &owed)
			if err = red.error(err); missing {
				err = &ownerwait.PivotOwed{Err: err}
			}
		}
	}()
	p, cleanup, err := openRun(ctx, cfg, d, red)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	units, err := BootstrapUnits(p.status)
	if err != nil {
		return nil, &ownerwait.PivotOwed{Err: err}
	}
	want, err := p.groups()
	if err != nil {
		return nil, err
	}
	groups, err := groupsPushed(p.status, want)
	if err != nil {
		return nil, &ownerwait.PivotOwed{Err: err}
	}
	for _, t := range p.allTargets(units, groups) {
		// A token per state: the role's tokens live 15 minutes, and the first
		// read of a cloud installs its providers.
		if err := p.logIn(ctx); err != nil {
			return nil, err
		}
		remote, err := p.pull(ctx, t)
		if err != nil {
			return nil, err
		}
		s := StoredState{Key: t.key, File: t.custody, Held: remote != nil, Recorded: p.recorded(t), Handed: p.handed(t)}
		if s.Held {
			if s.State, err = remote.state(); err != nil {
				return nil, fmt.Errorf("the state of %s: %w", t.key, err)
			}
		}
		out = append(out, s)
	}
	return out, nil
}

// recorded is what state-push recorded of t; it has no lineage when nothing is
// recorded, so that no state counts as the recorded one.
func (p *pivot) recorded(t target) State {
	serial, err := strconv.ParseUint(p.status[t.status+"Serial"], 10, 64)
	if err != nil {
		return State{}
	}
	return State{Serial: serial, Lineage: p.status[t.status+"Lineage"], Sum: p.status[t.status+"Sum"]}
}

// handed is the state of the custody bundle state-push last took over at t. The
// record of an older release does not have it: there it is what the bucket held.
func (p *pivot) handed(t target) State {
	s := p.recorded(t)
	serial, err := strconv.ParseUint(p.status[t.status+"HandedSerial"], 10, 64)
	if err != nil {
		return s
	}
	return State{Serial: serial, Lineage: s.Lineage, Sum: p.status[t.status+"HandedSum"]}
}

// handedNewer says why remote, the state in the bucket, is not what the custody
// bundle hands over at t now: the parent may have sent a newer bundle since
// state-push recorded t. It is empty when the bundle, or its file, is gone:
// there is then nothing to take over.
func (p *pivot) handedNewer(ctx context.Context, t target, remote *tfstate) (string, error) {
	if held, err := p.readCustody(ctx); err != nil || !held {
		return "", err
	}
	raw, ok := p.custody[t.custody]
	if !ok {
		return "", nil
	}
	local, err := parseState(raw)
	var handed, now State
	if err == nil {
		handed, err = local.state()
	}
	if err != nil {
		return "", fmt.Errorf("the %s of the custody bundle: %w", t.custody, err)
	}
	if now, err = remote.state(); err != nil {
		return "", fmt.Errorf("%s: %w", t.key, err)
	}
	if why := now.Behind(handed); why != "" {
		return fmt.Sprintf("%s %s of the custody bundle", t.key, why), nil
	}
	if at := p.handed(t); at.Serial < handed.Serial {
		return fmt.Sprintf("the custody bundle holds serial %d of %s, newer than the %d taken over", handed.Serial, t.key, at.Serial), nil
	}
	return "", nil
}

// strayState names a state of the custody bundle, of this deployment, that is
// none of ts: nobody takes it over, and the parent would erase the other copy.
func (p *pivot) strayState(ts []target) string {
	known := map[string]bool{}
	for _, t := range ts {
		known[t.custody] = true
	}
	for _, name := range sortedNames(p.custody) {
		ours := strings.HasPrefix(name, "tofu-state/") || strings.HasPrefix(name, p.kit.deploymentID+"~")
		if ours && strings.HasSuffix(name, "/terraform.tfstate") && !known[name] {
			return name
		}
	}
	return ""
}
