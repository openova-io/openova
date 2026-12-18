package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// bao calls the HTTP API of one OpenBao server, reached through a port forward.
type bao struct {
	base  string
	token string
	hc    *http.Client
}

// apiError is an answer of OpenBao that is not 2xx.
type apiError struct {
	Method, Path string
	Code         int
	Body         string
}

// Error names the call and the error messages of OpenBao's answer. Any other answer body is
// left out: a body that is not OpenBao's error list may carry a value of the store.
func (e *apiError) Error() string {
	var list struct {
		Errors []string `json:"errors"`
	}
	msg := fmt.Sprintf("an answer of %d bytes that is not an error list", len(e.Body))
	if err := json.Unmarshal([]byte(e.Body), &list); err == nil && list.Errors != nil {
		msg = strings.Join(list.Errors, "; ")
	}
	return fmt.Sprintf("openbao %s %s: HTTP %d: %s", e.Method, e.Path, e.Code, msg)
}

func isNotFound(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Code == http.StatusNotFound
}

// do sends body (JSON, nil for none) and decodes the answer into out (nil to drop it).
func (b *bao) do(method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, b.base+"/v1/"+path, rd)
	if err != nil {
		return err
	}
	if b.token != "" {
		req.Header.Set("X-Vault-Token", b.token)
	}
	resp, err := b.hc.Do(req)
	if err != nil {
		return fmt.Errorf("openbao %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("openbao %s %s: %w", method, path, err)
	}
	if resp.StatusCode/100 != 2 {
		return &apiError{method, path, resp.StatusCode, string(data)}
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("openbao %s %s: answer is not JSON: %w", method, path, err)
	}
	return nil
}

// stream GETs path and copies the answer to w.
func (b *bao) stream(path string, w io.Writer) error {
	req, err := http.NewRequest(http.MethodGet, b.base+"/v1/"+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Vault-Token", b.token)
	resp, err := b.hc.Do(req)
	if err != nil {
		return fmt.Errorf("openbao GET %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &apiError{http.MethodGet, path, resp.StatusCode, string(data)}
	}
	if _, err := io.Copy(w, resp.Body); err != nil {
		return fmt.Errorf("openbao GET %s: %w", path, err)
	}
	return nil
}

// generateRoot makes a root token from the Shamir unseal keys by the one-time-password
// flow, which OpenBao 2.3 serves without a token. The token is the decoded answer XOR the
// one-time password.
func (b *bao) generateRoot(keys []string) (string, error) {
	_ = b.do(http.MethodDelete, "sys/generate-root/attempt", nil, nil)
	var start struct {
		Nonce string `json:"nonce"`
		OTP   string `json:"otp"`
	}
	if err := b.do(http.MethodPut, "sys/generate-root/attempt", map[string]any{}, &start); err != nil {
		return "", err
	}
	if start.Nonce == "" || start.OTP == "" {
		return "", errors.New("openbao started no generate-root attempt with a one-time password")
	}
	for _, k := range keys {
		var up struct {
			Complete     bool   `json:"complete"`
			EncodedToken string `json:"encoded_token"`
		}
		if err := b.do(http.MethodPut, "sys/generate-root/update", map[string]string{"key": k, "nonce": start.Nonce}, &up); err != nil {
			return "", err
		}
		if !up.Complete {
			continue
		}
		enc, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(up.EncodedToken, "="))
		if err != nil {
			return "", fmt.Errorf("encoded root token is not base64: %w", err)
		}
		if len(enc) != len(start.OTP) {
			return "", fmt.Errorf("encoded root token has %d bytes, the one-time password %d", len(enc), len(start.OTP))
		}
		tok := make([]byte, len(enc))
		for i := range enc {
			tok[i] = enc[i] ^ start.OTP[i]
		}
		return string(tok), nil
	}
	_ = b.do(http.MethodDelete, "sys/generate-root/attempt", nil, nil)
	return "", fmt.Errorf("the %d unseal keys of the Secret did not complete the generate-root attempt", len(keys))
}

// lookupTTL returns the seconds the token has left; 0 is a token without expiry.
func (b *bao) lookupTTL() (int64, error) {
	var out struct {
		Data struct {
			TTL json.Number `json:"ttl"`
		} `json:"data"`
	}
	if err := b.do(http.MethodGet, "auth/token/lookup-self", nil, &out); err != nil {
		return 0, err
	}
	return out.Data.TTL.Int64()
}

// createOrphan makes an orphan token with the root policy that expires after ttl.
func (b *bao) createOrphan(ttl string) (string, error) {
	var out struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	body := map[string]any{"policies": []string{"root"}, "ttl": ttl, "renewable": false, "display_name": "sec-170-migrate"}
	if err := b.do(http.MethodPost, "auth/token/create-orphan", body, &out); err != nil {
		return "", err
	}
	if out.Auth.ClientToken == "" {
		return "", errors.New("openbao returned no client token")
	}
	return out.Auth.ClientToken, nil
}

func (b *bao) revokeSelf() error {
	return b.do(http.MethodPost, "auth/token/revoke-self", nil, nil)
}

// putPolicy writes the ACL policy and reads it back.
func (b *bao) putPolicy(name, text string) error {
	if err := b.do(http.MethodPut, "sys/policies/acl/"+name, map[string]string{"policy": text}, nil); err != nil {
		return err
	}
	var out struct {
		Data struct {
			Policy string `json:"policy"`
		} `json:"data"`
	}
	if err := b.do(http.MethodGet, "sys/policies/acl/"+name, nil, &out); err != nil {
		return err
	}
	if out.Data.Policy != text {
		return fmt.Errorf("policy %s reads back with other text", name)
	}
	return nil
}

func (b *bao) list(path string) ([]string, error) {
	var out struct {
		Data struct {
			Keys []string `json:"keys"`
		} `json:"data"`
	}
	if err := b.do("LIST", path, nil, &out); err != nil {
		return nil, err
	}
	return out.Data.Keys, nil
}

// kvKeys lists the keys of the KV version 2 mount at depth 2: the entries of the mount and
// of each folder at its top. A mount without keys answers 404 and is empty.
func (b *bao) kvKeys(mount string) ([]string, error) {
	set := map[string]bool{}
	top, err := b.list(mount + "/metadata/")
	if isNotFound(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	for _, k := range top {
		set[k] = true
		if !strings.HasSuffix(k, "/") {
			continue
		}
		sub, err := b.list(mount + "/metadata/" + k)
		if isNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, s := range sub {
			set[k+s] = true
		}
	}
	return kvKeySet(set), nil
}

// unsealMigrate feeds the Shamir keys to a server that starts under its new seal, with
// migrate set, until it is unsealed.
func (b *bao) unsealMigrate(keys []string) error {
	for _, k := range keys {
		var out struct {
			Sealed bool `json:"sealed"`
		}
		if err := b.do(http.MethodPut, "sys/unseal", map[string]any{"key": k, "migrate": true}, &out); err != nil {
			return err
		}
		if !out.Sealed {
			return nil
		}
	}
	return fmt.Errorf("the %d unseal keys of the Secret did not unseal the server for migration", len(keys))
}

// rotation is a recovery-key rotation as OpenBao 2.7 reports it. Every answer of
// sys/rotate/recovery/* carries its fields under "data" (api/sys_rotate.go of the release).
type rotation struct {
	Started           bool     `json:"started"`
	Complete          bool     `json:"complete"`
	Nonce             string   `json:"nonce"`
	VerificationNonce string   `json:"verification_nonce"`
	Keys              []string `json:"keys_base64"`
}

func (b *bao) rotateCall(method, path string, body any) (rotation, error) {
	var out struct {
		Data rotation `json:"data"`
	}
	err := b.do(method, "sys/rotate/recovery/"+path, body, &out)
	return out.Data, err
}

// rotateStatus reads the rotation in progress, if any.
func (b *bao) rotateStatus() (rotation, error) { return b.rotateCall(http.MethodGet, "init", nil) }

// rotateCancel drops the rotation in progress; the recovery key in force stays valid.
func (b *bao) rotateCancel() error {
	return b.do(http.MethodDelete, "sys/rotate/recovery/init", nil, nil)
}

// rotateStart starts a rotation to one new recovery key, encrypted to the PGP public key pgp
// (base64 of the binary key), with require_verification: OpenBao keeps the key in force until
// the new key is presented back to sys/rotate/recovery/verify. It presents keys, the keys in
// force, and returns the encrypted new key and the nonce of the verification.
func (b *bao) rotateStart(keys []string, pgp string) (rotation, error) {
	body := map[string]any{"secret_shares": 1, "secret_threshold": 1, "pgp_keys": []string{pgp}, "require_verification": true}
	st, err := b.rotateCall(http.MethodPost, "init", body)
	if err != nil {
		return rotation{}, err
	}
	if st.Nonce == "" {
		return rotation{}, errors.New("openbao started no recovery-key rotation")
	}
	for _, k := range keys {
		up, err := b.rotateCall(http.MethodPost, "update", map[string]string{"key": k, "nonce": st.Nonce})
		if err != nil {
			return rotation{}, err
		}
		if !up.Complete {
			continue
		}
		if len(up.Keys) != 1 {
			return rotation{}, fmt.Errorf("the rotation returned %d recovery keys, not 1", len(up.Keys))
		}
		if up.VerificationNonce == "" {
			return rotation{}, errors.New("the rotation asks no verification, so the key in force would be gone before the new key is proved")
		}
		return up, nil
	}
	return rotation{}, fmt.Errorf("the %d keys did not complete the recovery-key rotation", len(keys))
}

// rotateVerify presents the new key, decrypted (hex, as OpenBao encrypts it), to the
// verification; when OpenBao accepts it the new key replaces the one in force.
func (b *bao) rotateVerify(key, nonce string) error {
	up, err := b.rotateCall(http.MethodPost, "verify", map[string]string{"key": key, "nonce": nonce})
	if err != nil {
		return err
	}
	if !up.Complete {
		return errors.New("the verification of the new recovery key did not complete")
	}
	return nil
}

func isRefusedKey(err error) bool {
	return err != nil && strings.Contains(err.Error(), "recovery key verification failed")
}
