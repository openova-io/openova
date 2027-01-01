// Package orgapps bounds the list of applications a person sends for an
// Organization. Every route that takes such a list answers it the same way.
package orgapps

import (
	"fmt"
	"regexp"
)

// Max is how many applications one list may name. The catalog holds one entry
// for each sold Blueprint and the backing services; this repository holds about
// 100 Blueprints in all, so no honest list comes near it.
//
// The whole list travels in one event for each application and in the launch of
// a paid order. With entries of at most 63 characters it stays below 18 KiB,
// far under the broker's 1 MiB for a message and the 64 KiB a launch may have.
const Max = 256

// entryRE is an id or a slug of the catalog. An id has 36 characters; a slug
// names Kubernetes resources, whose names have at most 63.
var entryRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// NotAName is the sentence for an entry that can be no id and no slug.
const NotAName = "The list of applications holds an entry that is no application: a name has at most 63 letters, digits, dots, hyphens and underscores."

// TooMany is the sentence for a list above Max.
func TooMany() string {
	return fmt.Sprintf("At most %d applications can be chosen for one Organization.", Max)
}

// Check returns "" for a list the platform can carry, and otherwise the
// sentence that tells the person what to change. Whether the catalog holds the
// applications is not judged here.
func Check(apps []string) string {
	if len(apps) > Max {
		return TooMany()
	}
	for _, a := range apps {
		if !entryRE.MatchString(a) {
			return NotAName
		}
	}
	return ""
}
