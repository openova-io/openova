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
