package store

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// LastReading is what the last wipe of a deployment read in its clouds after the
// destroy. The record holds it while it stands, and it stays with what is kept
// of the record when a wipe closes that (KeepDeleted).
type LastReading struct {
	At string `json:"at"`
	// Clouds: per cloud, the kinds of objects that were read and those that were not.
	Clouds []string `json:"clouds,omitempty"`
	// Left: what stood, by kind. What an earlier reading found stays here until
	// a reading of every kind finds it gone.
	Left map[string][]string `json:"left,omitempty"`
}

// Names reports whether the reading found something of the deployment.
func (l *LastReading) Names() bool { return l != nil && len(l.Left) > 0 }

// Kinds lists the kinds of Left with their number: "networks: 1, servers: 2".
func (l *LastReading) Kinds() string {
	var out []string
	for _, kind := range slices.Sorted(maps.Keys(l.Left)) {
		out = append(out, fmt.Sprintf("%s: %d", kind, len(l.Left[kind])))
	}
	return strings.Join(out, ", ")
}
