package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestClientTrustIsThePartnerAuthorityOnly holds that the client-ca file holds only the partner
// intermediate of pki-partner/: a root, the shared intermediate of pki/ and a certificate that is no
// authority are refused at start, alone or in a bundle beside the partner intermediate.
func TestClientTrustIsThePartnerAuthorityOnly(t *testing.T) {
	root := newRoot(t, "bank.example root")
	partner, shared := root.intermediate(t, partnerCA), root.intermediate(t, sharedCA)
	_, leafPEM, _ := partner.issue(t, 9, 0)
	dir := t.TempDir()
	file := func(name string, parts ...[]byte) string {
		var text []byte
		for _, b := range parts {
			text = append(text, b...)
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, text, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	pool, err := readPartnerPool(file("partner.pem", partner.pem))
	if err != nil || pool == nil {
		t.Fatalf("the partner intermediate: %v", err)
	}
	for name, c := range map[string]struct {
		parts [][]byte
		want  string
	}{
		"a root":                  {[][]byte{root.pem}, "is a root"},
		"the shared intermediate": {[][]byte{shared.pem}, "is not a partner intermediate"},
		"a bundle with the root":  {[][]byte{partner.pem, root.pem}, "is a root"},
		"a bundle with shared":    {[][]byte{partner.pem, shared.pem}, "is not a partner intermediate"},
		"no authority":            {[][]byte{leafPEM}, "is not an authority"},
		"no certificate":          {[][]byte{[]byte("text")}, "holds no PEM certificate"},
	} {
		if _, err := readPartnerPool(file(strings.ReplaceAll(name, " ", "-")+".pem", c.parts...)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}
