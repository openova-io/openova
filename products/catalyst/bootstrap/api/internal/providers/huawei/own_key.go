// own_key.go: providers.OwnKeyCandidate of this adapter, the permanent access
// keys of the user a key belongs to, as the vendor's public cloud documents them
// (IAM API Reference, "Access Key Management": "Listing Permanent Access Keys",
// "Querying a Permanent Access Key", "Creating a Permanent Access Key",
// "Modifying a Permanent Access Key", "Deleting a Permanent Access Key").
//
// Nobody ran them on the cloud that this pack is measured on, so the adapter is
// no providers.OwnKeyManager and the pack says ownKey.api: none. The one caller
// is the measurement (sovereign-ops measure-cloud-key), with two keys made for it.
// When it has ended well, the adapter takes these methods as its own.
//
// The address is the identity address of the installation, the credential key
// cloud_auth_url (its spec.api.authURL). It is never guessed: every host name
// under the region resolves to one gateway, which answers a wrong one like a
// route that is not published (docs/ledger/plan/spikes/SOV-070.md).

package huawei

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.OwnKeyCandidate = (*Provider)(nil)

const (
	authURLKey = "cloud_auth_url"
	keysPath   = "/v3.0/OS-CREDENTIAL/credentials"

	// codeUnpublished is the gateway's error code of a route that it does not
	// publish.
	codeUnpublished = "APIGW.0101"

	keyActive   = "active"
	keyInactive = "inactive"
)

// answerCode is an error code that may stand in an answer to a caller.
var answerCode = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// OwnKeyCandidate implements providers.OwnKeyCandidate.
func (p *Provider) OwnKeyCandidate() providers.OwnKeyManager { return ownKeys{p} }

// OwnKeysPublished implements providers.OwnKeyCandidate: one signed read of the
// caller's keys at the identity address.
func (p *Provider) OwnKeysPublished(ctx context.Context, creds providers.ProviderCreds) (bool, string, error) {
	status, body, err := identityCall(ctx, creds, http.MethodGet, keysPath, nil)
	if err != nil {
		return false, "", err
	}
	answer := answerOf(status, body)
	switch {
	case status == http.StatusOK || status == http.StatusForbidden && answer != "403":
		return true, answer, nil
	case status == http.StatusNotFound && errorCode(body) == codeUnpublished:
		return false, answer, nil
	}
	return false, "", fmt.Errorf("huawei: the identity address answered %s, which does not say whether it publishes the keys of a caller", answer)
}

// ownKeys is the candidate. Its probe is the adapter's own.
type ownKeys struct{ *Provider }

// IdentityAddress implements providers.OwnKeyManager: the address that every call
// on a key goes to.
func (o ownKeys) IdentityAddress(creds providers.ProviderCreds) (string, error) {
	return identityRoot(creds)
}

// AnswerToCall implements providers.OwnKeyManager. The machines are the list of
// one server of the project, the storage is the list of the buckets.
func (o ownKeys) AnswerToCall(ctx context.Context, creds providers.ProviderCreds, call string) (bool, string, error) {
	switch call {
	case providers.CallIdentity:
		return o.AnswerToKey(ctx, creds)
	case providers.CallMachines, providers.CallStorage:
	default:
		return false, "", fmt.Errorf("huawei: %q is no kind of call", call)
	}
	hw, err := credsFromProviderCreds(creds)
	if err != nil {
		return false, "", err
	}
	if call == providers.CallStorage {
		_, err := listBuckets(ctx, httpClientFor(hw).Transport, hw, hw.Region)
		if err == nil {
			return true, "200", nil
		}
		var said minio.ErrorResponse
		if !errors.As(err, &said) || said.StatusCode == 0 {
			return false, "", fmt.Errorf("huawei: the object storage did not answer: %w", err)
		}
		answer := fmt.Sprint(said.StatusCode)
		if answerCode.MatchString(said.Code) {
			answer += " " + said.Code
		}
		return false, answer, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/v1/%s/cloudservers/detail?limit=1", endpointFor("ecs", hw.Region, hw.Domain), hw.ProjectID), nil)
	if err != nil {
		return false, "", fmt.Errorf("huawei: build the read of the machines: %w", err)
	}
	status, body, err := send(req, hw, nil)
	if err != nil {
		return false, "", err
	}
	return status == http.StatusOK, answerOf(status, body), nil
}

// AnswerToKey implements providers.OwnKeyManager with the request of ProbeKey.
func (o ownKeys) AnswerToKey(ctx context.Context, creds providers.ProviderCreds) (bool, string, error) {
	status, body, err := probe(ctx, creds)
	if err != nil {
		return false, "", err
	}
	return status == http.StatusOK, answerOf(status, body), nil
}

type permanentKey struct {
	User     string `json:"user_id"`
	Access   string `json:"access"`
	Secret   string `json:"secret"`
	Status   string `json:"status"`
	Created  string `json:"create_time"`
	LastUsed string `json:"last_use_time"`
}

// InspectOwnKeys implements providers.OwnKeyManager.
func (o ownKeys) InspectOwnKeys(ctx context.Context, creds providers.ProviderCreds) (providers.OwnKeys, error) {
	var list struct {
		Keys []permanentKey `json:"credentials"`
	}
	if err := keyCall(ctx, creds, http.MethodGet, keysPath, nil, &list); err != nil {
		return providers.OwnKeys{}, err
	}
	var got providers.OwnKeys
	signer := false
	for _, k := range list.Keys {
		if k.Access == "" || k.User == "" || k.Status != keyActive && k.Status != keyInactive {
			return providers.OwnKeys{}, fmt.Errorf("huawei: the list of access keys holds a key with the state %q or without a user", k.Status)
		}
		if got.User != "" && got.User != k.User {
			return providers.OwnKeys{}, errors.New("huawei: the list of access keys holds the keys of more than one user")
		}
		got.User = k.User
		signer = signer || k.Access == creds.Get("access_key")
		created, _ := time.Parse(time.RFC3339, k.Created)
		own := providers.OwnKey{ID: k.Access, Active: k.Status == keyActive, CreatedAt: created}
		own.LastUsedAt, own.LastUsedUnread = lastUse(ctx, creds, k.Access)
		got.Keys = append(got.Keys, own)
	}
	if !signer {
		return providers.OwnKeys{}, errors.New("huawei: the list of access keys does not hold the key that signed the call")
	}
	return got, nil
}

// lastUse reads when the key id was last used. The second value says why there
// is no time.
func lastUse(ctx context.Context, creds providers.ProviderCreds, id string) (time.Time, string) {
	var one struct {
		Key permanentKey `json:"credential"`
	}
	if err := keyCall(ctx, creds, http.MethodGet, keysPath+"/"+url.PathEscape(id), nil, &one); err != nil {
		return time.Time{}, err.Error()
	}
	if one.Key.Access != id {
		return time.Time{}, "the answer about the last use is not of this key"
	}
	if one.Key.LastUsed == "" {
		return time.Time{}, providers.NoUseReported
	}
	at, err := time.Parse(time.RFC3339, one.Key.LastUsed)
	if err != nil || at.IsZero() {
		return time.Time{}, "the cloud's time of last use cannot be read"
	}
	return at, ""
}

// MakeOwnKey implements providers.OwnKeyManager. The new key takes over every
// other credential field of creds.
func (o ownKeys) MakeOwnKey(ctx context.Context, creds providers.ProviderCreds) (providers.IdentityOutput, error) {
	// The call names the user, so the user of the signing key is read first.
	mine, err := o.InspectOwnKeys(ctx, creds)
	if err != nil {
		return providers.IdentityOutput{}, &providers.OwnKeyError{Kind: providers.OwnKeyNothingDone, Said: err.Error()}
	}
	var made struct {
		Key permanentKey `json:"credential"`
	}
	in := map[string]any{"credential": map[string]string{"user_id": mine.User}}
	if err := keyCall(ctx, creds, http.MethodPost, keysPath, in, &made); err != nil {
		return providers.IdentityOutput{}, err
	}
	out := providers.IdentityOutput{Identity: mine.User, KeyID: made.Key.Access, Creds: providers.ProviderCreds{Raw: map[string]string{}}}
	for k, v := range creds.Raw {
		out.Creds.Raw[k] = v
	}
	out.Creds.Raw["access_key"], out.Creds.Raw["secret_key"] = made.Key.Access, made.Key.Secret
	if made.Key.Access == "" || made.Key.Secret == "" {
		return out, errors.New("huawei: the call that makes a key answered no whole key; the user may hold a new one")
	}
	return out, nil
}

// DisableOwnKey implements providers.OwnKeyManager.
func (o ownKeys) DisableOwnKey(ctx context.Context, creds providers.ProviderCreds, keyID string) error {
	return changeKey(ctx, creds, http.MethodPut, keyID, keyInactive)
}

// EnableOwnKey implements providers.OwnKeyManager.
func (o ownKeys) EnableOwnKey(ctx context.Context, creds providers.ProviderCreds, keyID string) error {
	return changeKey(ctx, creds, http.MethodPut, keyID, keyActive)
}

// DeleteOwnKey implements providers.OwnKeyManager.
func (o ownKeys) DeleteOwnKey(ctx context.Context, creds providers.ProviderCreds, keyID string) error {
	return changeKey(ctx, creds, http.MethodDelete, keyID, "")
}

// changeKey sets the state of a key, or deletes it. It refuses the key that
// signs the call: nobody could then see what became of it.
func changeKey(ctx context.Context, creds providers.ProviderCreds, method, keyID, state string) error {
	id := strings.TrimSpace(keyID)
	if id == "" || id == strings.TrimSpace(creds.Get("access_key")) {
		return &providers.OwnKeyError{Kind: providers.OwnKeyNothingDone, Said: "a key is not changed with a call it signs itself"}
	}
	var in any
	if state != "" {
		in = map[string]any{"credential": map[string]string{"status": state}}
	}
	return keyCall(ctx, creds, method, keysPath+"/"+url.PathEscape(id), in, nil)
}

// keyCall is identityCall for an answer that is to be a success; out takes it.
func keyCall(ctx context.Context, creds providers.ProviderCreds, method, path string, in, out any) error {
	status, body, err := identityCall(ctx, creds, method, path, in)
	if err != nil {
		return err
	}
	if status < 200 || status > 299 {
		return answered(method, status, body)
	}
	if out != nil && json.Unmarshal(body, out) != nil {
		// The text of the answer stays out: it may hold a new key.
		return fmt.Errorf("huawei: the answer to %s of the access keys cannot be read", method)
	}
	return nil
}

// answered is the error of an answer that is no success: an *OwnKeyError when
// the service said with a code of its own that it did not do the call.
func answered(method string, status int, body []byte) error {
	code := errorCode(body)
	if code == "" || status < 400 || status > 499 {
		return fmt.Errorf("huawei: %s of the access keys was answered with status %d, which does not say what became of the call", method, status)
	}
	kind := providers.OwnKeyNothingDone
	switch {
	case status == http.StatusForbidden:
		kind = providers.OwnKeyRightMissing
	case status == http.StatusUnauthorized && code == codeRejected:
		kind = providers.OwnKeyRefused
	case status == http.StatusNotFound && code != codeUnpublished:
		kind = providers.OwnKeyGone
	}
	return &providers.OwnKeyError{Kind: kind, Said: fmt.Sprintf("huawei: %s of the access keys: %s (status %d)", method, code, status)}
}

// identityRoot is the identity address of the installation without its version:
// https, a lower-case host, no slash at the end. It is never guessed.
func identityRoot(creds providers.ProviderCreds) (string, error) {
	base, err := url.Parse(strings.TrimSpace(creds.Get(authURLKey)))
	if err != nil || base.Scheme != "https" || base.Host == "" {
		return "", fmt.Errorf("huawei: %s is no https address: it is the identity address of the installation, and none is guessed; the call is refused before any request", authURLKey)
	}
	path := strings.TrimSuffix(strings.TrimRight(base.Path, "/"), "/v3")
	return base.Scheme + "://" + strings.ToLower(base.Host) + strings.TrimRight(path, "/"), nil
}

// identityCall sends one signed call to the identity address and returns the
// status and the body of the answer. A call goes out once.
func identityCall(ctx context.Context, creds providers.ProviderCreds, method, path string, in any) (int, []byte, error) {
	hw, err := credsFromProviderCreds(creds)
	if err != nil {
		return 0, nil, err
	}
	root, err := identityRoot(creds)
	if err != nil {
		return 0, nil, err
	}
	// The keys belong to the user, not to a project.
	hw.ProjectID = ""
	var body []byte
	if in != nil {
		if body, err = json.Marshal(in); err != nil {
			return 0, nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, root+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, fmt.Errorf("huawei: build the request to the identity address: %w", err)
	}
	req.GetBody = nil
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return send(req, hw, body)
}

// send signs req and returns the status and the body of its answer.
func send(req *http.Request, hw hwCreds, body []byte) (int, []byte, error) {
	if _, err := signRequest(req, hw, body); err != nil {
		return 0, nil, fmt.Errorf("huawei: sign the request: %w", err)
	}
	resp, err := httpClientFor(hw).Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("huawei: no answer: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, fmt.Errorf("huawei: read the answer of status %d: %w", resp.StatusCode, err)
	}
	return resp.StatusCode, got, nil
}

// errorCode is the error code in an answer of the gateway or of the identity
// service, "" when there is none.
func errorCode(body []byte) string {
	var e struct {
		Code  string `json:"error_code"`
		Error struct {
			Code any `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil {
		return ""
	}
	code := e.Code
	if inner, ok := e.Error.Code.(string); ok && code == "" {
		code = inner
	}
	if !answerCode.MatchString(code) {
		return ""
	}
	return code
}

// answerOf is the answer in the cloud's own words: the status, and its code.
func answerOf(status int, body []byte) string {
	answer := fmt.Sprint(status)
	if code := errorCode(body); code != "" && status != http.StatusOK {
		answer += " " + code
	}
	return answer
}
