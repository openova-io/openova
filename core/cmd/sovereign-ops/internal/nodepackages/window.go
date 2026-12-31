package nodepackages

import (
	"errors"
	"fmt"
	"strings"
	"time"
	_ "time/tzdata" // the image of this program has no time zone files
)

// window is the window of the Plan, told to this program a second time. The
// controller looks at it only when it takes the FIRST node of a roll; every
// later node, and a roll that comes back after a stop, would run on at any
// hour. So this program looks at it for every node.
type window struct {
	days     [7]bool
	from, to time.Duration // since midnight
	zone     *time.Location
}

// newWindow reads the four values of a Plan's spec.window: days by name (monday,
// mon, mo) or number (sunday is 0), times as HH:MM.
func newWindow(days, from, to, zone string) (window, error) {
	var w window
	for _, day := range strings.Split(strings.ToLower(days), ",") {
		found := false
		for i := range w.days {
			name := strings.ToLower(time.Weekday(i).String())
			if day == fmt.Sprint(i) || len(day) >= 2 && strings.HasPrefix(name, day) {
				w.days[i], found = true, true
			}
		}
		if !found {
			return w, fmt.Errorf("%q is no day", day)
		}
	}
	start, serr := time.Parse("15:04", from)
	end, eerr := time.Parse("15:04", to)
	if err := errors.Join(serr, eerr); err != nil {
		return w, err
	}
	w.from, w.to = sinceMidnight(start), sinceMidnight(end)
	if zone == "" {
		return w, errors.New("the window names no time zone")
	}
	var err error
	w.zone, err = time.LoadLocation(zone)
	return w, err
}

func sinceMidnight(t time.Time) time.Duration {
	return time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute + time.Duration(t.Second())*time.Second
}

// contains judges as the controller does: the day is the day of t, also in a
// window that runs past midnight.
func (w window) contains(t time.Time) bool {
	t = t.In(w.zone)
	if !w.days[t.Weekday()] {
		return false
	}
	at := sinceMidnight(t)
	if w.from <= w.to {
		return w.from <= at && at < w.to
	}
	return w.from <= at || at < w.to
}

// open tells whether t lies in the window or at most `late` after its end.
func (w window) open(t time.Time, late time.Duration) bool {
	return w.contains(t) || late > 0 && w.contains(t.Add(-late))
}
