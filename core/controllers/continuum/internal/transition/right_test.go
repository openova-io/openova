package transition

import (
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// Every commit after which a region may confirm without the other one needs the
// right, a loss move that of every database of the group; no other commit does.
func TestRight_WhatNeedsIt(t *testing.T) {
	regions := []string{"a", "b"}
	pg := Member{Name: "dr-pg", Namespace: "acme", App: "pg", Stateful: true, Regions: regions}
	docs := Member{Name: "dr-docs", Namespace: "acme", App: "docs", Stateful: true, Regions: regions}
	web := Member{Name: "dr-web", Namespace: "acme", App: "web", Regions: regions}
	g := Group{Members: []Member{pg, docs, web}}
	v := View{Files: map[string]map[string]FileView{}}
	for _, m := range g.Members {
		v.Files[m.Key()] = map[string]FileView{
			"a": {Exists: true, Fields: regionfile.TransitionFields{Primary: "a", PeerStandby: true}},
			"b": {Exists: true, Fields: regionfile.TransitionFields{Primary: "a"}},
		}
	}
	commit := func(m Member, r, primary, token string, waits bool) *Commit {
		return &Commit{Member: m.Key(), Region: r, Fields: regionfile.TransitionFields{Primary: primary, PromotionToken: token, PeerStandby: waits}}
	}
	loss := &Record{ID: "a-to-b-1", From: "a", To: "b", LossMode: true}
	both := []RightNeed{{Member: pg, Region: "b", Promotes: true}, {Member: docs, Region: "b", Promotes: true}}
	for _, tc := range []struct {
		name   string
		stored *Record
		res    Result
		want   []RightNeed
	}{
		{"nothing is written", nil, Result{}, nil},
		{"the wait ends", nil, Result{Commit: commit(pg, "a", "a", "", false)}, []RightNeed{{Member: pg, Region: "a"}}},
		{"the wait stays", nil, Result{Commit: commit(pg, "a", "a", "", true)}, nil},
		{"the writer is demoted", nil, Result{Commit: commit(pg, "a", "b", "", false)}, []RightNeed{{Member: pg, Region: "a"}}},
		{"a promotion with the token", nil, Result{Commit: commit(pg, "b", "b", "tok", true)}, []RightNeed{{Member: pg, Region: "b", Promotes: true, Token: true}}},
		{"a promotion without a token", nil, Result{Commit: commit(pg, "b", "b", "", false)}, []RightNeed{{Member: pg, Region: "b", Promotes: true}}},
		{"an application without data", nil, Result{Commit: commit(web, "b", "b", "", false)}, nil},
		{"a loss move begins", nil, Result{Record: loss}, both},
		{"another loss move begins", &Record{ID: "a-to-b-0", LossMode: true}, Result{Record: loss}, both},
		{"a loss move goes on", loss, Result{Record: loss}, nil},
		{"the lost writer's file in a loss move", loss, Result{Record: loss, Commit: commit(pg, "a", "b", "", false)}, []RightNeed{{Member: pg, Region: "b", Promotes: true}}},
	} {
		if got := RightNeeds(g, tc.stored, v, tc.res); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: needs %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestRight_WhoMayTakeIt(t *testing.T) {
	for _, tc := range []struct {
		need  RightNeed
		holds string
		why   string // "" = it may
	}{
		{RightNeed{Region: "a"}, "", ""},
		{RightNeed{Region: "a"}, "a+b", ""},
		{RightNeed{Region: "a"}, "a", ""},
		{RightNeed{Region: "a"}, "b", "goes on waiting"},
		{RightNeed{Region: "b", Promotes: true}, "", "never recorded"},
		{RightNeed{Region: "b", Promotes: true}, "a+b", ""},
		{RightNeed{Region: "b", Promotes: true}, "a", "a may have confirmed writes that b does not have"},
		{RightNeed{Region: "b", Promotes: true, Token: true}, "a", ""},
		{RightNeed{Region: "b", Promotes: true}, "a+bb", "a+bb may have confirmed writes"},
	} {
		if why := tc.need.Refused(tc.holds); (why == "") != (tc.why == "") || !strings.Contains(why, tc.why) {
			t.Errorf("%+v while the register says %q: %q, want %q", tc.need, tc.holds, why, tc.why)
		}
	}
}

// The files follow the register, but not against a primary that is seen not to
// run, and not against a person who named the survivor.
func TestRight_TheFilesFollowIt(t *testing.T) {
	w, _, key := standbyWorld(t, "a", "a", "b")
	m := Member{Name: "dr-pg", Namespace: "acme", App: "pg", Stateful: true, Regions: []string{"a", "b"}}
	if cm := Adopt(m, w.view(), "b", "a"); cm != nil {
		t.Errorf("b does not run as the writer: %+v", cm)
	}
	w.down["b"] = w.now
	cm := Adopt(m, w.view(), "b", "a")
	if cm == nil || cm.Region != "b" || cm.Fields.Primary != "b" {
		t.Errorf("b cannot be asked: %+v, want its file to name b", cm)
	}
	for _, holds := range []string{"", "a", "a+b"} {
		if cm := Adopt(m, w.view(), holds, "a"); cm != nil {
			t.Errorf("the register says %q: %+v", holds, cm)
		}
	}
	w.asks(key, "a", false)
	if cm := Adopt(m, w.view(), "b", "a"); cm != nil {
		t.Errorf("a person gave b up: %+v", cm)
	}
}
