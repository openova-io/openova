package provisioner

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The OpenTofu state of a work folder is encrypted (ADR-0080): it repeats what
// the run was given, the keys of the cloud among it. OpenTofu encrypts it and
// the saved plan itself (the variable TF_ENCRYPTION of each command); a state
// that stands unencrypted is encrypted before the run (sealStates). The key
// is one per deployment, for all its folders, made at the first run. It lives
// in the secret store, in an entry of its own beside the keys kept for the
// deployment (KeyVault), and goes with the deployment's last folder.

// stateKeys: one read-or-make, or one removal, of a state's key at a time.
var stateKeys sync.Mutex

// stateKeyID is the entry of the secret store that holds the key of the state
// in dir, the work folder of a deployment, of one of its provider groups
// (<id>~<group>) or of a bootstrap unit in either.
func stateKeyID(dir string) string {
	dir = filepath.Clean(dir)
	if up := filepath.Dir(dir); filepath.Base(up) == bootstrapUnitsDir {
		dir = filepath.Dir(up)
	}
	return folderKeyID(filepath.Base(dir))
}

// folderKeyID is stateKeyID of a folder by its name below the work root.
func folderKeyID(name string) string {
	name, _, _ = strings.Cut(name, "~")
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			return r
		}
		return '-'
	}, strings.ToLower(name)) + "-state"
}

// stateFolders returns the work folders below root whose state the key id opens.
func stateFolders(root, id string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && folderKeyID(e.Name()) == id {
			out = append(out, filepath.Join(root, e.Name()))
		}
	}
	return out, nil
}

// stateKey returns the key of the state in the work folder dir, and makes it
// when the store holds none. It makes none while an encrypted state stands in
// a folder of the deployment: a new key would not open it.
func stateKey(dir string) (string, error) {
	stateKeys.Lock()
	defer stateKeys.Unlock()
	id := stateKeyID(dir)
	key, err := openStateKey(id)
	if !errors.Is(err, ErrNoKeptKeys) {
		return key, err
	}
	folders, err := stateFolders(filepath.Dir(filepath.Clean(dir)), id)
	if err != nil {
		return "", fmt.Errorf("the key of the state: %w", err)
	}
	for _, folder := range folders {
		units, _ := filepath.Glob(filepath.Join(folder, bootstrapUnitsDir, "*", stateFile)) // the pattern is well formed
		for _, path := range append(units, filepath.Join(folder, stateFile)) {
			raw, err := os.ReadFile(filepath.Clean(path))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("the key of the state: %w", err)
			}
			if isSealedState(raw) {
				return "", fmt.Errorf("the state of %s is encrypted and the secret store holds no key for it: %w", filepath.Base(folder), ErrNoKeptKeys)
			}
		}
	}
	fresh := make([]byte, 32)
	if _, err := rand.Read(fresh); err != nil {
		return "", fmt.Errorf("the key of the state: %w", err)
	}
	key = hex.EncodeToString(fresh)
	ctx, cancel := callBound()
	defer cancel()
	if err := theKeyVault().Seal(ctx, id, []byte(key)); err != nil {
		return "", fmt.Errorf("the key of the state cannot be kept, so nothing is started: %w", err)
	}
	return key, nil
}

func openStateKey(id string) (string, error) {
	ctx, cancel := callBound()
	defer cancel()
	key, err := theKeyVault().Open(ctx, id)
	if err != nil {
		return "", fmt.Errorf("the key of the state: %w", err)
	}
	if len(key) == 0 {
		return "", errors.New("the key of the state: the entry of the secret store is empty")
	}
	return string(key), nil
}

// isSealedState reports whether raw is a state that OpenTofu encrypted.
func isSealedState(raw []byte) bool {
	var s struct {
		Data    string `json:"encrypted_data"`
		Version string `json:"encryption_version"`
	}
	return json.Unmarshal(raw, &s) == nil && s.Data != "" && s.Version != ""
}

// stateKeyProvider is the name under which an encrypted state keeps what its
// key was derived with.
const stateKeyProvider = "key_provider.pbkdf2.k"

// stateIterations is how often a new key of a state is hashed.
const stateIterations = 200_000

// stateEncryption is the value of TF_ENCRYPTION for a command of a run: every
// state and every plan is read and written encrypted with key.
func stateEncryption(key string) (string, error) {
	with := map[string]any{"method": "method.aes_gcm.m"}
	out, err := json.Marshal(map[string]any{
		"key_provider": map[string]any{"pbkdf2": map[string]any{"k": map[string]any{"passphrase": key, "iterations": stateIterations}}},
		"method":       map[string]any{"aes_gcm": map[string]any{"m": map[string]any{"keys": stateKeyProvider}}},
		"state":        with,
		"plan":         with,
	})
	return string(out), err
}

// sealedState is a state as OpenTofu encrypts it: PBKDF2 over the key, then
// AES-GCM with the nonce in front.
type sealedState struct {
	Serial  uint64            `json:"serial"`
	Lineage string            `json:"lineage"`
	Meta    map[string]string `json:"meta"`
	Data    string            `json:"encrypted_data"`
	Version string            `json:"encryption_version"`
}

// derivedKey is the entry stateKeyProvider of sealedState.Meta.
type derivedKey struct {
	Salt       []byte `json:"salt"`
	Iterations int    `json:"iterations"`
	Hash       string `json:"hash_function"`
	KeyLength  int    `json:"key_length"`
}

func (d derivedKey) cipher(key string) (cipher.AEAD, error) {
	hashes := map[string]func() hash.Hash{"sha512": sha512.New, "sha256": sha256.New}
	h := hashes[d.Hash]
	if h == nil || d.Iterations < 1 || d.Iterations > 10_000_000 || d.KeyLength < 1 || d.KeyLength > 64 {
		return nil, errors.New("decode the encrypted state: its key is derived in a way this engine does not know")
	}
	dk, err := pbkdf2.Key(h, key, d.Salt, d.Iterations, d.KeyLength)
	if err != nil {
		return nil, fmt.Errorf("derive the key of the state: %w", err)
	}
	block, err := aes.NewCipher(dk)
	if err != nil {
		return nil, fmt.Errorf("derive the key of the state: %w", err)
	}
	return cipher.NewGCM(block)
}

// openState opens the encrypted state raw with key.
func openState(raw []byte, key string) ([]byte, error) {
	var s sealedState
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("decode the encrypted state: %w", err)
	}
	meta, err := base64.StdEncoding.DecodeString(s.Meta[stateKeyProvider])
	if err != nil {
		return nil, fmt.Errorf("decode the encrypted state: %w", err)
	}
	var derived derivedKey
	if err := json.Unmarshal(meta, &derived); err != nil {
		return nil, fmt.Errorf("decode the encrypted state: it does not say how its key is derived: %w", err)
	}
	gcm, err := derived.cipher(key)
	if err != nil {
		return nil, err
	}
	data, err := base64.StdEncoding.DecodeString(s.Data)
	if err != nil || len(data) < gcm.NonceSize() {
		return nil, errors.New("decode the encrypted state: its content is cut off")
	}
	out, err := gcm.Open(nil, data[:gcm.NonceSize()], data[gcm.NonceSize():], nil)
	if err != nil {
		return nil, errors.New("the key kept for the state does not open it")
	}
	return out, nil
}

// sealState encrypts the state raw with key; openState and OpenTofu open it.
func sealState(raw []byte, key string) ([]byte, error) {
	var s sealedState
	_ = json.Unmarshal(raw, &s) // a file that is no state is encrypted as it is
	derived := derivedKey{Salt: make([]byte, 32), Iterations: stateIterations, Hash: "sha512", KeyLength: 32}
	if _, err := rand.Read(derived.Salt); err != nil {
		return nil, fmt.Errorf("encrypt the state: %w", err)
	}
	gcm, err := derived.cipher(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("encrypt the state: %w", err)
	}
	meta, err := json.Marshal(derived)
	if err != nil {
		return nil, fmt.Errorf("encrypt the state: %w", err)
	}
	s.Meta = map[string]string{stateKeyProvider: base64.StdEncoding.EncodeToString(meta)}
	s.Data, s.Version = base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, raw, nil)), "v0"
	return json.Marshal(s)
}

// sealStates encrypts every state in the work folder dir and in its bootstrap
// units that is not encrypted: the state, its backups and the one that OpenTofu
// writes when it cannot write the state. OpenTofu itself encrypts only what it
// writes anew. Each file is opened again before it takes the place of the old.
func sealStates(dir, key string) error {
	for _, folder := range []string{dir, filepath.Join(dir, bootstrapUnitsDir, "*")} {
		for _, name := range []string{stateFile, stateFile + "*.backup", "errored.tfstate"} {
			paths, _ := filepath.Glob(filepath.Join(folder, name)) // the pattern is well formed
			for _, path := range paths {
				if err := sealFile(path, key); err != nil {
					return fmt.Errorf("encrypt %s: %w", filepath.Base(path), err)
				}
			}
		}
	}
	return nil
}

func sealFile(path, key string) error {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil || len(raw) == 0 || isSealedState(raw) {
		return err
	}
	sealed, err := sealState(raw, key)
	if err != nil {
		return err
	}
	if again, err := openState(sealed, key); err != nil || !bytes.Equal(again, raw) {
		return errors.Join(errors.New("the encrypted state does not open again, so the old one stays"), err)
	}
	next := path + ".next"
	if err := os.WriteFile(next, sealed, 0o600); err != nil {
		return err
	}
	return os.Rename(next, path)
}

// ReadWorkFile reads a file of a work folder. An encrypted state is returned
// opened, every other file as it is. The error of a file that is not there is
// os.ErrNotExist.
func ReadWorkFile(path string) ([]byte, error) {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil || !isSealedState(raw) {
		return raw, err
	}
	key, err := openStateKey(stateKeyID(filepath.Dir(path)))
	if err != nil {
		return nil, err
	}
	return openState(raw, key)
}

// RemoveWorkdir removes a work folder and, when it was the last one of its
// deployment, the key of its state. The key alone opens nothing, so a removal
// the secret store does not confirm fails nothing: it is tried again.
func RemoveWorkdir(path string) error {
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	dropStateKey(filepath.Dir(filepath.Clean(path)), stateKeyID(path))
	return nil
}

func dropStateKey(root, id string) {
	stateKeys.Lock()
	defer stateKeys.Unlock()
	folders, err := stateFolders(root, id)
	if err == nil && len(folders) > 0 {
		return
	}
	if err == nil {
		ctx, cancel := callBound()
		defer cancel()
		err = theKeyVault().Remove(ctx, id)
	}
	if err == nil || errors.Is(err, errNoKeyVault) {
		return
	}
	slog.Warn("the removal of the key of a state is not confirmed; it is tried again", "id", id, "err", err)
	time.AfterFunc(keptKeysBounds.Load().Again, func() { dropStateKey(root, id) })
}

type runKeysKey struct{}

// runKeys is what the tofu commands of one run get by their environment.
type runKeys struct {
	vars  map[string]string // the variables that carry a key of the cloud
	state string            // the key of the state
}

// names returns the key variables of the run; none outside of one.
func (k *runKeys) names() map[string]string {
	if k == nil {
		return nil
	}
	return k.vars
}

func keysOfRun(ctx context.Context) *runKeys {
	k, _ := ctx.Value(runKeysKey{}).(*runKeys)
	return k
}
