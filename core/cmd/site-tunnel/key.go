package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

// keyFileMode is the only mode the private key file may have.
const keyFileMode fs.FileMode = 0o600

// ensureKey returns the node's private key. The key is generated once, on the
// first run on this node, and written to the key file with mode 0600; every
// later run reads the same file, so the public key the parent knows stays
// valid across restarts. The private key is never logged, never part of an
// error and never written anywhere but that file; only its public key is
// logged.
func ensureKey(h Host, path string, log *slog.Logger) (wgtypes.Key, error) {
	data, mode, err := h.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		k, err := wgtypes.GeneratePrivateKey()
		if err != nil {
			return wgtypes.Key{}, fmt.Errorf("generate the private key: %w", err)
		}
		if err := h.WriteFile(path, []byte(k.String()+"\n"), keyFileMode); err != nil {
			return wgtypes.Key{}, fmt.Errorf("write the private key file %s: %w", path, err)
		}
		log.Info("generated the private key of this node", "path", path, "publicKey", k.PublicKey().String())
		return k, nil
	case err != nil:
		return wgtypes.Key{}, fmt.Errorf("read the private key file %s: %w", path, err)
	}
	k, err := wgtypes.ParseKey(strings.TrimSpace(string(data)))
	if err != nil {
		// The parse error is not wrapped: it could quote the file's content.
		return wgtypes.Key{}, fmt.Errorf("the private key file %s does not hold a key", path)
	}
	if mode.Perm() != keyFileMode {
		if err := h.Chmod(path, keyFileMode); err != nil {
			return wgtypes.Key{}, fmt.Errorf("set the mode of the private key file %s: %w", path, err)
		}
		log.Warn("corrected the mode of the private key file", "path", path, "was", mode.Perm().String())
	}
	return k, nil
}
