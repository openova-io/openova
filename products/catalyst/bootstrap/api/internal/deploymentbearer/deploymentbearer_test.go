package deploymentbearer

import (
	"net/http"
	"testing"
)

func TestNewMintsATokenThatItsOwnHashAccepts(t *testing.T) {
	plain, hash, err := New()
	if err != nil {
		t.Fatal(err)
	}
	if len(plain) != 64 || len(hash) != 64 || plain == hash {
		t.Fatalf("token %d and hash %d characters, want 64 and 64 and two values", len(plain), len(hash))
	}
	if ref := Check("Bearer "+plain, hash, "x"); ref != nil {
		t.Fatalf("the minted token is refused: %v", ref.Body)
	}
}

func TestCheck(t *testing.T) {
	stored := Hash("right")
	for _, tc := range []struct {
		name, header, stored string
		status               int
		code                 string
	}{
		{"no header", "", stored, http.StatusUnauthorized, "missing-bearer"},
		{"another scheme", "Basic right", stored, http.StatusUnauthorized, "missing-bearer"},
		{"scheme only", "Bearer ", stored, http.StatusUnauthorized, "missing-bearer"},
		{"record without a hash", "Bearer right", "", http.StatusForbidden, "no-bearer-hash"},
		{"another token", "Bearer wrong", stored, http.StatusForbidden, "invalid-bearer"},
		{"the token", "Bearer right", stored, 0, ""},
		{"scheme in lower case", "bearer  right ", stored, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := Check(tc.header, tc.stored, "the upload")
			if tc.status == 0 {
				if ref != nil {
					t.Fatalf("refused: %v", ref.Body)
				}
				return
			}
			if ref == nil || ref.Status != tc.status || ref.Body["error"] != tc.code {
				t.Fatalf("got %+v, want %d %s", ref, tc.status, tc.code)
			}
		})
	}
}
