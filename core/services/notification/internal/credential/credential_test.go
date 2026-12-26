package credential

import (
	"bytes"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

const (
	noticeA = "01J00000000000000000000001"
	noticeB = "01J00000000000000000000002"
)

func write(t *testing.T, dir, name string, content []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func keys(t *testing.T) (*Files, string) {
	t.Helper()
	dir := t.TempDir()
	write(t, dir, "current", []byte("k1\n"))
	write(t, dir, "k1", bytes.Repeat([]byte{1}, keySize))
	write(t, dir, "recipient", bytes.Repeat([]byte{9}, keySize))
	return NewFiles(dir), dir
}

func TestVault(t *testing.T) {
	plain := []byte(`{"code":"not-a-real-one"}`)

	t.Run("opens for its own notice only", func(t *testing.T) {
		vault, _ := keys(t)
		sealed, err := vault.Seal(noticeA, plain)
		if err != nil {
			t.Fatal(err)
		}
		if sealed.KeyID != "k1" || bytes.Contains(sealed.Data, plain) {
			t.Fatal("the value is not sealed with the current key")
		}
		got, err := vault.Open(noticeA, sealed)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("the own notice does not open: %v", err)
		}
		if _, err := vault.Open(noticeB, sealed); !errors.Is(err, ErrWrongNotice) {
			t.Fatalf("another notice id: got %v", err)
		}
		sealed.Data[len(sealed.Data)-1] ^= 1
		if _, err := vault.Open(noticeA, sealed); !errors.Is(err, ErrWrongNotice) {
			t.Fatalf("a changed value: got %v", err)
		}
		if _, err := vault.Open(noticeA, Sealed{KeyID: "k1", Data: []byte("short")}); !errors.Is(err, ErrWrongNotice) {
			t.Fatalf("a short value: got %v", err)
		}
	})

	t.Run("an old key still opens and compares", func(t *testing.T) {
		vault, dir := keys(t)
		sealed, err := vault.Seal(noticeA, plain)
		if err != nil {
			t.Fatal(err)
		}
		mac, err := vault.RequestMAC("caller", plain)
		if err != nil {
			t.Fatal(err)
		}
		before, err := vault.RecipientHash(notice.Recipient{Mail: "Owner@example.org"})
		if err != nil {
			t.Fatal(err)
		}

		second := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{2}, keySize))
		write(t, dir, "k2", []byte(second+"\n"))
		write(t, dir, "current", []byte("k2"))

		if got, err := vault.Open(noticeA, sealed); err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("the old key does not open any more: %v", err)
		}
		if same, err := vault.SameRequest("caller", plain, mac); err != nil || !same {
			t.Fatalf("the old fingerprint does not compare any more: %v, %v", same, err)
		}
		fresh, err := vault.Seal(noticeA, plain)
		if err != nil || fresh.KeyID != "k2" {
			t.Fatalf("a new value uses the key %q: %v", fresh.KeyID, err)
		}
		after, err := vault.RecipientHash(notice.Recipient{Mail: " owner@example.org "})
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("the recipient hash changed with the key: %v", err)
		}
	})

	t.Run("a request is the same only for caller and content", func(t *testing.T) {
		vault, _ := keys(t)
		mac, err := vault.RequestMAC("ab", []byte("cd"))
		if err != nil {
			t.Fatal(err)
		}
		for _, other := range [][2]string{{"ab", "ce"}, {"abc", "d"}, {"a", "bcd"}} {
			if same, err := vault.SameRequest(other[0], []byte(other[1]), mac); err != nil || same {
				t.Errorf("%v counts as the same request (%v)", other, err)
			}
		}
	})

	t.Run("recipients", func(t *testing.T) {
		vault, _ := keys(t)
		mail, _ := vault.RecipientHash(notice.Recipient{Mail: "12345"})
		phone, _ := vault.RecipientHash(notice.Recipient{Phone: "12345"})
		if bytes.Equal(mail, phone) {
			t.Error("an address and a number give one hash")
		}
		if _, err := vault.RecipientHash(notice.Recipient{}); err == nil {
			t.Error("an empty recipient has a hash")
		}
	})

	t.Run("a missing or bad key refuses the start", func(t *testing.T) {
		vault, _ := keys(t)
		if err := vault.Check(); err != nil {
			t.Fatalf("complete keys: %v", err)
		}
		for _, name := range []string{"current", "k1", "recipient"} {
			vault, dir := keys(t)
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
			if vault.Check() == nil {
				t.Errorf("without %q the start is not refused", name)
			}
		}
		vault, dir := keys(t)
		write(t, dir, "k1", []byte("too-short-to-be-a-key"))
		if err := vault.Check(); err == nil || strings.Contains(err.Error(), "too-short") {
			t.Errorf("a short key: got %v", err)
		}
	})

	t.Run("a key id never leaves the folder", func(t *testing.T) {
		vault, _ := keys(t)
		for _, id := range []string{"", "../k1", "/k1", "a/b", ".", "current", "recipient"} {
			if _, err := vault.Open(noticeA, Sealed{KeyID: id, Data: make([]byte, 64)}); err == nil || errors.Is(err, ErrWrongNotice) {
				t.Errorf("key id %q: got %v", id, err)
			}
		}
	})
}
