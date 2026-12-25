// Package credential keeps the values of a credential notice unreadable at
// rest, and makes the keyed hashes of requests and recipients. The keys are
// files mounted from OpenBao (ADR-0044 N11, N15).
package credential

import "github.com/openova-io/openova/core/services/notification/internal/notice"

// Sealed is an encrypted value set with the id of the key that opens it.
type Sealed struct {
	KeyID string
	Data  []byte // nonce, then ciphertext and tag
}

// MAC is a keyed hash with the id of its key.
type MAC struct {
	KeyID string
	Sum   []byte
}

// Vault encrypts, decrypts and hashes.
type Vault interface {
	// Seal encrypts plain and binds it to the notice id.
	Seal(noticeID string, plain []byte) (Sealed, error)
	// Open refuses a value that was sealed for another notice id.
	Open(noticeID string, s Sealed) ([]byte, error)
	// RequestMAC is the fingerprint of a request for the idempotency check. A
	// plain hash would let a six-digit code be guessed from the table.
	RequestMAC(callerID string, canonical []byte) (MAC, error)
	// SameRequest compares in constant time with the key MAC names.
	SameRequest(callerID string, canonical []byte, m MAC) (bool, error)
	// RecipientHash is stable over key changes: its key is not rotated.
	RecipientHash(to notice.Recipient) ([]byte, error)
}

// Files is the Vault over mounted key files.
type Files struct {
	dir string
}

var _ Vault = (*Files)(nil)

// NewFiles returns a Vault that reads its keys from dir.
func NewFiles(dir string) *Files { return &Files{dir: dir} }

// Seal is not built.
func (*Files) Seal(string, []byte) (Sealed, error) { return Sealed{}, notice.ErrNotBuilt }

// Open is not built.
func (*Files) Open(string, Sealed) ([]byte, error) { return nil, notice.ErrNotBuilt }

// RequestMAC is not built.
func (*Files) RequestMAC(string, []byte) (MAC, error) { return MAC{}, notice.ErrNotBuilt }

// SameRequest is not built.
func (*Files) SameRequest(string, []byte, MAC) (bool, error) { return false, notice.ErrNotBuilt }

// RecipientHash is not built.
func (*Files) RecipientHash(notice.Recipient) ([]byte, error) { return nil, notice.ErrNotBuilt }
