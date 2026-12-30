// Package parentaccess is what an installation tells its owner about its
// parent's access: whether the parent can still get in, and since when it has
// not. The installation reads the facts about itself, with its own service
// account, and gives them as parentAccess of the cutover status route
// (docs/contracts/sovereign-parent-access.schema.json).
//
// The report is the installation's own word. The acceptance suite holds it
// against the clusters while a login to them still exists (SOV-G05, SOV-G07,
// SOV-G08), and against probes from outside afterwards.
//
// A fact that could not be read is NotRead with its reason, never Out. No
// Secret's data is read: of a pull Secret only the metadata is asked for.
package parentaccess

import (
	"context"
	"regexp"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// The states of a fact and of the whole report.
const (
	In      = "in"       // the parent can still get in this way, or nothing shows that it cannot
	Out     = "out"      // read, and the parent is out
	NotRead = "not-read" // not known; Why says why
)

// The states of Rows, beside NotRead.
const (
	Current = "current"
	Behind  = "behind"
)

const (
	// Refresh is the age from which a call has the facts read again.
	Refresh = time.Minute
	// readLimit bounds one reading of every region; the regions are read at the same time.
	readLimit = 25 * time.Second
	// callerWait is how long a call waits for a reading that it started.
	callerWait = 2 * time.Second
	// Window is the least span of the API's log in which silence is silence:
	// two periods of the 5-minute loops that the hand-over ends.
	Window = 10 * time.Minute
	// behindLimit: a node dates its state at least every 5 minutes, so rows
	// that lag by two of these periods have lost the region.
	behindLimit = 10 * time.Minute
)

// Fact is the head of every fact: its state, when it was read, and in plain
// words what stands behind a state that is not Out.
type Fact struct {
	State  string `json:"state"`
	ReadAt string `json:"readAt"`
	Why    string `json:"why,omitempty"`
}

// Addresses: how many addresses the units of the first boot still let in.
type Addresses struct {
	Fact
	Units map[string]int `json:"units,omitempty"`
}

// PullSecrets names the pull Secrets that count as holding a login of the
// parent's registry. Names only.
type PullSecrets struct {
	Fact
	Count int      `json:"count"`
	Names []string `json:"names"`
}

// Requests counts the requests on the routes that only the parent calls, in
// the access log of the region's API. The log begins with the API's container
// and is cut when it grows long: CoveredFrom and CoveredTo say what it held.
type Requests struct {
	Fact
	// Since is the release of the parent; before it, the start of the cutover.
	Since       string `json:"since,omitempty"`
	Released    bool   `json:"released"`
	CoveredFrom string `json:"coveredFrom,omitempty"`
	CoveredTo   string `json:"coveredTo,omitempty"`
	Count       int    `json:"count"`
	// Accepted are those of Count that the API did not refuse.
	Accepted int    `json:"accepted"`
	Last     string `json:"last,omitempty"`
}

// Rows says whether the lists of the console still follow the region. They are
// a copy that the API keeps, and a list that has lost its region answers with
// its last rows and no error. Judged by the nodes: the state that a node dated
// last, in the region and in the copy. It is no part of the parent's access.
type Rows struct {
	Fact
	// Newest is the time of the newest state of a node that the copy holds.
	Newest string `json:"newest,omitempty"`
}

// Region holds the facts of one region.
type Region struct {
	Region      string      `json:"region"`
	Primary     bool        `json:"primary"`
	Account     Fact        `json:"account"`
	Addresses   *Addresses  `json:"addresses,omitempty"` // the first region only: the units live there
	PullSecrets PullSecrets `json:"pullSecrets"`
	Requests    Requests    `json:"requests"`
	Rows        Rows        `json:"rows"`
}

// Hold is the length this installation sets for the deny-egress hold of its
// last test, in seconds; 0 where it sets none and the built-in length holds.
type Hold struct {
	Seconds int    `json:"seconds"`
	ReadAt  string `json:"readAt"`
	NotRead string `json:"notRead,omitempty"`
}

// Report is parentAccess of the cutover status response.
type Report struct {
	State      string   `json:"state"`
	ReadAt     string   `json:"readAt,omitempty"`
	AgeSeconds int      `json:"ageSeconds"`
	EgressHold Hold     `json:"egressHold"`
	Regions    []Region `json:"regions"`
	// NotRead names every region, or list of regions, that gave no facts.
	NotRead []string `json:"notRead,omitempty"`
}

// Source is a region to read: Name is the caller's name for it, the first one
// is the region the API runs in.
type Source struct {
	Name string
	Core kubernetes.Interface
}

// Sources lists the regions, and in words what it could not list.
type Sources func(context.Context) ([]Source, []string)

// Nodes gives, for each node in the API's copy of every region, the time that
// the node put on its state last. nil where the API keeps no copy.
type Nodes func() map[types.UID]time.Time

// Cache keeps the last report. Its zero value is ready.
type Cache struct {
	mu   sync.Mutex
	last *Report
	at   time.Time
	busy chan struct{}
	now  func() time.Time
}

func (c *Cache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// Report gives the last reading with its age. A reading older than Refresh is
// renewed; the call waits for it for a moment only, so a region that hangs
// costs the owner's page seconds and never its answer. status is the cutover's
// record; without a cutover there is nothing to say, and the answer is nil.
func (c *Cache) Report(ctx context.Context, status map[string]string, sources Sources, nodes Nodes) *Report {
	if status["cutoverStartedAt"] == "" {
		return nil
	}
	c.mu.Lock()
	if c.busy == nil && (c.last == nil || c.clock().Sub(c.at) >= Refresh) {
		done := make(chan struct{})
		c.busy = done
		rec := recordOf(status)
		// The reading outlives the call that began it.
		go c.read(context.WithoutCancel(ctx), rec, sources, nodes, done)
	}
	busy := c.busy
	c.mu.Unlock()
	if busy != nil {
		wait := time.NewTimer(callerWait)
		defer wait.Stop()
		select {
		case <-busy:
		case <-wait.C:
		case <-ctx.Done():
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.last == nil {
		return &Report{State: NotRead, Regions: []Region{}, NotRead: []string{"the first reading has not ended yet"},
			EgressHold: Hold{NotRead: "the first reading has not ended yet"}}
	}
	out := *c.last
	out.AgeSeconds = int(c.clock().Sub(c.at) / time.Second)
	return &out
}

func (c *Cache) read(ctx context.Context, rec record, sources Sources, nodes Nodes, done chan struct{}) {
	ctx, cancel := context.WithTimeout(ctx, readLimit)
	defer cancel()
	// The age counts from the begin: a fact is at least as new as it says.
	began := c.clock()
	rep := read(ctx, rec, sources, nodes, began)
	c.mu.Lock()
	c.last, c.at, c.busy = rep, began, nil
	c.mu.Unlock()
	close(done)
}

// errText is the tail of a line of Sources that holds the text of an error,
// which may name an address.
var errText = regexp.MustCompile(`( cannot be read| gives no client): .*`)

func read(ctx context.Context, rec record, sources Sources, nodes Nodes, now time.Time) *Report {
	regions, missing := sources(ctx)
	for i, m := range missing {
		missing[i] = errText.ReplaceAllString(m, "$1")
	}
	var seen map[types.UID]time.Time
	if nodes != nil {
		seen = nodes()
	}
	rep := &Report{ReadAt: stamp(now), Regions: make([]Region, len(regions)), NotRead: missing,
		EgressHold: Hold{ReadAt: stamp(now), NotRead: "no region was read"}}
	var wg sync.WaitGroup
	for i, src := range regions {
		wg.Go(func() {
			r := reader{core: src.Core, rec: rec, seen: seen, at: now}
			var hold Hold
			rep.Regions[i], hold = r.region(ctx, src.Name, i == 0)
			if i == 0 {
				rep.EgressHold = hold
			}
		})
	}
	wg.Wait()
	rep.State = stateOf(rep)
	return rep
}

// stateOf: one way in is in; one fact that is not known keeps the rest from
// being out.
func stateOf(rep *Report) string {
	states := []string{}
	for _, r := range rep.Regions {
		states = append(states, r.Account.State, r.PullSecrets.State, r.Requests.State)
		if r.Addresses != nil {
			states = append(states, r.Addresses.State)
		}
	}
	state := Out
	if len(rep.Regions) == 0 || len(rep.NotRead) > 0 {
		state = NotRead
	}
	for _, s := range states {
		if s == In {
			return In
		}
		if s != Out {
			state = NotRead
		}
	}
	return state
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }
