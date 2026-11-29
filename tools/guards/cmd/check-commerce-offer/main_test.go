package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// tree builds a repository with the schema and the default offer of this checkout,
// each changed by edit (old, new; replaced once, which must happen).
func tree(t *testing.T, schemaEdit, offerEdit []string) string {
	t.Helper()
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatal(err)
	}
	repo, dir := strings.TrimSpace(string(out)), t.TempDir()
	for _, f := range []struct {
		rel  string
		edit []string
	}{{SchemaPath, schemaEdit}, {DefaultPath, offerEdit}} {
		b, err := fs.ReadFile(os.DirFS(repo), f.rel)
		if err != nil {
			t.Fatal(err)
		}
		if f.edit != nil {
			if !bytes.Contains(b, []byte(f.edit[0])) {
				t.Fatalf("%s holds no %q", f.rel, f.edit[0])
			}
			b = bytes.Replace(b, []byte(f.edit[0]), []byte(f.edit[1]), 1)
		}
		p := filepath.Join(dir, f.rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestTheDefaultOfferHolds(t *testing.T) {
	var out, errs bytes.Buffer
	if code := run([]string{"-root", tree(t, nil, nil)}, &out, &errs); code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out.String(), errs.String())
	}
}

func TestEachRuleCanFail(t *testing.T) {
	cases := []struct {
		name  string
		edit  []string
		wants []string
	}{
		{"a changed price under the old hash", []string{`"2.490"`, `"2.480"`}, []string{`$.content_hash: "sha256:`}},
		{"const", []string{`"openova.io/commerce-offer/v1"`, `"openova.io/commerce-offer/v2"`}, []string{"$.schema: is not openova.io/commerce-offer/v1"}},
		{"type", []string{`"version": 0`, `"version": "0"`}, []string{"$.version: is not of type integer"}},
		{"integer", []string{`"currency_decimals": 3`, `"currency_decimals": 3.5`}, []string{"$.currency_decimals: is not of type integer"}},
		{"minimum", []string{`"annual_months_free": 0`, `"annual_months_free": -1`}, []string{"$.packages[0].annual_months_free: -1 is below 0"}},
		{"maximum", []string{`"currency_decimals": 3`, `"currency_decimals": 5`}, []string{"$.currency_decimals: 5 is above 4"}},
		{"required", []string{`"tagline": "For a growing business", `, ``}, []string{"$.packages[1]: tagline is required"}},
		{"additionalProperties false", []string{`"recommended": true,`, `"recommended": true, "discount": "1",`}, []string{"$.packages[1]: discount is not a property of this object"}},
		{"additionalProperties schema", []string{`"plan.l": {"state": "included"`, `"plan.l": {"state": "gifted"`}, []string{`$.features[0].cells.plan.l.state: gifted is not one of`}},
		{"pattern through $ref", []string{`"price_month": "5.000"}}`, `"price_month": "5,000"}}`}, []string{`$.features[0].cells.plan.s.next_level_addon.price_month: "5,000" does not match`}},
		{"pattern", []string{`"sku": "plan.xl"`, `"sku": "xl"`}, []string{`$.packages[3].sku: "xl" does not match`}},
		{"format date-time", []string{`"2026-11-12T00:00:00Z"`, `"yesterday"`}, []string{`$.published_at: "yesterday" is not a date-time`}},
		{"format date", []string{`"prices_as_of": "2026-11-12"`, `"prices_as_of": "2026-13-12"`}, []string{`$.prices_as_of: "2026-13-12" is not a date`}},
		{"maxLength", []string{`"seller": ""`, `"seller": "` + strings.Repeat("s", 254) + `"`}, []string{"$.seller: is longer than 253"}},
		{"minLength", []string{`"name": "XL"`, `"name": ""`}, []string{"$.packages[3].name: is shorter than 1"}},
		{"minItems", []string{`"packages": [`, `"packages": [], "unused": [`}, []string{"$.packages: has 0 items, fewer than 1", "$: unused is not a property"}},
		{"items", []string{`"levels": ["single region", "active-passive"]`, `"levels": ["single region", 2]`}, []string{"$.features[0].levels[1]: is not of type string"}},
	}
	for _, c := range cases {
		findings, err := Check(tree(t, nil, c.edit))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		all := strings.Join(findings, "\n")
		for _, w := range c.wants {
			if !strings.Contains(all, DefaultPath+": "+w) {
				t.Errorf("%s: no finding %q in\n%s", c.name, w, all)
			}
		}
	}
	var out, errs bytes.Buffer
	if code := run([]string{"-root", tree(t, nil, []string{`"version": 0`, `"version": -1`})}, &out, &errs); code != 1 || !strings.Contains(out.String(), "FAIL") {
		t.Errorf("a finding: exit %d, want 1\n%s", code, out.String())
	}
}

func TestWhatCannotBeReadStops(t *testing.T) {
	for name, dir := range map[string]string{
		"a keyword not implemented":    tree(t, []string{`"minItems": 1,`, `"minItems": 1, "uniqueItems": true,`}, nil),
		"a $ref that does not resolve": tree(t, []string{`"$ref": "#/$defs/money", "description": "List price per month."`, `"$ref": "#/$defs/price"`}, nil),
		"a document that is not JSON":  tree(t, nil, []string{`"floor": [],`, `"floor": [],,`}),
	} {
		var out, errs bytes.Buffer
		if code := run([]string{"-root", dir}, &out, &errs); code != 2 {
			t.Errorf("%s: exit %d, want 2\n%s%s", name, code, out.String(), errs.String())
		}
	}
	var out, errs bytes.Buffer
	if code := run([]string{"-root", t.TempDir()}, &out, &errs); code != 2 {
		t.Errorf("no files: exit %d, want 2", code)
	}
}

func TestContentHashKnownAnswer(t *testing.T) {
	// The canonical text is written out here, not taken from ContentHash.
	sum := sha256.Sum256([]byte(`{"a":"x<y","b":[1,{"c":true,"d":2.50}]}`))
	x, err := decode([]byte(`{"b": [1, {"d": 2.50, "c": true}], "a": "x<y", "version": 3, "content_hash": "z", "published_at": "t"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ContentHash(x.(map[string]any)); err != nil || got != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Errorf("ContentHash = %s, %v", got, err)
	}
}
