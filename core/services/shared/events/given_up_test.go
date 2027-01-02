package events

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/nats-io/nats.go/jetstream"
)

// A spare delivery ends with a line and never reaches the handler, but for an
// event whose last delivery this process finished late: it has its line, or needs
// none. A delivery the handler may have is left alone.
func TestGivenUp_ASpareDeliveryLeavesTheLineThatIsOwed(t *testing.T) {
	was := slog.Default()
	t.Cleanup(func() { slog.SetDefault(was) })
	for name, c := range map[string]struct {
		delivery uint64
		max      int
		late     bool
		taken    bool
		lines    int
	}{
		"the first":                    {1, 3, false, false, 0},
		"the last":                     {3, 3, false, false, 0},
		"a spare one":                  {4, 3, false, true, 1},
		"the last spare one":           {3 + spareDeliveries, 3, false, true, 1},
		"a spare one of a slow finish": {4, 3, true, true, 0},
		"no ceiling":                   {9, 0, false, false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
			answered, late := "", map[uint64]bool{}
			if c.late {
				late[17] = true
			}
			md := &jetstream.MsgMetadata{NumDelivered: c.delivery, Sequence: jetstream.SequencePair{Stream: 17}}
			if got := givenUp(deliveredMsg{fakeMsg{md: md}, &answered}, "provisioning", "catalyst.tenant.deleted", c.max, late); got != c.taken {
				t.Errorf("taken %v, want %v", got, c.taken)
			}
			if want := map[bool]string{true: "term"}[c.taken]; answered != want {
				t.Errorf("answered %q, want %q", answered, want)
			}
			if len(late) != 0 {
				t.Error("the finished delivery is remembered for ever")
			}
			if n := strings.Count(log.String(), `"level":"ERROR"`); n != c.lines || n == 1 && (!strings.Contains(log.String(), "evt-9") || !strings.Contains(log.String(), "org-a")) {
				t.Errorf("%d lines, want %d that names the event: %s", n, c.lines, log.String())
			}
		})
	}
}
