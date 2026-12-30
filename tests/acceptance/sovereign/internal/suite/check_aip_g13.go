package suite

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check AIP-G13, the simulation credential route of catalyst-api (AIP-160,
// products/catalyst/bootstrap/api/internal/modelsim), called with the run's
// console session (the Sovereign's owner, a sovereign-admin):
//  1. GET /api/v1/sovereign/simulation-credential answers 200 with
//     stored.version, a whole number of 0 or more (0: OpenBao holds no
//     document yet), and axon.state, one of the five states of Axon's
//     credential owner (aipG06States). The route answers 200 only when it read
//     both the OpenBao metadata and Axon's GET /stats, so the answer reports
//     that the simulation back end is installed and the state of its
//     credential.
//  2. PUT of the same path with the body {} answers 422 with the error
//     not-a-credential-document: what is not a credential document is refused
//     before anything is sent to OpenBao.
//  3. In every region of the run, no Secret of any namespace has a data key
//     document whose value is a credential document (aipG13IsDocument): the
//     document rests in OpenBao only. A region that lists no Secret at all
//     fails, because its scan would prove nothing.
//
// The check sends no credential document, so it writes nothing. It records
// codes, the version, the state, counts and names; never a value of a Secret.
const (
	aipG13ID    = "AIP-G13"
	aipG13Route = "/api/v1/sovereign/simulation-credential"
	aipG13Key   = "document"
	// aipG13Refusal is the error code of the route for a body that is not a credential document.
	aipG13Refusal = "not-a-credential-document"
)

type aipG13Check struct {
	kubectl kubectlFunc
}

func init() { RegisterCheck(aipG13Check{kubectl: kube.Region.Run}) }

func (aipG13Check) ID() string { return aipG13ID }

func (c aipG13Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if cc.API == nil || cc.API.Base == "" {
		return errors.New("the run has no console address")
	}
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	n := 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, aipG13ID, n, name, fn)
	}
	step("GET "+aipG13Route+" answers 200 with the stored version and one of the five credential states of Axon", func(ev Evidence) error {
		res, err := cc.API.Do(ctx, http.MethodGet, aipG13Route, nil)
		if err != nil {
			return err
		}
		ev["status"] = res.Status
		version, state, err := aipG13Status(res)
		ev["stored_version"], ev["credential_state"] = version, state
		return err
	})
	step("PUT "+aipG13Route+" with the body {} answers 422 "+aipG13Refusal, func(ev Evidence) error {
		res, err := cc.API.Do(ctx, http.MethodPut, aipG13Route, map[string]any{})
		if err != nil {
			return err
		}
		code := aipG13Error(res.Body)
		ev["status"], ev["error"] = res.Status, code
		if res.Status != http.StatusUnprocessableEntity || code != aipG13Refusal {
			return fmt.Errorf("PUT %s with {} answered %d %q, want 422 %q: %s", aipG13Route, res.Status, code, aipG13Refusal, api.Snippet(res.Body))
		}
		return nil
	})
	for _, region := range cc.Regions {
		step("no Secret of any namespace of region "+region.ID+" has a data key "+aipG13Key+" that holds a credential document", func(ev Evidence) error {
			ev["region"] = region.ID
			out, err := c.kubectl(region, ctx, nil, "get", "secret", "--all-namespaces", "-o", "json")
			if err != nil {
				return err
			}
			var l kube.List
			if err := json.Unmarshal(out, &l); err != nil {
				return fmt.Errorf("[%s] the Secrets are not JSON: %v", region.ID, err)
			}
			held := aipG13Holders(l.Items)
			ev["secrets"], ev["holding"] = len(l.Items), held
			switch {
			case len(l.Items) == 0:
				return fmt.Errorf("[%s] the region lists no Secret at all, so the scan proves nothing", region.ID)
			case len(held) > 0:
				return fmt.Errorf("[%s] the credential document rests in a Secret object: %s", region.ID, strings.Join(held, ", "))
			}
			return nil
		})
	}
	return nil
}

// aipG13Status returns stored.version and axon.state of an answer of the GET,
// and an error unless the answer is 200, the version a whole number of 0 or
// more and the state one of aipG06States.
func aipG13Status(res *api.Response) (int64, string, error) {
	if res.Status != http.StatusOK {
		return 0, "", fmt.Errorf("GET %s answered %d %q, want 200: %s", aipG13Route, res.Status, aipG13Error(res.Body), api.Snippet(res.Body))
	}
	var st struct {
		Stored *struct {
			Version *json.Number `json:"version"`
		} `json:"stored"`
		Axon *struct {
			State *string `json:"state"`
		} `json:"axon"`
	}
	if err := json.Unmarshal(res.Body, &st); err != nil {
		return 0, "", fmt.Errorf("the answer of GET %s is not JSON: %v", aipG13Route, err)
	}
	if st.Stored == nil || st.Stored.Version == nil {
		return 0, "", fmt.Errorf("the answer of GET %s has no stored.version", aipG13Route)
	}
	version, err := strconv.ParseInt(st.Stored.Version.String(), 10, 64)
	if err != nil || version < 0 {
		return 0, "", fmt.Errorf("the answer of GET %s has stored.version %s, want a whole number of 0 or more", aipG13Route, st.Stored.Version)
	}
	if st.Axon == nil || st.Axon.State == nil {
		return version, "", fmt.Errorf("the answer of GET %s has no axon.state", aipG13Route)
	}
	state := *st.Axon.State
	if !slices.Contains(aipG06States, state) {
		return version, state, fmt.Errorf("GET %s reports the credential state %q, want one of %s", aipG13Route, state, strings.Join(aipG06States, ", "))
	}
	return version, state, nil
}

// aipG13Error is the error code of an answer body {"error": ...}; empty when there is none.
func aipG13Error(body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	return e.Error
}

// aipG13Holders names, as <namespace>/<Secret> in order, every Secret whose
// data key aipG13Key decodes to a credential document.
func aipG13Holders(secrets []kube.Object) []string {
	out := []string{}
	for _, s := range secrets {
		v, ok := s.Get("data", aipG13Key).(string)
		if !ok {
			continue
		}
		if b, err := base64.StdEncoding.DecodeString(v); err == nil && aipG13IsDocument(b) {
			out = append(out, s.Namespace()+"/"+s.Name())
		}
	}
	sort.Strings(out)
	return out
}

// aipG13IsDocument tells a credential document by the rule of the route
// (modelsim.Document): a JSON object that has the member apiKey, here
// whatever is in it, since a malformed one may hold a key all the same, or
// at least one member that is an
// object whose accessToken and refreshToken are non-empty strings and whose
// expiresAt is a whole number of milliseconds above zero, with these exact
// names. The member's name is not written here (guard G2 of
// scripts/check-agent-plane.py holds it to the one reader of the document).
func aipG13IsDocument(b []byte) bool {
	var root map[string]json.RawMessage
	if json.Unmarshal(b, &root) != nil {
		return false
	}
	if _, ok := root["apiKey"]; ok {
		return true
	}
	for _, member := range root {
		var login map[string]json.RawMessage // exact names: encoding/json matches struct fields in any case
		var access, refresh string
		if json.Unmarshal(member, &login) != nil || json.Unmarshal(login["accessToken"], &access) != nil ||
			json.Unmarshal(login["refreshToken"], &refresh) != nil || access == "" || refresh == "" {
			continue
		}
		if n, err := strconv.ParseInt(string(login["expiresAt"]), 10, 64); err == nil && n > 0 {
			return true
		}
	}
	return false
}
