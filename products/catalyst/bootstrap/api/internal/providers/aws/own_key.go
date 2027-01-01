// own_key.go: providers.OwnKeyManager of this adapter, the access keys of the
// user a supplied key belongs to. Every call on a key is one signed POST to the identity
// service and names no user, so the service itself takes the user of the key
// that signs: a key of another user is answered with NoSuchEntity.
//
// An answer counts as "nothing was changed" only when the service said so with
// an error code of its own and a status 4xx. No answer, a status 5xx and an
// answer that cannot be read leave it open, and nothing is sent twice.

package aws

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.OwnKeyManager = (*Provider)(nil)

// The identity service has one endpoint for every region.
const (
	iamEndpoint = "https://iam.amazonaws.com"
	iamService  = "iam"
	iamVersion  = "2010-05-08"
)

// The object storage answers the list of a user's buckets at its global endpoint,
// signed for the region that endpoint stands in (stsRegion).
const s3Endpoint = "https://s3.amazonaws.com"

// The two states of an access key.
const (
	keyActive   = "Active"
	keyInactive = "Inactive"
)

// answerCode is an error code that may stand in an answer to a caller.
var answerCode = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// IdentityAddress implements providers.OwnKeyManager: the one address of the
// identity service, for every key.
func (p *Provider) IdentityAddress(creds providers.ProviderCreds) (string, error) {
	if _, err := credentialsOf(creds); err != nil {
		return "", err
	}
	return iamEndpoint, nil
}

// AnswerToCall implements providers.OwnKeyManager. The machines are the list of
// the regions at the compute service, the storage is the list of the buckets.
func (p *Provider) AnswerToCall(ctx context.Context, creds providers.ProviderCreds, call string) (bool, string, error) {
	var base, service string
	switch call {
	case providers.CallIdentity:
		return p.AnswerToKey(ctx, creds)
	case providers.CallMachines:
		base, service = p.ec2(stsRegion)+"/", ec2Service
	case providers.CallStorage:
		base, service = p.s3()+"/", s3Service
	default:
		return false, "", fmt.Errorf("aws: %q is no kind of call", call)
	}
	c, err := credentialsOf(creds)
	if err != nil {
		return false, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base, nil)
	if err != nil {
		return false, "", fmt.Errorf("aws: build the call of the kind %s: %w", call, err)
	}
	if service == ec2Service {
		req.URL.RawQuery = canonicalQuery(url.Values{"Action": {"DescribeRegions"}, "Version": {ec2Version}}.Encode())
	} else {
		// The storage takes only a request that names the hash of its body.
		req.Header.Set("X-Amz-Content-Sha256", hexSHA256(nil))
	}
	if _, err := sign(req, nil, c, stsRegion, service, p.now()); err != nil {
		return false, "", err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return false, "", fmt.Errorf("aws: the call of the kind %s was not answered: %w", call, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	if err != nil {
		return false, "", fmt.Errorf("aws: the answer to the call of the kind %s cannot be read: %w", call, err)
	}
	return resp.StatusCode == http.StatusOK, answerOf(resp.StatusCode, body), nil
}

// answerOf is the answer in the cloud's own words: the status, and the code of an
// error, which each of the services puts at a place of its own.
func answerOf(status int, body []byte) string {
	answer := fmt.Sprint(status)
	if status == http.StatusOK {
		return answer
	}
	var fault struct {
		Identity string `xml:"Error>Code"`
		Machines string `xml:"Errors>Error>Code"`
		Storage  string `xml:"Code"`
	}
	if xml.Unmarshal(body, &fault) != nil {
		return answer
	}
	if code := fault.Identity + fault.Machines + fault.Storage; answerCode.MatchString(code) {
		answer += " " + code
	}
	return answer
}

// AnswerToKey implements providers.OwnKeyManager with the request of ProbeKey.
func (p *Provider) AnswerToKey(ctx context.Context, creds providers.ProviderCreds) (bool, string, error) {
	status, body, _, err := p.callerIdentity(ctx, creds)
	if err != nil {
		return false, "", err
	}
	return status == http.StatusOK, answerOf(status, body), nil
}

// InspectOwnKeys implements providers.OwnKeyManager.
func (p *Provider) InspectOwnKeys(ctx context.Context, creds providers.ProviderCreds) (providers.OwnKeys, error) {
	user, err := p.callerUser(ctx, creds)
	if err != nil {
		return providers.OwnKeys{}, err
	}
	keys, err := p.listKeys(ctx, creds, nil)
	if err != nil {
		return providers.OwnKeys{}, err
	}
	if len(keys) == 0 {
		return providers.OwnKeys{}, errors.New("aws: ListAccessKeys answered no key, though a key of the user signed the call")
	}
	return providers.OwnKeys{User: user, Keys: keys}, nil
}

// listKeys lists the keys of the user that args names, or of the user that
// signs, each with its last use.
func (p *Provider) listKeys(ctx context.Context, creds providers.ProviderCreds, args url.Values) ([]providers.OwnKey, error) {
	var got []providers.OwnKey
	marker := ""
	for page := 0; ; page++ {
		if page == maxPages {
			return nil, fmt.Errorf("aws: the list of access keys has more than %d pages", maxPages)
		}
		q := url.Values{}
		for k, v := range args {
			q[k] = v
		}
		if marker != "" {
			q.Set("Marker", marker)
		}
		var list struct {
			XMLName xml.Name `xml:"ListAccessKeysResponse"`
			Keys    []struct {
				ID      string `xml:"AccessKeyId"`
				Status  string `xml:"Status"`
				Created string `xml:"CreateDate"`
			} `xml:"ListAccessKeysResult>AccessKeyMetadata>member"`
			Truncated bool   `xml:"ListAccessKeysResult>IsTruncated"`
			Marker    string `xml:"ListAccessKeysResult>Marker"`
		}
		if err := p.iamCall(ctx, creds, "ListAccessKeys", q, &list); err != nil {
			return nil, err
		}
		for _, k := range list.Keys {
			if k.ID == "" || (k.Status != keyActive && k.Status != keyInactive) {
				return nil, fmt.Errorf("aws: ListAccessKeys answered a key with the state %q, which is not known", k.Status)
			}
			created, _ := time.Parse(time.RFC3339, k.Created)
			own := providers.OwnKey{ID: k.ID, Active: k.Status == keyActive, CreatedAt: created}
			own.LastUsedAt, own.LastUsedUnread = p.lastUse(ctx, creds, k.ID)
			got = append(got, own)
		}
		if !list.Truncated {
			break
		}
		if list.Marker == "" || list.Marker == marker {
			return nil, errors.New("aws: ListAccessKeys answered a list that is cut off without the place where it goes on")
		}
		marker = list.Marker
	}
	return got, nil
}

// callerUser is the user that signs with creds. Neither the root of the account
// nor a session has access keys that this adapter may work on.
func (p *Provider) callerUser(ctx context.Context, creds providers.ProviderCreds) (string, error) {
	status, body, _, err := p.callerIdentity(ctx, creds)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", answered("GetCallerIdentity", status, body)
	}
	var who struct {
		Arn string `xml:"GetCallerIdentityResult>Arn"`
	}
	if err := xml.Unmarshal(body, &who); err != nil {
		return "", fmt.Errorf("aws: the answer to GetCallerIdentity cannot be read: %w", err)
	}
	// arn:<partition>:iam::<account>:user/<path><name>
	part := strings.SplitN(who.Arn, ":", 6)
	if len(part) != 6 {
		return "", errors.New("aws: GetCallerIdentity answered no identity")
	}
	if part[2] == iamService && strings.HasPrefix(part[5], "user/") {
		name := part[5][strings.LastIndex(part[5], "/")+1:]
		if name != "" {
			return name, nil
		}
	}
	kind, _, _ := strings.Cut(part[5], "/")
	return "", &providers.OwnKeyError{Kind: providers.OwnKeyUnsuitable, Said: "the key belongs to " + kind + ", not to a user"}
}

// lastUse reads when the key id was last used. The second value says why there
// is no time; a key the service has no use of is such a case.
func (p *Provider) lastUse(ctx context.Context, creds providers.ProviderCreds, id string) (time.Time, string) {
	var used struct {
		XMLName xml.Name `xml:"GetAccessKeyLastUsedResponse"`
		Use     *struct {
			At string `xml:"LastUsedDate"`
		} `xml:"GetAccessKeyLastUsedResult>AccessKeyLastUsed"`
	}
	if err := p.iamCall(ctx, creds, "GetAccessKeyLastUsed", url.Values{"AccessKeyId": {id}}, &used); err != nil {
		return time.Time{}, err.Error()
	}
	if used.Use == nil {
		return time.Time{}, "the cloud's answer about the last use cannot be read"
	}
	if used.Use.At == "" {
		return time.Time{}, providers.NoUseReported
	}
	at, err := time.Parse(time.RFC3339, used.Use.At)
	if err != nil || at.IsZero() {
		return time.Time{}, "the cloud's time of last use cannot be read"
	}
	return at, ""
}

// MakeOwnKey implements providers.OwnKeyManager. The new key takes over every
// other credential field of creds.
func (p *Provider) MakeOwnKey(ctx context.Context, creds providers.ProviderCreds) (providers.IdentityOutput, error) {
	var made struct {
		XMLName xml.Name `xml:"CreateAccessKeyResponse"`
		User    string   `xml:"CreateAccessKeyResult>AccessKey>UserName"`
		ID      string   `xml:"CreateAccessKeyResult>AccessKey>AccessKeyId"`
		Secret  string   `xml:"CreateAccessKeyResult>AccessKey>SecretAccessKey"`
	}
	if err := p.iamCall(ctx, creds, "CreateAccessKey", nil, &made); err != nil {
		return providers.IdentityOutput{}, err
	}
	out := providers.IdentityOutput{Identity: made.User, KeyID: made.ID, Creds: providers.ProviderCreds{Raw: map[string]string{}}}
	for k, v := range creds.Raw {
		out.Creds.Raw[k] = v
	}
	out.Creds.Raw[credAccessKey], out.Creds.Raw[credSecretKey] = made.ID, made.Secret
	if made.ID == "" || made.Secret == "" {
		return out, errors.New("aws: CreateAccessKey answered no whole key; the user may hold a new one")
	}
	return out, nil
}

// DisableOwnKey implements providers.OwnKeyManager.
func (p *Provider) DisableOwnKey(ctx context.Context, creds providers.ProviderCreds, keyID string) error {
	return p.setState(ctx, creds, keyID, keyInactive)
}

// EnableOwnKey implements providers.OwnKeyManager.
func (p *Provider) EnableOwnKey(ctx context.Context, creds providers.ProviderCreds, keyID string) error {
	return p.setState(ctx, creds, keyID, keyActive)
}

func (p *Provider) setState(ctx context.Context, creds providers.ProviderCreds, keyID, state string) error {
	if state == keyInactive {
		if err := notTheSigner(creds, keyID, "switched off"); err != nil {
			return err
		}
	}
	return p.iamCall(ctx, creds, "UpdateAccessKey", url.Values{"AccessKeyId": {keyID}, "Status": {state}}, nil)
}

// DeleteOwnKey implements providers.OwnKeyManager.
func (p *Provider) DeleteOwnKey(ctx context.Context, creds providers.ProviderCreds, keyID string) error {
	if err := notTheSigner(creds, keyID, "deleted"); err != nil {
		return err
	}
	return p.iamCall(ctx, creds, "DeleteAccessKey", url.Values{"AccessKeyId": {keyID}}, nil)
}

// notTheSigner refuses to end the key that signs the call: nobody could then
// switch it on again or see what became of it.
func notTheSigner(creds providers.ProviderCreds, keyID, what string) error {
	c, err := credentialsOf(creds)
	if err != nil {
		return err
	}
	if id := strings.TrimSpace(keyID); id == "" || id == c.accessKey {
		return &providers.OwnKeyError{Kind: providers.OwnKeyNothingDone, Said: "a key is not " + what + " with a call it signs itself"}
	}
	return nil
}

// iamCall sends one action of the identity service, signed with creds, and
// decodes its answer into out.
func (p *Provider) iamCall(ctx context.Context, creds providers.ProviderCreds, action string, args url.Values, out any) error {
	c, err := credentialsOf(creds)
	if err != nil {
		return &providers.OwnKeyError{Kind: providers.OwnKeyNothingDone, Said: err.Error()}
	}
	q := url.Values{"Action": {action}, "Version": {iamVersion}}
	for k, v := range args {
		q[k] = v
	}
	form := q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.iam()+"/", strings.NewReader(form))
	if err != nil {
		return fmt.Errorf("aws: build the request %s: %w", action, err)
	}
	// The body is not offered for a second sending: the calls that change a key
	// go out once.
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	if _, err := sign(req, []byte(form), c, stsRegion, iamService, p.now()); err != nil {
		return err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("aws: the identity service did not answer %s: %w", action, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("aws: the answer to %s cannot be read: %w", action, err)
	}
	if resp.StatusCode != http.StatusOK {
		return answered(action, resp.StatusCode, body)
	}
	if out == nil {
		return nil
	}
	if err := xml.Unmarshal(body, out); err != nil {
		// The text of the answer stays out: it may hold a new key.
		return fmt.Errorf("aws: the answer to %s cannot be read", action)
	}
	return nil
}

// answered is the error of an answer that is not 200: an *OwnKeyError when the
// service said with a code of its own that it did not do the call.
func answered(action string, status int, body []byte) error {
	var fault struct {
		XMLName xml.Name `xml:"ErrorResponse"`
		Code    string   `xml:"Error>Code"`
		Message string   `xml:"Error>Message"`
	}
	if err := xml.Unmarshal(body, &fault); err != nil || fault.Code == "" || status < 400 || status > 499 {
		return fmt.Errorf("aws: %s was answered with status %d, which does not say what became of the call", action, status)
	}
	kind := providers.OwnKeyNothingDone
	switch fault.Code {
	case "AccessDenied", "AccessDeniedException", "UnauthorizedOperation":
		kind = providers.OwnKeyRightMissing
	case "LimitExceeded":
		kind = providers.OwnKeyLimitReached
	case "NoSuchEntity":
		kind = providers.OwnKeyGone
	case deadKeyCode:
		kind = providers.OwnKeyRefused
	}
	return &providers.OwnKeyError{Kind: kind, Said: fmt.Sprintf("aws: %s: %s (status %d): %s", action, fault.Code, status, snippet([]byte(fault.Message)))}
}
