package store

import (
	"testing"
	"time"

	"github.com/openova-io/openova/products/ops-records/internal/ids"
)

func newChangeLink(org, incidentID string) ChangeLink {
	return ChangeLink{ID: 9, Organization: org, IncidentID: incidentID, ChangeID: ids.New(),
		PullRequestURL: "https://gitea.t01.omani.works/acme/acme-intent/pulls/4", State: ChangeOpen,
		ProposedBy: "fixer", At: at(3).In(zone).Add(1500 * time.Nanosecond)}
}

// testChangeLinks: a change link is numbered by the store, kept in normal form, listed per
// incident in the order added, unique by change identifier across Organizations, bound to an
// incident of its own Organization, and refused whole when it breaks a rule.
func testChangeLinks(t *testing.T, s Store) {
	inc, other, beta := newIncident("acme", 0), newIncident("acme", 1), newIncident("beta", 2)
	write(t, s, func(tx Tx) error {
		ok(t, "incident", tx.InsertIncident(ctx, inc))
		ok(t, "other incident", tx.InsertIncident(ctx, other))
		return tx.InsertIncident(ctx, beta)
	})

	first, second, elsewhere := newChangeLink("acme", inc.ID), newChangeLink("acme", inc.ID), newChangeLink("acme", other.ID)
	second.State, second.PullRequestURL = ChangeMerged, "https://gitea.t01.omani.works/acme/acme-intent/pulls/5"
	var nums []int64
	for _, c := range []ChangeLink{first, elsewhere, second} {
		write(t, s, func(tx Tx) error {
			n, err := tx.AddChangeLink(ctx, c)
			nums = append(nums, n)
			return err
		})
	}
	if nums[0] < 1 || nums[1] <= nums[0] || nums[2] <= nums[1] {
		t.Fatalf("numbers given %v do not rise from 1", nums)
	}

	got, err := s.ListChangeLinks(ctx, "acme", inc.ID)
	ok(t, "list", err)
	wantFirst, wantSecond := first, second
	wantFirst.ID, wantSecond.ID = nums[0], nums[2]
	wantFirst.At = at(3).UTC().Add(time.Microsecond)
	wantSecond.At = wantFirst.At
	same(t, "links of the incident", got, []ChangeLink{wantFirst, wantSecond})

	all, err := s.ListChangeLinks(ctx, "", inc.ID)
	ok(t, "list for every Organization", err)
	same(t, "links read with no Organization", all, got)

	_, err = s.ListChangeLinks(ctx, "beta", inc.ID)
	is(t, "list from another Organization", err, ErrNotFound)
	_, err = s.ListChangeLinks(ctx, "acme", ids.NewIncident())
	is(t, "list of an unknown incident", err, ErrNotFound)
	none, err := s.ListChangeLinks(ctx, "beta", beta.ID)
	ok(t, "list of an incident with no link", err)
	if len(none) != 0 {
		t.Fatalf("an incident with no link lists %v", none)
	}

	dup := newChangeLink("beta", beta.ID)
	dup.ChangeID = first.ChangeID
	is(t, "a change identifier that exists, in another Organization",
		tryWrite(s, func(tx Tx) error { _, err := tx.AddChangeLink(ctx, dup); return err }), ErrConflict)
	cross := newChangeLink("beta", inc.ID)
	is(t, "a link to another Organization's incident",
		tryWrite(s, func(tx Tx) error { _, err := tx.AddChangeLink(ctx, cross); return err }), ErrNotFound)

	for name, change := range map[string]func(*ChangeLink){
		"no organization":       func(c *ChangeLink) { c.Organization = "" },
		"incident id no prefix": func(c *ChangeLink) { c.IncidentID = ids.New() },
		"change id not a ULID":  func(c *ChangeLink) { c.ChangeID = "change-1" },
		"url not a pull":        func(c *ChangeLink) { c.PullRequestURL = "https://gitea.t01.omani.works/acme/acme-intent/issues/4" },
		"url not https":         func(c *ChangeLink) { c.PullRequestURL = "http://gitea.t01.omani.works/acme/acme-intent/pulls/4" },
		"url pull zero":         func(c *ChangeLink) { c.PullRequestURL = "https://gitea.t01.omani.works/acme/acme-intent/pulls/0" },
		"unknown state":         func(c *ChangeLink) { c.State = "approved" },
		"no proposer":           func(c *ChangeLink) { c.ProposedBy = "" },
		"no time":               func(c *ChangeLink) { c.At = time.Time{} },
	} {
		c := newChangeLink("acme", other.ID)
		change(&c)
		is(t, name, tryWrite(s, func(tx Tx) error { _, err := tx.AddChangeLink(ctx, c); return err }), ErrInvalid)
	}
	kept, err := s.ListChangeLinks(ctx, "acme", other.ID)
	ok(t, "list after refusals", err)
	if len(kept) != 1 || kept[0].ChangeID != elsewhere.ChangeID {
		t.Fatalf("refused links were written: %v", kept)
	}
}
