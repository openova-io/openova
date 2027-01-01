package orgname

import (
	"os"
	"strings"
	"testing"
)

func TestCheck_TakesOrdinaryNames(t *testing.T) {
	for _, name := range []string{
		"", "Acme", "Müller & Söhne (Bau)", `The "Best" Shop`, "Cash$ {Store}", "A$AP $", "$5 Shop", "شركة", "{braces}", "O'Neil",
		"Acme: Bau", "Acme # Co", "- Acme", strings.Repeat("ö", 128), " " + strings.Repeat("a", 128) + " ",
	} {
		if got := Check(name); got != "" {
			t.Errorf("Check(%q) = %q, want it taken", name, got)
		}
	}
}

func TestCheck_AsksForAnotherName(t *testing.T) {
	for name, want := range map[string]string{
		"Acme $(x)": Refusal("$("), "$(": Refusal("$("), "$$(x)": Refusal("$("),
		"Acme ${x}": Refusal("${"), "$${x}": Refusal("${"),
		"Acme\nBau": OneLine, "Acme\r": OneLine, "Ac\tme": OneLine, "Ac\x00me": OneLine,
		"Ac\u0085me": OneLine, "Ac\u2028me": OneLine, "Ac\u2029me": OneLine,
		"Ac\ufffeme": OneLine, "Acme\uffff": OneLine, strings.Repeat("a", 129): TooLong,
	} {
		if got := Check(name); got != want {
			t.Errorf("Check(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestCheckAddress_TakesMailAddresses(t *testing.T) {
	for _, address := range []string{
		"a@b.test", "owner+x@acme.example", "first.last@mail.acme.example", "o'neil@acme.example", "o_n-e@a-b.example", "info@müller.example", "ö@a.example",
	} {
		if got := CheckAddress(address); got != "" {
			t.Errorf("CheckAddress(%q) = %q, want it taken", address, got)
		}
	}
}

func TestCheckAddress_AsksForAnotherAddress(t *testing.T) {
	for _, address := range []string{
		"", "@", "x@", "@a.example", "o@@a.example", "o p@a.example", "o@a b.example", "o@acme", "o@.example", "o@a..example", "o@-a.example",
		"o@a_b.example", "o@[192.0.2.1]", ".o@a.example", "o..p@a.example", " o@a.example", "o@a.example ", "o@a.example\n",
		"Owner <o@a.example>", "<o@a.example>", `"o p"@a.example`, "o@a.example (note)", "o@a.example, p@a.example",
		"o$(x)@a.example", "o${x}@a.example", "o@$(x).example", "o@\U00020000.example", "\U00020000@a.example", "o\u0085@a.example", "o\u2028@a.example",
		"o\ufffe@a.example", "\uffff@a.example", "\u00a0o@a.example", "\u3000@a.example",
		strings.Repeat("o", 65) + "@a.example", "o@" + strings.Repeat("a", 64) + ".example", "o@" + strings.Repeat("abcdefg.", 32) + "example",
	} {
		if got := CheckAddress(address); got != NotAnAddress {
			t.Errorf("CheckAddress(%q) = %q, want %q", address, got, NotAnAddress)
		}
	}
}

// The list holds the answer of the identity server's own check (Keycloak
// 26.3.3) for each address. "stricter" is an address the server takes and the
// platform refuses on purpose: one label only, a quoted part, a stored-value
// sign.
func TestCheckAddress_AnswersLikeTheIdentityServer(t *testing.T) {
	raw, err := os.ReadFile("testdata/addresses.txt")
	if err != nil {
		t.Fatal(err)
	}
	judged := map[string]int{}
	for _, line := range strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n") {
		answer, address, ok := strings.Cut(line, "\t")
		want, known := map[string]string{"take": "", "refuse": NotAnAddress, "stricter": NotAnAddress}[answer]
		if !ok || !known {
			t.Fatalf("line %q is not an answer, a tab and an address", line)
		}
		judged[answer]++
		if got := CheckAddress(address); got != want {
			t.Errorf("CheckAddress(%q) = %q, the identity server's answer is %q", address, got, answer)
		}
	}
	if judged["take"] == 0 || judged["refuse"] == 0 {
		t.Fatalf("the list judges nothing: %v", judged)
	}
}
