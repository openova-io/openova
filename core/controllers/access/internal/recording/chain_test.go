package recording

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"
)

const uid = "5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11"

// The vectors are computed with sha256sum and xxd, not with this package:
// printf 'openova-access-recording-v1\n<uid>\ntypescript-0' | sha256sum, then
// the hex of each step joined and decoded by xxd -r -p before sha256sum.
const (
	seedHex = "0e8a0b908b39d5328d0695a948508badd86994e9882f3301d9435b7dd5921717"
	c1Hex   = "da4a0b5fbede34b74a4510ce62f0a4ea6a13fef01b0daca6bafa98a9854305c6"
	c2Hex   = "a5df03b4ccc0cfdc7eac2a8cfe44c8ec886e73039144f5ddcc5664f9295a3840"
)

func TestChain(t *testing.T) {
	seed := Seed(uid, "typescript-0")
	if got := hex.EncodeToString(seed[:]); got != seedHex {
		t.Fatalf("seed %s, want %s", got, seedHex)
	}
	c1 := Next(seed, sha256.Sum256([]byte("hello ")))
	c2 := Next(c1, sha256.Sum256([]byte("world")))
	if hex.EncodeToString(c1[:]) != c1Hex || hex.EncodeToString(c2[:]) != c2Hex {
		t.Fatalf("chain %x %x, want %s %s", c1, c2, c1Hex, c2Hex)
	}
	if other := Seed(uid, "typescript-1"); other == seed {
		t.Fatal("two streams of one session have one seed")
	}
}

func TestStreams(t *testing.T) {
	for name, want := range map[string]string{"screen-0": "guacamole-protocol", "typescript-12": "typescript", "typescript-timing-3": "typescript-timing"} {
		if !ValidStream(name) || Format(name) != want {
			t.Errorf("%s: valid %v, format %q, want %q", name, ValidStream(name), Format(name), want)
		}
	}
	for _, name := range []string{"", "screen", "screen-", "screen-12345", "audio-0", "../screen-0", "screen-0/x", "Screen-0", "typescript-timing"} {
		if ValidStream(name) {
			t.Errorf("%q is taken for a stream", name)
		}
	}
}

func TestPrefix(t *testing.T) {
	// 02:30 on the 21st in Muscat is the 20th in UTC: the date is UTC's.
	created := time.Date(2026, 11, 21, 2, 30, 0, 0, time.FixedZone("Muscat", 4*3600))
	for _, c := range []struct{ org, want string }{
		{"acme", "org/acme/2026/11/20/" + uid + "/"},
		{"", "platform/2026/11/20/" + uid + "/"},
	} {
		got, err := Prefix(c.org, created, uid)
		if err != nil || got != c.want {
			t.Errorf("Prefix(%q): %q %v, want %q", c.org, got, err, c.want)
		}
		if Organization(got) != c.org {
			t.Errorf("Organization(%q) = %q, want %q", got, Organization(got), c.org)
		}
		if !ValidPrefix(got) {
			t.Errorf("ValidPrefix(%q) is false", got)
		}
	}
	for _, p := range []string{"", "org/", "org/acme/", "org/acme/2026/11/20/", "platform/2026/11/20/" + uid, "org/Acme/2026/11/20/" + uid + "/",
		"org/acme/2026/11/20/" + uid + "/screen-0/", "tenant/2026/11/20/" + uid + "/", "platform/2026/11/20/../" + uid + "/", "platform/26/11/20/" + uid + "/"} {
		if ValidPrefix(p) {
			t.Errorf("ValidPrefix(%q) is true", p)
		}
	}
	for _, org := range []string{"Acme", "acme/x", "-acme", "../acme"} {
		if got, err := Prefix(org, created, uid); err == nil {
			t.Errorf("Prefix(%q) = %q, no error", org, got)
		}
	}
	if got := ChunkKey("platform/2026/11/20/u/", "screen-0", 7); got != "platform/2026/11/20/u/screen-0/00000007.chunk" {
		t.Errorf("ChunkKey: %q", got)
	}
}
