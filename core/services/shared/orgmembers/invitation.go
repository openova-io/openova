package orgmembers

import "time"

// InvitationDays is how many days after the day it was made an invitation can
// still be accepted.
const InvitationDays = 14

// dayLayout is the form of the last day in the record: a day of UTC.
const dayLayout = time.DateOnly

// LastDay is the last day on which an invitation made now can be accepted.
func LastDay(now time.Time) string {
	return now.UTC().AddDate(0, 0, InvitationDays).Format(dayLayout)
}

// Ended reports whether an invitation with this last day can no longer be
// accepted. The last day itself still counts. A last day that cannot be read
// has passed: nobody enters by a text that nobody can explain. "" is no
// invitation but a person who is in, and never ends.
func Ended(lastDay string, now time.Time) bool {
	if lastDay == "" {
		return false
	}
	day, err := time.Parse(dayLayout, lastDay)
	return err != nil || !now.UTC().Before(day.AddDate(0, 0, 1))
}
