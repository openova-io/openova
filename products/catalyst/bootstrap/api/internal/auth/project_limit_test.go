package auth

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestProjectLimitOfAClaim: a token without the claim is limited to nothing;
// a claim that is there is a limit whatever it holds, and only a name of the
// one spelling is valid. No value of the claim makes the claims unreadable.
func TestProjectLimitOfAClaim(t *testing.T) {
	for _, c := range []struct {
		body       string
		set, valid bool
	}{
		{`{}`, false, false},
		{`{"project": "shop"}`, true, true},
		{`{"project": "a"}`, true, true},
		{`{"project": "` + strings.Repeat("a", 63) + `"}`, true, true},
		{`{"project": "` + strings.Repeat("a", 64) + `"}`, true, false},
		{`{"project": ""}`, true, false},
		{`{"project": null}`, true, false},
		{`{"project": 1}`, true, false},
		{`{"project": ["shop"]}`, true, false},
		{`{"project": {"name": "shop"}}`, true, false},
		{`{"project": "Shop"}`, true, false},
		{`{"project": "shop\n"}`, true, false},
		{`{"project": " shop"}`, true, false},
		{`{"project": "-shop"}`, true, false},
		{`{"project": "shop."}`, true, false},
		{`{"project": "shоp"}`, true, false}, // a Cyrillic o
		{`{"project": "ｓhop"}`, true, false}, // a full-width s
		{`{"project": "sho\u0301p"}`, true, false},
		{`{"project": "ſhop"}`, true, false}, // a long s, which folds to s
	} {
		var claims Claims
		if err := json.Unmarshal([]byte(c.body), &claims); err != nil {
			t.Errorf("%s: %v", c.body, err)
			continue
		}
		if claims.Project.Set != c.set || claims.Project.Valid() != c.valid {
			t.Errorf("%s: set=%v valid=%v, want %v %v", c.body, claims.Project.Set, claims.Project.Valid(), c.set, c.valid)
		}
	}
}

// TestProjectLimitIsWrittenBack: claims written out and read again keep the
// limit; claims without one gain none.
func TestProjectLimitIsWrittenBack(t *testing.T) {
	for _, limit := range []ProjectLimit{{}, {Set: true, Name: "shop"}, {Set: true}} {
		b, err := json.Marshal(Claims{Sub: "agent:acme/agenity", Project: limit})
		if err != nil {
			t.Fatal(err)
		}
		var back Claims
		if err := json.Unmarshal(b, &back); err != nil || back.Project != limit {
			t.Errorf("%+v is read back as %+v, %v", limit, back.Project, err)
		}
	}
}
