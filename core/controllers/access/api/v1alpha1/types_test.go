package v1alpha1_test

import (
	"testing"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// TestWebTargetOffersNoAccountAndCopies proves a target of kind web (ACC-211)
// offers no account, so a grant on it names none, and that a copy of it shares
// no allowed host with the original, so a reconcile that edits a copy leaves
// the cached target as the API server holds it.
func TestWebTargetOffersNoAccountAndCopies(t *testing.T) {
	in := &accessv1.AccessTarget{Spec: accessv1.AccessTargetSpec{Kind: accessv1.KindWeb,
		Web: &accessv1.WebTarget{URL: "https://app.example.com/", AllowedHosts: []string{"app.example.com", "login.example.com"}}}}
	if !in.OffersAccount("") {
		t.Error("a target of kind web refuses a grant that names no account")
	}
	if in.OffersAccount("admin") {
		t.Error("a target of kind web offers the account admin")
	}
	out := in.DeepCopy()
	out.Spec.Web.URL = "https://login.example.com/"
	out.Spec.Web.AllowedHosts[0] = "other.example.com"
	if w := in.Spec.Web; w.URL != "https://app.example.com/" || w.AllowedHosts[0] != "app.example.com" {
		t.Errorf("the copy shares its web block with the original: %+v", w)
	}
}

// TestDatabaseToolDefaultsAndCopies proves a target of kind database names
// psql as its tool when it names none (ACC-213), the desktop when it names it,
// and that a copy shares no tool with the original.
func TestDatabaseToolDefaultsAndCopies(t *testing.T) {
	in := &accessv1.AccessTarget{Spec: accessv1.AccessTargetSpec{Kind: accessv1.KindDatabase,
		Database: &accessv1.DatabaseTarget{Cluster: "pg", Database: "app", Modes: []string{"ro"}}}}
	if got := in.Spec.Database.Tool(); got != accessv1.ToolPsql {
		t.Errorf("the tool of a target that names none = %q, want psql", got)
	}
	in.Spec.Database.Tools = []string{accessv1.ToolDesktop}
	if got := in.Spec.Database.Tool(); got != accessv1.ToolDesktop {
		t.Errorf("the tool of a target that names desktop = %q", got)
	}
	out := in.DeepCopy()
	out.Spec.Database.Tools[0] = accessv1.ToolPsql
	if got := in.Spec.Database.Tool(); got != accessv1.ToolDesktop {
		t.Errorf("the copy shares its tools with the original: %q", got)
	}
}
