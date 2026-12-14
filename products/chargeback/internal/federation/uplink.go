package federation

// This file is the child's side of the wire: the instance builds one
// statement per day from its own usage, queues it in the commercial outbox
// with a revision, and the outbox delivers it to the parent over https,
// signed with the link secret the parent issued.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/commercial/external"
	"github.com/openova-io/openova/products/chargeback/internal/crypto"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

const (
	// Lookback is how far back the daily build looks: a day whose usage
	// changed within it is sent again under its next revision, until the
	// parent closes it.
	Lookback = 35 * 24 * time.Hour
	// maxAnswerBytes bounds what is read of the parent's answer.
	maxAnswerBytes = 64 << 10
)

// Uplink reports this instance's usage to its parent. Queue and Tick build
// and queue the statements; DeliverDocument is the outbox's transport for
// them (an external.Exporter), so they are retried, shown and retried by
// hand like every other document.
type Uplink struct {
	Store *store.Store
	Keys  *crypto.Keyring
	// Client posts the statements; nil is a client with a 30-second timeout
	// that follows no redirect.
	Client *http.Client
	// Notify is told, once per day, that the parent closed a day and takes
	// no more usage for it; nil tells no one.
	Notify func(ctx context.Context, day, detail string)
	// Now is injectable for tests.
	Now func() time.Time
}

var _ external.Exporter = (*Uplink)(nil)

func (u *Uplink) now() time.Time {
	if u.Now != nil {
		return u.Now().UTC()
	}
	return time.Now().UTC()
}

func (u *Uplink) client() *http.Client {
	if u.Client != nil {
		return u.Client
	}
	return &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// ErrOff is a statement asked for while the uplink is off.
var ErrOff = errors.New("this instance reports its usage to no parent")

// Queue builds the statement of one day (a UTC midnight) and queues it under
// the next revision, unless its lines are the ones already queued. A day the
// parent closed is refused with store.ErrConflict.
func (u *Uplink) Queue(ctx context.Context, day time.Time) (store.UplinkQueued, error) {
	up, err := u.Store.GetUplink(ctx)
	if err != nil {
		return store.UplinkQueued{}, err
	}
	if up.Mode != store.LinkModePush {
		return store.UplinkQueued{}, ErrOff
	}
	id, err := u.Store.InstanceID(ctx)
	if err != nil {
		return store.UplinkQueued{}, err
	}
	day = day.UTC()
	byDay, err := u.Store.UplinkLines(ctx, day, day.Add(24*time.Hour))
	if err != nil {
		return store.UplinkQueued{}, err
	}
	return u.queue(ctx, id, day, byDay[day.Format(time.DateOnly)])
}

func (u *Uplink) queue(ctx context.Context, id string, day time.Time, in []store.InstanceStatementLine) (store.UplinkQueued, error) {
	lines := make([]Line, 0, len(in))
	for _, l := range in {
		lines = append(lines, Line{SKU: l.SKU, Unit: l.Unit, Quantity: string(l.Quantity)})
	}
	hash, err := linesHash(lines)
	if err != nil {
		return store.UplinkQueued{}, err
	}
	return u.Store.QueueUplinkStatement(ctx, day, hash, func(revision int) ([]byte, error) {
		body, err := Encode(Statement{Schema: Schema, InstanceID: id, Day: day.Format(time.DateOnly), Revision: revision, Lines: lines})
		if err != nil {
			return nil, err
		}
		// The parent reads the statement with the same Parse: one it would
		// refuse for its form is never queued.
		if _, err := Parse(body, id, u.now()); err != nil {
			return nil, err
		}
		return body, nil
	})
}

// linesHash is the hash of a day's lines without the revision, which decides
// whether the day changed since it was last queued.
func linesHash(lines []Line) (string, error) {
	b, err := json.Marshal(lines)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// Tick is the daily build: every day of the lookback before today that the
// parent did not close is queued when its lines changed. A day without usage
// is queued only when it is yesterday, so the parent hears from the instance
// every day, or when a revision of it was sent before, so usage that moved
// away is taken back. It does nothing while the uplink is off, and returns
// how many statements it queued.
func (u *Uplink) Tick(ctx context.Context) (int, error) {
	up, err := u.Store.GetUplink(ctx)
	if err != nil {
		return 0, err
	}
	if up.Mode != store.LinkModePush {
		return 0, nil
	}
	id, err := u.Store.InstanceID(ctx)
	if err != nil {
		return 0, err
	}
	today := u.now().Truncate(24 * time.Hour)
	from := today.Add(-Lookback)
	days, err := u.Store.ListUplinkDays(ctx, 400)
	if err != nil {
		return 0, err
	}
	held := make(map[string]store.UplinkDay, len(days))
	for _, d := range days {
		held[d.Day] = d
	}
	queued := 0
	var first error
	for day := from; day.Before(today); day = day.Add(24 * time.Hour) {
		key := day.Format(time.DateOnly)
		h, sent := held[key]
		if h.Closed {
			continue
		}
		// Each day is read alone: a day that cannot be stated (a total below
		// zero, a SKU in two units) fails only itself, never the other days.
		byDay, err := u.Store.UplinkLines(ctx, day, day.Add(24*time.Hour))
		if err != nil {
			slog.Warn("uplink: reading the day's usage failed", "day", key, "error", err)
			if first == nil {
				first = fmt.Errorf("day %s: %w", key, err)
			}
			continue
		}
		lines := byDay[key]
		if len(lines) == 0 && !sent && !day.Equal(today.Add(-24*time.Hour)) {
			continue
		}
		q, err := u.queue(ctx, id, day, lines)
		switch {
		case errors.Is(err, store.ErrConflict):
			// Closed between the read and the queue: nothing to send.
		case err != nil:
			slog.Warn("uplink: queuing the day failed", "day", key, "error", err)
			if first == nil {
				first = fmt.Errorf("day %s: %w", key, err)
			}
		case q.Queued:
			queued++
		}
	}
	return queued, first
}

// nextTick is the next 01:00 UTC after now: the day before is complete by
// then.
func nextTick(now time.Time) time.Time {
	t := now.UTC().Truncate(24 * time.Hour).Add(time.Hour)
	if !t.After(now) {
		t = t.Add(24 * time.Hour)
	}
	return t
}

// Run builds once a minute after start, so an instance that restarts sends
// what it missed, then every day at 01:00 UTC, until ctx is done.
func (u *Uplink) Run(ctx context.Context) {
	if u == nil || u.Store == nil {
		return
	}
	wait := time.Minute
	for {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		if n, err := u.Tick(ctx); err != nil {
			slog.Warn("uplink: the daily build failed", "error", err)
		} else if n > 0 {
			slog.Info("uplink: statements queued for the parent", "statements", n)
		}
		now := u.now()
		wait = nextTick(now).Sub(now)
	}
}

// DeliverDocument posts one queued statement to the parent. The parent's
// answer decides the rest:
//
//   - 200: the parent took it; the day records it.
//   - 409 period-closed: the parent takes no more usage for the day; the day
//     is closed, Notify is told the first time, and the error wraps
//     external.ErrPermanent so the outbox shows it refused and never sends
//     it again unless a Retry asks.
//   - 409 stale-revision: the parent holds a revision at or above the one
//     sent; the day takes the parent's revision and is queued again at once
//     under the next one, and the error wraps external.ErrSuperseded so the
//     outbox closes this one as superseded: not a refusal, not a failure.
//   - anything else, or no answer: an error the outbox retries.
func (u *Uplink) DeliverDocument(ctx context.Context, env external.Envelope) (string, error) {
	if env.Type != store.OutboxUsageStatement {
		return "", fmt.Errorf("the uplink delivers usage statements only, not %q documents", env.Type)
	}
	var st Statement
	if err := json.Unmarshal(env.Document, &st); err != nil {
		return "", fmt.Errorf("%w: the queued statement does not read: %v", external.ErrPermanent, err)
	}
	// The outbox keeps the document as JSONB, which reorders its keys; the
	// body is encoded again so the bytes signed are the bytes sent.
	body, err := Encode(st)
	if err != nil {
		return "", err
	}
	if _, err := Parse(body, st.InstanceID, u.now()); err != nil {
		return "", fmt.Errorf("%w: %v", external.ErrPermanent, err)
	}
	up, err := u.Store.GetUplink(ctx)
	if err != nil {
		return "", err
	}
	if up.Mode != store.LinkModePush {
		return "", fmt.Errorf("%w; the statement waits until the uplink is on", ErrOff)
	}
	if u.Keys == nil {
		return "", errors.New("no key is configured to open the link secret")
	}
	secret, err := u.Keys.Open(up.SecretEnc)
	if err != nil {
		return "", fmt.Errorf("the link secret does not open: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, up.URL+IntakePath(st.InstanceID), strings.NewReader(string(body)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(SignatureHeader, Sign(secret, body))
	resp, err := u.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("the parent did not answer: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	day := st.Date()
	ref := fmt.Sprintf("%s/%d", st.Day, st.Revision)
	if resp.StatusCode == http.StatusOK {
		if err := u.Store.UplinkAccepted(ctx, day, st.Revision); err != nil {
			return "", err
		}
		return ref, nil
	}
	var refusal Refusal
	_ = json.Unmarshal(answer, &refusal)
	if resp.StatusCode == http.StatusConflict {
		switch refusal.Code {
		case RefusalPeriodClosed:
			flipped, err := u.Store.UplinkClosed(ctx, day)
			if err != nil {
				return "", err
			}
			detail := "the parent takes no more usage for " + st.Day + ": " + refusal.Error
			if flipped && u.Notify != nil {
				u.Notify(ctx, st.Day, detail)
			}
			return "", fmt.Errorf("%w: %s", external.ErrPermanent, detail)
		case RefusalStaleRevision:
			changed, err := u.Store.UplinkStale(ctx, day, st.Revision, refusal.Current)
			if err != nil {
				return "", err
			}
			if changed {
				if _, err := u.Queue(ctx, day); err != nil {
					// The day forgot its hash: the next build queues it.
					slog.Warn("uplink: queuing the next revision failed", "day", st.Day, "error", err)
				}
			}
			return "", fmt.Errorf("%w: the parent holds revision %d of %s; the next revision is sent instead", external.ErrSuperseded, refusal.Current, st.Day)
		}
	}
	msg := refusal.Error
	if msg == "" {
		msg = strings.TrimSpace(string(answer))
		if len(msg) > 200 {
			msg = strings.ToValidUTF8(msg[:200], "")
		}
	}
	return "", fmt.Errorf("the parent answered %d: %s", resp.StatusCode, msg)
}
