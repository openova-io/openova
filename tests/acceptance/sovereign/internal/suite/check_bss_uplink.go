package suite

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/engine"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check BSS-G13, An instance reports its usage (BSS-302), on the first region,
// through a port forward to chargeback/chargeback, as the first address of the
// engine's OPERATOR_EMAILS. It proves the child's side of the instance link:
// the parent's side is BSS-G12.
//  1. The uplink settings answer this instance's id, a UUID, and whether a
//     link secret is stored, never the secret
//     (GET /api/v1/billing-settings/uplink).
//  2. An instance that reports to no parent refuses to report a day (409) and
//     is set to report to a parent of the check's own, whose address resolves
//     nowhere, so no statement leaves the Sovereign; a link secret of the
//     check's own is given only when none is stored
//     (PUT /api/v1/billing-settings/uplink). An instance that already
//     reports to a parent keeps it.
//  3. The day before yesterday's statement is built and queued under a
//     revision, and asking again queues nothing and answers the same revision
//     (POST /api/v1/billing-settings/uplink/run).
//  4. The statement waits in the commercial outbox as a usage statement keyed
//     by its day and revision (the list answers no document), and the
//     engine's delivery loop attempts it within three minutes: sent to the
//     check's own parent, the row shows an attempt whose last error says the
//     parent did not answer, so an engine that never sends fails here. The
//     uplink settings list the day under the revision
//     (GET /api/v1/commercial/outbox, GET /api/v1/billing-settings/uplink).
//  5. The settings the check changed are put back, also after a failed step:
//     no parent and the address held before. Two things stay, since the
//     engine has no call for them: a link secret the check gave stays stored
//     (store.SetUplink keeps the stored secret when none is given), and the
//     statement it queued waits in the outbox while the uplink is off
//     (federation.Uplink.DeliverDocument answers ErrOff and the row is tried
//     again later).
const uplinkID = "BSS-G13"

// uplinkUnanswered is how the engine's last error begins when the parent's
// address answers nothing (federation.Uplink.DeliverDocument).
const uplinkUnanswered = "the parent did not answer"

// uplinkParent is the parent of the check's own: the top-level domain
// .invalid resolves nowhere, so a statement sent to it is never received.
const uplinkParent = "https://bss-g13.acceptance.invalid"

// anyUUID is an id as the engine draws them.
var anyUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// uplinkFields are the fields the uplink settings answer, and no other.
var uplinkFields = []string{"days", "instance_id", "mode", "secret_set", "updated_at", "url"}

// uplinkView is the answer of GET and PUT /api/v1/billing-settings/uplink.
type uplinkView struct {
	Mode       string      `json:"mode"`
	URL        string      `json:"url"`
	SecretSet  bool        `json:"secret_set"`
	InstanceID string      `json:"instance_id"`
	Days       []uplinkDay `json:"days"`
}

// uplinkDay is a day the instance reported, under its latest revision.
type uplinkDay struct {
	Day      string `json:"day"`
	Revision int    `json:"revision"`
}

// outboxEntry is an entry of GET /api/v1/commercial/outbox.
type outboxEntry struct {
	DocType        string `json:"doc_type"`
	IdempotencyKey string `json:"idempotency_key"`
	Attempts       int    `json:"attempts"`
	LastError      string `json:"last_error,omitempty"`
}

// uplinkRun is the answer of POST /api/v1/billing-settings/uplink/run.
type uplinkRun struct {
	Day      string `json:"day"`
	Revision int    `json:"revision"`
	Queued   bool   `json:"queued"`
}

type uplinkCheck struct {
	kubectl kubectlFunc
	forward forwardFunc
	http    *http.Client
	now     func() time.Time
	// wait bounds step 4's wait for the delivery loop's first attempt, read
	// every so often; the loop looks for due rows every 30 seconds.
	wait, every time.Duration
}

func init() {
	RegisterCheck(uplinkCheck{kubectl: kube.Region.Run, forward: portForward, http: &http.Client{Timeout: 30 * time.Second}, now: time.Now,
		wait: 3 * time.Minute, every: 10 * time.Second})
}

func (uplinkCheck) ID() string { return uplinkID }

const uplinkPath = "/api/v1/billing-settings/uplink"

// readUplink reads the uplink settings and reports a field that is not one of
// the settings', so a secret answered under any name fails the check.
func readUplink(ctx context.Context, eng *engine.Client, method string, in any) (uplinkView, error) {
	var raw map[string]json.RawMessage
	var v uplinkView
	if err := eng.Do(ctx, method, uplinkPath, in, &raw); err != nil {
		return v, err
	}
	for k := range raw {
		if !slices.Contains(uplinkFields, k) {
			return v, fmt.Errorf("%s %s answered the field %q; want only %v, never the link secret", method, uplinkPath, k, uplinkFields)
		}
	}
	b, err := json.Marshal(raw)
	if err == nil {
		err = json.Unmarshal(b, &v)
	}
	return v, err
}

// newLinkSecret is a random secret of the check's own.
func newLinkSecret() (string, error) {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "bss-g13-" + hex.EncodeToString(b[:]), nil
}

func (c uplinkCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	// The day before yesterday by the check's clock an hour back: a day the
	// engine reads as past whatever the skew of the two clocks at midnight.
	day := statementDay(c.now()).AddDate(0, 0, -2).Format(time.DateOnly)
	var eng *engine.Client
	var prior uplinkView
	changed := false
	stop := func() {}
	defer func() { stop() }()
	defer func() {
		if !changed {
			return
		}
		checkStep(rec, uplinkID, 5, "the uplink settings the check changed are put back: no parent and the address held before (PUT /api/v1/billing-settings/uplink)", func(ev Evidence) error {
			end, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute) // also when the run is interrupted
			defer cancel()
			ev["url"] = prior.URL
			got, err := readUplink(end, eng, http.MethodPut, map[string]string{"mode": "none", "url": prior.URL})
			if err != nil {
				return err
			}
			if got.Mode != "none" || got.URL != prior.URL {
				return fmt.Errorf("PUT %s answered the mode %q to %q; want none to %q, as before the check", uplinkPath, got.Mode, got.URL, prior.URL)
			}
			return nil
		})
	}()
	if !checkStep(rec, uplinkID, 1, "the uplink settings answer this instance's id and whether a link secret is stored, never the secret (GET /api/v1/billing-settings/uplink)", func(ev Evidence) error {
		var err error
		var end func()
		if eng, end, err = (billFileCheck{kubectl: c.kubectl, forward: c.forward, http: c.http}).connect(ctx, region); err != nil {
			return err
		}
		stop = end
		if prior, err = readUplink(ctx, eng, http.MethodGet, nil); err != nil {
			return err
		}
		ev["mode"], ev["url"], ev["instance"], ev["secret_set"] = prior.Mode, prior.URL, prior.InstanceID, prior.SecretSet
		switch {
		case !anyUUID.MatchString(prior.InstanceID):
			return fmt.Errorf("GET %s answered the instance id %q; want a UUID", uplinkPath, prior.InstanceID)
		case prior.Mode != "push" && prior.Mode != "none":
			return fmt.Errorf("GET %s answered the mode %q; want push or none", uplinkPath, prior.Mode)
		case prior.Mode == "push" && (prior.URL == "" || !prior.SecretSet):
			return fmt.Errorf("GET %s answered push to %q with a link secret %t; want a parent's address and a secret", uplinkPath, prior.URL, prior.SecretSet)
		}
		return nil
	}) {
		return nil
	}
	if !checkStep(rec, uplinkID, 2, "an instance that reports to no parent refuses to report a day and is set to report to a parent of the check's own (PUT /api/v1/billing-settings/uplink)", func(ev Evidence) error {
		if prior.Mode == "push" {
			ev["parent"] = "the one configured"
			return nil
		}
		ev["parent"] = uplinkParent
		var se *engine.StatusError
		err := eng.Do(ctx, http.MethodPost, uplinkPath+"/run", map[string]string{"day": day}, nil)
		if !errors.As(err, &se) || se.Status != http.StatusConflict {
			return fmt.Errorf("POST %s/run with no parent: %v; want 409", uplinkPath, err)
		}
		in := map[string]string{"mode": "push", "url": uplinkParent}
		if !prior.SecretSet {
			secret, err := newLinkSecret()
			if err != nil {
				return fmt.Errorf("no link secret can be drawn: %w", err)
			}
			in["secret"] = secret
		}
		ev["secret_given"] = !prior.SecretSet
		changed = true // also when the answer is lost after the write
		got, err := readUplink(ctx, eng, http.MethodPut, in)
		if err != nil {
			return err
		}
		if got.Mode != "push" || got.URL != uplinkParent || !got.SecretSet || got.InstanceID != prior.InstanceID {
			return fmt.Errorf("PUT %s answered %q to %q with a link secret %t for %q; want push to %s with a secret for %s", uplinkPath, got.Mode, got.URL, got.SecretSet, got.InstanceID, uplinkParent, prior.InstanceID)
		}
		return nil
	}) {
		return nil
	}
	var run uplinkRun
	if !checkStep(rec, uplinkID, 3, "the day's statement is built and queued under a revision, and asking again queues nothing (POST /api/v1/billing-settings/uplink/run)", func(ev Evidence) error {
		ev["day"] = day
		if err := eng.Do(ctx, http.MethodPost, uplinkPath+"/run", map[string]string{"day": day}, &run); err != nil {
			return err
		}
		ev["revision"], ev["queued"] = run.Revision, run.Queued
		if run.Day != day || run.Revision < 1 {
			return fmt.Errorf("POST %s/run answered the day %q under revision %d; want %s under a revision from 1", uplinkPath, run.Day, run.Revision, day)
		}
		var again uplinkRun
		if err := eng.Do(ctx, http.MethodPost, uplinkPath+"/run", map[string]string{"day": day}, &again); err != nil {
			return err
		}
		if again != (uplinkRun{Day: day, Revision: run.Revision}) {
			return fmt.Errorf("POST %s/run again answered the day %q under revision %d queued %t; want %s under revision %d and nothing queued", uplinkPath, again.Day, again.Revision, again.Queued, day, run.Revision)
		}
		return nil
	}) {
		return nil
	}
	checkStep(rec, uplinkID, 4, "the statement waits in the commercial outbox keyed by its day and revision and is attempted, to the check's own parent unanswered, and the settings list the day (GET /api/v1/commercial/outbox)", func(ev Evidence) error {
		key := day + "/" + strconv.Itoa(run.Revision)
		ev["key"] = key
		own := prior.Mode != "push" // the check's own parent, which answers nothing
		var row outboxEntry
		_, err := poll(ctx, c.wait, c.every, func() (bool, string, error) {
			var box struct {
				Entries []outboxEntry `json:"entries"`
			}
			if err := eng.Do(ctx, http.MethodGet, "/api/v1/commercial/outbox?all=1&limit=500", nil, &box); err != nil {
				return false, "", err
			}
			i := slices.IndexFunc(box.Entries, func(e outboxEntry) bool {
				return e.DocType == "usage-statement" && e.IdempotencyKey == key
			})
			if i < 0 {
				return false, "", fmt.Errorf("the commercial outbox of %d entries holds no usage statement %s", len(box.Entries), key)
			}
			row = box.Entries[i]
			seen := fmt.Sprintf("%d attempts, the last error %q", row.Attempts, row.LastError)
			return row.Attempts >= 1 && (!own || strings.HasPrefix(row.LastError, uplinkUnanswered)), seen, nil
		})
		ev["attempts"], ev["last_error"] = row.Attempts, row.LastError
		if err != nil {
			if own {
				return fmt.Errorf("the usage statement %s shows no delivery attempt whose last error says %q: %w", key, uplinkUnanswered, err)
			}
			return fmt.Errorf("the usage statement %s shows no delivery attempt: %w", key, err)
		}
		got, err := readUplink(ctx, eng, http.MethodGet, nil)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(got.Days, func(d uplinkDay) bool {
			return d.Day == day && d.Revision == run.Revision
		}) {
			return fmt.Errorf("GET %s lists %d days and not %s under revision %d", uplinkPath, len(got.Days), day, run.Revision)
		}
		return nil
	})
	return nil
}
