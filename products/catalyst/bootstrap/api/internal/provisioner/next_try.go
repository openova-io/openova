// next_try.go: how an installation asks a cloud again for something the cloud
// could not give at that moment (CLD-605). The apply loop (applyDir) and the
// adapter's request for public addresses before the plan share one schedule,
// so both have the same growing pause, the same stated end and the same words
// on the page.

package provisioner

import (
	"context"
	"fmt"
	"slices"
	"strings"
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

// NextTry returns the pause before the try that follows the refused try number
// tried (1 is the first). It returns false when no try follows: MaxTries is
// reached, ctx has ended, or ctx would end before the next try.
func NextTry(ctx context.Context, tried int, now time.Time) (time.Duration, bool) {
	if tried < 1 || tried >= MaxTries || ctx.Err() != nil {
		return 0, false
	}
	pause := firstPause << (tried - 1)
	if end, ok := ctx.Deadline(); ok && !now.Add(pause).Before(end) {
		return 0, false
	}
	return pause, true
}

// NextTryNotice is the line the page shows during a pause: why the step waits,
// what the cloud answered ("" when it gave no text) and when the next try is.
func NextTryNotice(reason, answer string, tried int, now time.Time, pause time.Duration) string {
	if answer != "" {
		reason += ". The cloud answered: " + answer
	}
	return fmt.Sprintf("%s. Try %d of %d; the next try is at %s (in %s)",
		reason, tried, MaxTries, now.Add(pause).UTC().Format("15:04:05 UTC"), pause)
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
