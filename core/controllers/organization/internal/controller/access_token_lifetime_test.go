package controller

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
)

// How long a token that an application already holds still counts after a person
// left the list: the realm's setting and the sentence an administrator reads
// (docs/RUNBOOKS.md 2.13) are one number.
func TestTheLifetimeOfATokenIsTheDocumentedOne(t *testing.T) {
	t.Parallel()
	book, err := os.ReadFile(filepath.FromSlash("../../../../../docs/RUNBOOKS.md"))
	if err != nil {
		t.Fatal(err)
	}
	said := regexp.MustCompile(`It ends by itself, at the latest after (\d+) minutes\.`).FindAllSubmatch(book, -1)
	if len(said) != 1 {
		t.Fatalf("the runbook says %d times how long a token counts, want once", len(said))
	}
	minutes, _ := strconv.Atoi(string(said[0][1]))
	if got := realmSettings(OrganizationRealm{Slug: "bank"})["accessTokenLifespan"]; got != minutes*60 {
		t.Errorf("a token counts %v seconds, the runbook says %d minutes", got, minutes)
	}
}
