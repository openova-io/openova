// Package credential keeps the values of a credential notice unreadable at
// rest, and makes the keyed hashes of requests and recipients. The keys are
// files mounted from OpenBao (ADR-0044 N11, N15).
package credential

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/openova-io/openova/core/services/notification/internal/notice"
)

const (
	keySize       = 32
	currentFile   = "current"   // holds the id of the key that seals new values
	recipientFile = "recipient" // the key of RecipientHash, never rotated

	purposeSeal    = "notification/seal/v1"
	purposeRequest = "notification/request/v1"
)

// ErrWrongNotice says that a sealed value does not belong to the notice id it
// was opened with, or was changed.
var ErrWrongNotice = errors.New("credential: the sealed value does not open for this notice")

// keyIDForm keeps a key id a plain file name: it is read back from the
// database, so it must never reach another folder.
var keyIDForm = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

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

// Files is the Vault over mounted key files: "current" names the key in use,
// a file with the key's id holds the key, "recipient" holds the key of the
// recipient hash. A key is 32 bytes, or those 32 bytes in standard base64.
type Files struct {
	dir string
}

var _ Vault = (*Files)(nil)

// NewFiles returns a Vault that reads its keys from dir. The files are read at
// each call, so a rotated key needs no restart. Call Check before serving.
func NewFiles(dir string) *Files { return &Files{dir: dir} }

// Check says whether every key a new notice needs can be read. The service
// refuses to start when it returns an error.
func (f *Files) Check() error {
	if _, _, err := f.currentKey(); err != nil {
		return err
	}
	_, err := f.key(recipientFile)
	return err
}

// Seal encrypts plain with the current key; the notice id is authenticated
// with it.
func (f *Files) Seal(noticeID string, plain []byte) (Sealed, error) {
	id, key, err := f.currentKey()
	if err != nil {
		return Sealed{}, err
	}
	aead, err := newAEAD(key)
	if err != nil {
		return Sealed{}, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return Sealed{}, fmt.Errorf("credential: no random nonce: %w", err)
	}
	return Sealed{KeyID: id, Data: aead.Seal(nonce, nonce, plain, []byte(noticeID))}, nil
}

// Open decrypts with the key the value names.
func (f *Files) Open(noticeID string, s Sealed) ([]byte, error) {
	key, err := f.namedKey(s.KeyID)
	if err != nil {
		return nil, err
	}
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	if len(s.Data) < aead.NonceSize() {
		return nil, ErrWrongNotice
	}
	nonce, box := s.Data[:aead.NonceSize()], s.Data[aead.NonceSize():]
	plain, err := aead.Open(nil, nonce, box, []byte(noticeID))
	if err != nil {
		return nil, ErrWrongNotice
	}
	return plain, nil
}

// RequestMAC is the fingerprint of a request under the current key.
func (f *Files) RequestMAC(callerID string, canonical []byte) (MAC, error) {
	id, key, err := f.currentKey()
	if err != nil {
		return MAC{}, err
	}
	return MAC{KeyID: id, Sum: requestSum(key, callerID, canonical)}, nil
}

// SameRequest compares with the key the stored fingerprint names.
func (f *Files) SameRequest(callerID string, canonical []byte, m MAC) (bool, error) {
	key, err := f.namedKey(m.KeyID)
	if err != nil {
		return false, err
	}
	return hmac.Equal(requestSum(key, callerID, canonical), m.Sum), nil
}

// RecipientHash hashes the mail address, or the telephone number when there is
// no address. Upper and lower case of an address give the same hash.
func (f *Files) RecipientHash(to notice.Recipient) ([]byte, error) {
	key, err := f.key(recipientFile)
	if err != nil {
		return nil, err
	}
	if mail := strings.ToLower(strings.TrimSpace(to.Mail)); mail != "" {
		return sum(key, []byte("mail:"+mail)), nil
	}
	if phone := strings.TrimSpace(to.Phone); phone != "" {
		return sum(key, []byte("phone:"+phone)), nil
	}
	return nil, errors.New("credential: a recipient without an address has no hash")
}

func (f *Files) currentKey() (string, []byte, error) {
	raw, err := os.ReadFile(filepath.Join(f.dir, currentFile))
	if err != nil {
		return "", nil, fmt.Errorf("credential: the name of the current key cannot be read: %w", err)
	}
	id := strings.TrimSpace(string(raw))
	key, err := f.namedKey(id)
	return id, key, err
}

func (f *Files) namedKey(id string) ([]byte, error) {
	if !keyIDForm.MatchString(id) || id == currentFile || id == recipientFile {
		return nil, errors.New("credential: the key id is not a plain name")
	}
	return f.key(id)
}

// key never puts the file's content into an error.
func (f *Files) key(name string) ([]byte, error) {
	raw, err := os.ReadFile(filepath.Join(f.dir, name)) // #nosec G304 -- the folder is configuration, the name is checked
	if err != nil {
		return nil, fmt.Errorf("credential: a key cannot be read: %w", err)
	}
	if len(raw) == keySize {
		return raw, nil
	}
	text := bytes.TrimSpace(raw)
	if len(text) == keySize {
		return text, nil
	}
	if key, err := base64.StdEncoding.DecodeString(string(text)); err == nil && len(key) == keySize {
		return key, nil
	}
	return nil, fmt.Errorf("credential: the key file %q does not hold %d bytes", name, keySize)
}

// newAEAD derives its own key, so that no key serves two algorithms.
func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(sum(key, []byte(purposeSeal)))
	if err != nil {
		return nil, fmt.Errorf("credential: %w", err)
	}
	return cipher.NewGCM(block)
}

// requestSum puts the caller's length first, so that no other split of caller
// and request gives the same bytes.
func requestSum(key []byte, callerID string, canonical []byte) []byte {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(callerID)))
	return sum(sum(key, []byte(purposeRequest)), length[:], []byte(callerID), canonical)
}

func sum(key []byte, parts ...[]byte) []byte {
	mac := hmac.New(sha256.New, key)
	for _, part := range parts {
		mac.Write(part)
	}
	return mac.Sum(nil)
}
