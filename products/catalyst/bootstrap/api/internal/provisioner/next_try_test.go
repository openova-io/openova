package provisioner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

func init() {
	providers.RegisterProvider("addressless", addresslessDouble{portDouble{name: "addressless"}})
}

// addresslessDouble calls a refused address retryable, and nothing else.
type addresslessDouble struct{ portDouble }

func (addresslessDouble) ClassifyApplyError(stderr string) providers.ApplyErrorClass {
	if strings.Contains(stderr, "conflict in the request") {
		return providers.ApplyErrorClass{Retryable: true, Reason: "no address free"}
	}
	return providers.ApplyErrorClass{}
}

func TestNextTry_GrowsUpToItsEnd(t *testing.T) {
	now := time.Now()
	var got []time.Duration
	tried := 1
	for ; ; tried++ {
		pause, again := NextTry(context.Background(), tried, now)
		if !again {
			break
		}
		got = append(got, pause)
	}
	want := []time.Duration{90 * time.Second, 3 * time.Minute, 6 * time.Minute, 12 * time.Minute, 24 * time.Minute}
	if !reflect.DeepEqual(got, want) || tried != MaxTries {
		t.Errorf("pauses %v, the end after try %d; want %v and %d", got, tried, want, MaxTries)
	}
	short, cancel := context.WithDeadline(context.Background(), now.Add(5*time.Minute))
	if _, again := NextTry(short, 2, now); !again {
		t.Error("no try 3 although it starts before the deadline")
	}
	if _, again := NextTry(short, 3, now); again {
		t.Error("a try 4 that would start after the deadline")
	}
	cancel()
	if _, again := NextTry(short, 1, now); again {
		t.Error("a next try after the context ended")
	}
	if err := Pause(short, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("Pause after the context ended = %v; want its error", err)
	}
}

func TestCloudAnswer_NamesEachErrorOnce(t *testing.T) {
	stderr := "exit status 1 | stderr: \nError: error allocating EIP: conflict\n\n  with a,\n│ Error: error allocating EIP: conflict\n│ Error: other\n"
	if got, want := cloudAnswer(stderr), "error allocating EIP: conflict; other"; got != want {
		t.Errorf("cloudAnswer = %q; want %q", got, want)
	}
	if got := cloudAnswer("exit status 1"); got != "" {
		t.Errorf("cloudAnswer without an error line = %q; want none", got)
	}
}

// addressCloud stands in for a cloud behind `tofu apply`: an apply asks for
// each of four addresses that the state does not hold yet. The cloud refuses
// the fourth refusals times, with answer.
type addressCloud struct {
	refusals int
	answer   string
	state    map[string]bool
	asked    []string
}

func (c *addressCloud) run(_ string, args []string) error {
	if args[0] != "apply" {
		return nil
	}
	for _, a := range []string{"cp-a", "nat-a", "cp-b", "nat-b"} {
		if c.state[a] {
			continue
		}
		c.asked = append(c.asked, a)
		if a == "nat-b" && c.refusals > 0 {
			c.refusals--
			return errors.New("exit status 1 | stderr: \nError: " + c.answer + "\n")
		}
		c.state[a] = true
	}
	return nil
}

// applyOn runs applyDir on the stand-in and returns the pauses, the lines of
// the page and the tofu commands.
func applyOn(t *testing.T, c *addressCloud) (pauses []time.Duration, lines, commands []string, err error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, tfvarsFile), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.state = map[string]bool{}
	runner := &recordingRunner{fail: c.run}
	p := &Provisioner{tofu: runner, pause: func(_ context.Context, d time.Duration) error {
		pauses = append(pauses, d)
		return nil
	}}
	_, _, err = p.applyDir(context.Background(), Request{Provider: "addressless"}, dir, dir, nil, nil, nil, func(phase, level, msg string) {
		if phase == "tofu-apply" && level == "warn" {
			lines = append(lines, msg)
		}
	})
	for _, cmd := range runner.recorded() {
		commands = append(commands, cmd.args[0])
	}
	return pauses, lines, commands, err
}

const conflictAnswer = "error allocating EIP: The request could not be processed due to a conflict in the request"

// CLD-605: the cloud refuses the fourth address three times and then gives it;
// the installation goes on with the first three, and each wait names the
// cloud's answer and the time of the next try.
func TestApplyDir_WaitsForTheFourthAddressAndKeepsTheFirstThree(t *testing.T) {
	c := &addressCloud{refusals: 3, answer: conflictAnswer}
	pauses, lines, commands, err := applyOn(t, c)
	if err != nil {
		t.Fatalf("applyDir: %v", err)
	}
	if want := []string{"cp-a", "nat-a", "cp-b", "nat-b", "nat-b", "nat-b", "nat-b"}; !reflect.DeepEqual(c.asked, want) {
		t.Errorf("asked for %q; want %q", c.asked, want)
	}
	if want := []string{"init", "plan", "apply", "plan", "apply", "plan", "apply", "plan", "apply", "output"}; !slices.Equal(commands, want) {
		t.Errorf("commands %q; want %q", commands, want)
	}
	if want := []time.Duration{90 * time.Second, 3 * time.Minute, 6 * time.Minute}; !reflect.DeepEqual(pauses, want) {
		t.Errorf("pauses %v; want %v", pauses, want)
	}
	if len(lines) != 3 {
		t.Fatalf("lines %q; want one for each wait", lines)
	}
	for _, l := range lines {
		if !strings.Contains(l, "The cloud answered: "+conflictAnswer) || !strings.Contains(l, "the next try is at ") {
			t.Errorf("line %q does not name the cloud's answer and the next try", l)
		}
	}
}

func TestApplyDir_AnAddressThatNeverComesEndsWithTheCloudsWords(t *testing.T) {
	pauses, _, _, err := applyOn(t, &addressCloud{refusals: 100, answer: conflictAnswer})
	if err == nil || !strings.Contains(err.Error(), conflictAnswer) || len(pauses) != MaxTries-1 {
		t.Fatalf("error %v after %d pauses; want the cloud's words after %d", err, len(pauses), MaxTries-1)
	}
}

func TestApplyDir_AnotherRefusalIsNotWaitedFor(t *testing.T) {
	pauses, _, _, err := applyOn(t, &addressCloud{refusals: 1, answer: "error allocating EIP: forbidden"})
	if err == nil || len(pauses) != 0 {
		t.Fatalf("error %v after %d pauses; want an error at once", err, len(pauses))
	}
}
