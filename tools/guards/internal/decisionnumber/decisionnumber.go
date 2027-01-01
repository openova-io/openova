// Package decisionnumber knows how a text cites a decision of the architect by its number
// in the architect's own record. The guard cmd/no-decision-numbers holds such a mention out
// of the tree, and cmd/plan-issue out of a row before it commits it.
package decisionnumber

import "regexp"

// Mention is the word ruling with the number of a decision after it.
var Mention = regexp.MustCompile(`(?i)\brulings?\s*(?:#\s*)?[0-9][0-9-]*`)
