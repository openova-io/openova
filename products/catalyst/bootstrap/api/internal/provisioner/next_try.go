// next_try.go: how an installation asks a cloud again for something the cloud
// could not give at that moment (CLD-605). The apply loop (applyDir) and the
// adapter's request for public addresses before the plan share one schedule,
// so both have the same growing pause, the same stated end and the same words
// on the page. One budget of waiting covers a whole run (WithWaitBudget,
// CLD-608): what the first step waited, the next step and the next provider
// group have no more.

package provisioner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// MaxTries is the number of times one request is sent to the cloud, the
	// first one included. With firstPause the last try is 46.5 minutes after
	// the first.
	MaxTries = 6
	// firstPause is the pause after the first refused try; each later pause is
	// twice the one before (90 s, 3, 6, 12 and 24 minutes). A cloud's capacity
	// returns within minutes, not seconds.
	firstPause = 90 * time.Second
)

// waitShare is the part of a run's remaining time that its pauses may take
// together: a third, so that the tries and the rest of the installation keep
// the other two. Of a first run's 180 minutes the whole schedule (46.5 minutes)
// fits; a second try of 30 minutes waits for at most 10.
const waitShare = 3

// waitBudget is the waiting that one run may still do, over all its steps and
// provider groups (CLD-608).
type waitBudget struct {
	mu   sync.Mutex
	left time.Duration
}

type waitBudgetKey struct{}

// WithWaitBudget returns ctx with the one budget that every NextTry under it
// draws from: waitShare of the time ctx has left at now, and never more than the
// whole schedule. A ctx that has a budget is returned as it is.
func WithWaitBudget(ctx context.Context, now time.Time) context.Context {
	if _, ok := ctx.Value(waitBudgetKey{}).(*waitBudget); ok {
		return ctx
	}
	b := &waitBudget{left: schedule()}
	if end, ok := ctx.Deadline(); ok {
		b.left = max(0, min(b.left, end.Sub(now)/waitShare))
	}
	return context.WithValue(ctx, waitBudgetKey{}, b)
}

// schedule is the sum of the pauses of one request that never succeeds.
func schedule() time.Duration {
	var sum time.Duration
	for tried := 1; tried < MaxTries; tried++ {
		sum += firstPause << (tried - 1)
	}
	return sum
}

// pauseWithin is the pause after the refused try number tried when left may
// still be waited: the schedule's, or what is left when that is less. Less than
// firstPause is no pause, since a cloud's capacity does not return so soon.
func pauseWithin(tried int, left time.Duration) (time.Duration, bool) {
	if tried < 1 || tried >= MaxTries || left < firstPause {
		return 0, false
	}
	return min(firstPause<<(tried-1), left), true
}

// NextTry returns the pause before the try that follows the refused try number
// tried (1 is the first), and takes it from ctx's wait budget. It returns false
// when no try follows: MaxTries is reached, the budget is spent, ctx has ended,
// or ctx would end before the next try. Call it only for a refusal that is
// waited for.
func NextTry(ctx context.Context, tried int, now time.Time) (time.Duration, bool) {
	if ctx.Err() != nil {
		return 0, false
	}
	b, _ := ctx.Value(waitBudgetKey{}).(*waitBudget)
	if b == nil {
		b = &waitBudget{left: schedule()}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	pause, ok := pauseWithin(tried, b.left)
	if !ok {
		return 0, false
	}
	if end, bound := ctx.Deadline(); bound && !now.Add(pause).Before(end) {
		return 0, false
	}
	b.left -= pause
	return pause, true
}

// NextTryNotice is the line the page shows during a pause that NextTry(ctx,
// tried, now) returned: why the step waits, what the cloud answered ("" when it
// gave no text), when the next try is and when the waiting ends.
func NextTryNotice(ctx context.Context, reason, answer string, tried int, now time.Time, pause time.Duration) string {
	if answer != "" {
		reason += ". The cloud answered: " + answer
	}
	tries, end, left := tried+1, pause, schedule()
	if b, _ := ctx.Value(waitBudgetKey{}).(*waitBudget); b != nil {
		b.mu.Lock()
		left = b.left
		b.mu.Unlock()
	}
	for {
		next, ok := pauseWithin(tries, left)
		if !ok {
			break
		}
		tries, end, left = tries+1, end+next, left-next
	}
	const clock = "15:04:05 UTC"
	return fmt.Sprintf("%s. Try %d of %d; the next try is at %s (in %s); the last one is at %s, later only by the time the tries themselves take",
		reason, tried, tries, now.Add(pause).UTC().Format(clock), pause, now.Add(end).UTC().Format(clock))
}

// projectNames are the values of req that name a project at a cloud: each
// credential whose key says so (project_id, <cloud>_project_id), of the request
// and of every provider group. A value under six characters is left out: as a
// part of other words it would cut a text to pieces, and it names nothing.
func (p *Provisioner) projectNames(req Request) []string {
	var names []string
	add := func(creds map[string]string) {
		for key, value := range creds {
			value = strings.TrimSpace(value)
			if (key == "project_id" || strings.HasSuffix(key, "_project_id")) && len(value) >= 6 && !slices.Contains(names, value) {
				names = append(names, value)
			}
		}
	}
	add(req.Credentials)
	if groups := ProviderGroups(&req); len(groups) > 1 {
		if subs, err := p.groupRequests(req, groups); err == nil {
			for _, sub := range subs {
				add(sub.Credentials)
			}
		}
	}
	slices.SortFunc(names, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
	return names
}

// withoutNames returns text with each of names cut out.
func withoutNames(names []string, text string) string {
	for _, name := range names {
		text = strings.ReplaceAll(text, name, "[project]")
	}
	return text
}

// withoutProjectNames is err with names cut out of its text and out of the
// status of each provider group it carries; errors.As and errors.Is still reach
// what err wraps.
func withoutProjectNames(names []string, err error) error {
	if err == nil {
		return nil
	}
	if partial := (*PartialRegionMaterialisationError)(nil); errors.As(err, &partial) && partial.Result != nil {
		for i := range partial.Result.Groups {
			partial.Result.Groups[i].Error = withoutNames(names, partial.Result.Groups[i].Error)
		}
	}
	if text := withoutNames(names, err.Error()); text != err.Error() {
		return &scrubbedError{text: text, err: err}
	}
	return err
}

// Pause waits for d, or returns ctx's error as soon as ctx ends.
func Pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// cloudAnswerMax bounds the answer in a notice; the whole text stands in the
// log lines of the command itself.
const cloudAnswerMax = 400

// cloudAnswer returns the texts of the "Error:" lines of a failed tofu command,
// each once, or "" when it has none.
func cloudAnswer(stderr string) string {
	var texts []string
	for _, line := range strings.Split(stderr, "\n") {
		if _, text, ok := strings.Cut(line, "Error: "); ok {
			if text = strings.TrimSpace(text); text != "" && !slices.Contains(texts, text) {
				texts = append(texts, text)
			}
		}
	}
	answer := []rune(strings.Join(texts, "; "))
	if len(answer) > cloudAnswerMax {
		return string(answer[:cloudAnswerMax]) + "..."
	}
	return string(answer)
}
