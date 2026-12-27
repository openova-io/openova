package suite

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/modelcontract"
)

// Check AIP-G18, Virtual keys (AIP-270): the virtual-key routes of catalyst-api
// (products/catalyst/bootstrap/api/internal/modelkeys) and the key policy of the
// model gateway (platform/model-gateway/chart/templates/policies.yaml), against
// docs/contracts/model-contract.md sections 1.1 and 3. In the first region, the
// one of the gateway and of the registry, the check creates a namespace
// aip-g18-<run> with the service account aip-g18-reader; the namespace's name is
// the Organization the key is issued for (the route does not look the
// Organization up, as the agent-token route does not). With the run's console
// session (the owner, a sovereign-admin) its steps prove, in this order, after
// the step that creates the namespace, the clauses:
//
//  1. POST /api/v1/organizations/<ns>/model-keys {"name":"gate"} answers 202
//     with changeId and id (26 characters each), name gate and secretPath
//     mounted/data/<ns>/shared/model-key-gate/e1, and no part of the answer
//     starts with ovk_: no route returns the plaintext;
//  2. OpenBao holds the key there: in an OpenBao server pod a token of
//     aip-g18-reader (audience openbao) logs in with role workload and reads the
//     field key, ovk_ and 40 characters of base32. The check keeps it in memory;
//     the evidence holds its SHA-256 only;
//  3. within aipG18Live.apply the ConfigMap model-keys-<ns> of namespace
//     model-gateway carries the change-id annotation of clause 1, the label
//     agentgateway.dev/apikey=true and exactly one data entry, gate, whose
//     keyHash is sha256: and the hex of the SHA-256 of the key read in clause 2 and
//     whose metadata is organization <ns>, name gate and the id of clause 1 (with one step per region for clause 4);
//  4. no Secret of any namespace of any region holds the key in a data value
//     (a region that lists no Secret value fails: its scan proves nothing);
//  5. within aipG18Live.gateway of clause 3 a call of the alias conformance-echo
//     with Authorization: Bearer <key> answers 200, and the one meter entry of
//     its request names Organization <ns>, principal kind application and
//     principal gate, and is published with the measures of the answer's usage,
//     its event naming Organization <ns> (the usage event of the request);
//  6. DELETE /api/v1/organizations/<ns>/model-keys/gate answers 202 with a changeId;
//  7. within aipG18Live.apply the ConfigMap model-keys-<ns> is gone (its last
//     entry left);
//  8. within aipG18Live.gateway (60 seconds) of clause 7 the same call answers 401;
//  9. OpenBao holds no value at the path of clause 1;
//  10. a call of the alias conformance-echo without an Authorization header
//     answers 401, and no meter pod holds an entry of its request;
//  11. a call with Authorization: Bearer and a well-formed agent token of the
//     console's issuer, audience model-gateway and Organization <ns> whose
//     signature no key of catalyst-api made answers 401, and no meter pod holds
//     an entry of its request.
//
// Clauses 10 and 11 need only the gateway and run whatever clauses 1 to 9
// gave: a request without a valid credential is refused before any meter
// (templates/policies.yaml, model-auth). Each sends its own x-request-id,
// which the gateway keeps, so an entry of it in a meter would be found.
//
// At the end the key is deleted when clause 1 issued it and clause 6 did not delete
// it, and the namespace is deleted, also when a step failed. A request that the
// gateway answers 401 while the registry change travels to it is not a failure
// of clause 5 or 8 until their time has passed; the evidence counts them.
const (
	aipG18ID     = "AIP-G18"
	aipG18Name   = "gate"           // the key name
	aipG18Reader = "aip-g18-reader" // the service account that reads the key as role workload
	aipG18Label  = "agentgateway.dev/apikey"
	aipG18Change = "catalyst.openova.io/change-id"
)

var aipG18KeyRE = regexp.MustCompile(`^ovk_[A-Z2-7]{40}$`)

// aipG18Script runs in an OpenBao server pod as `sh -s`, after the assignments
// jwt and path. It prints name=value words; the key only as key=, which the
// check never records.
const aipG18Script = `token=$(bao write -field=token auth/kubernetes/login role=workload jwt="$jwt" 2>/dev/null) || token=""
if [ -z "$token" ]; then
	echo login=failed
	exit 0
fi
echo login=ok
export BAO_TOKEN="$token"
if out=$(bao kv get -mount=mounted -field=key "$path" 2>&1); then
	echo result=ok
	echo "key=$out"
else
	case "$out" in
	*"No value found"*) echo result=absent ;;
	*"Code: 403"*) echo result=denied ;;
	*) echo result=error ;;
	esac
fi
if bao token revoke -self >/dev/null 2>&1; then echo revoked=yes; else echo revoked=no; fi
`

// modelForwardFunc starts a port forward to port of target (service/<name> or pod/<name>) in the
// namespace model-gateway and returns the local address and the function that stops it.
type modelForwardFunc func(ctx context.Context, region kube.Region, target string, port int) (string, func(), error)

type aipG18Check struct {
	kubectl               kubectlFunc
	forward               modelForwardFunc
	apply, gateway, every time.Duration // the registry change, the gateway's take-up, the pause between two reads
}

// aipG18Live is the check of a run. apply: the region source fetches every minute and the
// Kustomization sovereign-intent applies within its timeout of 3 minutes and its retry of 1.
var aipG18Live = aipG18Check{kubectl: kube.Region.Run, forward: modelForward,
	apply: 5 * time.Minute, gateway: 60 * time.Second, every: 2 * time.Second}

func init() { RegisterCheck(aipG18Live) }

func (aipG18Check) ID() string { return aipG18ID }

// modelForward is the port forward of the model checks (check_aip_model.go).
func modelForward(ctx context.Context, region kube.Region, target string, port int) (string, func(), error) {
	s := &modelSession{}
	addr, err := s.forward(ctx, region, target, port)
	return addr, s.close, err
}

// aipG18Issue is the answer of the POST.
type aipG18Issue struct {
	ChangeID   string `json:"changeId"`
	Commit     string `json:"commit"`
	ID         string `json:"id"`
	Name       string `json:"name"`
	SecretPath string `json:"secretPath"`
}

// aipG18Run is the state of one run of the check.
type aipG18Run struct {
	c       aipG18Check
	cc      *CheckContext
	region  kube.Region
	ns      string
	route   string
	issue   aipG18Issue
	key     string
	gateway string   // the local address of the gateway's forward
	meters  []string // the admin address of each meter pod
	stops   []func()
}

func (c aipG18Check) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if cc.API == nil || cc.API.Base == "" {
		return errors.New("the run has no console address")
	}
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	n := 0
	step := func(name string, fn func(ev Evidence) error) bool {
		n++
		return checkStep(rec, aipG18ID, n, name, fn)
	}
	ns := "aip-g18-" + strings.ToLower(NewRunID(time.Now()))
	r := &aipG18Run{c: c, cc: cc, region: cc.Regions[0], ns: ns, route: "/api/v1/organizations/" + ns + "/model-keys"}
	defer r.close()
	path := ns + "/shared/model-key-" + aipG18Name + "/e1" // below mounted/data/
	created := step("the namespace "+ns+" and its service account "+aipG18Reader+" are created in region "+r.region.ID, func(ev Evidence) error {
		ev["namespace"], ev["region"] = ns, r.region.ID
		if _, err := c.kubectl(r.region, ctx, nil, "create", "namespace", ns); err != nil {
			return err
		}
		_, err := c.kubectl(r.region, ctx, nil, "-n", ns, "create", "serviceaccount", aipG18Reader)
		return err
	})
	issued, deleted := false, false
	if created {
		issued = step("POST "+r.route+" {\"name\":\""+aipG18Name+"\"} answers 202 with the change, the id, the name and mounted/data/"+path+", and no plaintext", func(ev Evidence) error {
			return r.create(ctx, ev, path)
		})
	}
	read := issued && step("OpenBao holds the key at mounted/data/"+path+": role workload of "+aipG18Reader+" reads ovk_ and 40 characters of base32", func(ev Evidence) error {
		result, key, err := r.bao(ctx, ev, path)
		if err == nil && result != "ok" {
			err = fmt.Errorf("the read of mounted/data/%s as %s/%s gave %q, want ok", path, ns, aipG18Reader, result)
		}
		if err == nil && !aipG18KeyRE.MatchString(key) {
			err = fmt.Errorf("mounted/data/%s holds %d characters that are not ovk_ and 40 characters of base32", path, len(key))
		}
		if err == nil {
			r.key, ev["key_sha256"] = key, aipG18Hash(key)
		}
		return err
	})
	var registeredAt time.Time
	registered := read && step("the ConfigMap model-keys-"+ns+" of namespace "+modelNS+" holds the key's hash and metadata, the label "+aipG18Label+" and the change of the POST", func(ev Evidence) error {
		err := r.registry(ctx, ev, true)
		registeredAt = time.Now()
		return err
	})
	if read {
		for _, region := range r.cc.Regions {
			step("no Secret of any namespace of region "+region.ID+" holds the key", func(ev Evidence) error {
				return r.noSecret(ctx, ev, region)
			})
		}
	}
	if registered {
		step("the gateway accepts the key on "+modelcontract.ConformanceAlias+" within "+c.gateway.String()+", and the meter's entry names Organization "+ns+", principal kind application and principal "+aipG18Name, func(ev Evidence) error {
			return r.accepted(ctx, ev, registeredAt)
		})
	}
	if issued {
		deleted = step("DELETE "+r.route+"/"+aipG18Name+" answers 202 with a change", func(ev Evidence) error {
			return r.delete(ctx, ev, http.StatusAccepted)
		})
	}
	var goneAt time.Time
	gone := deleted && step("the ConfigMap model-keys-"+ns+" is gone within "+c.apply.String(), func(ev Evidence) error {
		err := r.registry(ctx, ev, false)
		goneAt = time.Now()
		return err
	})
	if gone && read {
		step("the gateway refuses the deleted key with 401 within "+c.gateway.String(), func(ev Evidence) error {
			return r.refused(ctx, ev, goneAt)
		})
	}
	if deleted {
		step("OpenBao holds no value at mounted/data/"+path, func(ev Evidence) error {
			result, _, err := r.bao(ctx, ev, path)
			if err == nil && result != "absent" {
				err = fmt.Errorf("the read of mounted/data/%s gave %q after the delete, want absent", path, result)
			}
			return err
		})
	}
	step("a call of "+modelcontract.ConformanceAlias+" without Authorization answers 401 and no meter has an entry of it", func(ev Evidence) error {
		return r.unauthenticated(ctx, ev, "nocred", "the call without Authorization", "")
	})
	step("a call of "+modelcontract.ConformanceAlias+" with an agent token that no key of catalyst-api signed answers 401 and no meter has an entry of it", func(ev Evidence) error {
		token, err := aipG18BadToken(strings.TrimRight(cc.API.Base, "/"), ns, time.Now())
		if err != nil {
			return err
		}
		return r.unauthenticated(ctx, ev, "badtoken", "the call with an agent token that does not verify", "Bearer "+token)
	})
	if created {
		step("the key (when it is still issued) and the namespace "+ns+" are deleted", func(ev Evidence) error {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			defer cancel()
			var errs []error
			if issued && !deleted {
				errs = append(errs, r.delete(cleanup, ev, http.StatusAccepted, http.StatusNotFound))
			}
			_, err := c.kubectl(r.region, cleanup, nil, "delete", "namespace", ns, "--wait=false", "--ignore-not-found")
			return errors.Join(append(errs, err)...)
		})
	}
	return nil
}

func (r *aipG18Run) close() {
	for _, stop := range r.stops {
		stop()
	}
}

func (r *aipG18Run) create(ctx context.Context, ev Evidence, path string) error {
	res, err := r.cc.API.Do(ctx, http.MethodPost, r.route, map[string]string{"name": aipG18Name})
	if err != nil {
		return err
	}
	ev["status"], ev["error"] = res.Status, aipG13Error(res.Body)
	if res.Status != http.StatusAccepted {
		return fmt.Errorf("POST %s answered %d %q, want 202: %s", r.route, res.Status, aipG13Error(res.Body), api.Snippet(res.Body))
	}
	if strings.Contains(string(res.Body), "ovk_") {
		return fmt.Errorf("the answer of POST %s holds a plaintext key", r.route)
	}
	var out aipG18Issue
	if err := json.Unmarshal(res.Body, &out); err != nil {
		return fmt.Errorf("the answer of POST %s is not JSON: %v", r.route, err)
	}
	ev["change_id"], ev["commit"], ev["id"], ev["name"], ev["secret_path"] = out.ChangeID, out.Commit, out.ID, out.Name, out.SecretPath
	switch {
	case len(out.ChangeID) != 26 || len(out.ID) != 26 || out.Commit == "":
		return fmt.Errorf("the answer of POST %s has changeId %q, id %q and commit %q; want two identifiers of 26 characters and a commit", r.route, out.ChangeID, out.ID, out.Commit)
	case out.Name != aipG18Name || out.SecretPath != "mounted/data/"+path:
		return fmt.Errorf("the answer of POST %s names key %q at %q, want %s at mounted/data/%s", r.route, out.Name, out.SecretPath, aipG18Name, path)
	}
	r.issue = out
	return nil
}

func (r *aipG18Run) delete(ctx context.Context, ev Evidence, want ...int) error {
	res, err := r.cc.API.Do(ctx, http.MethodDelete, r.route+"/"+aipG18Name, nil)
	if err != nil {
		return err
	}
	var out struct {
		ChangeID string `json:"changeId"`
		Name     string `json:"name"`
	}
	_ = json.Unmarshal(res.Body, &out)
	ev["delete_status"], ev["delete_change_id"] = res.Status, out.ChangeID
	for _, w := range want {
		if res.Status == w && (w != http.StatusAccepted || (len(out.ChangeID) == 26 && out.Name == aipG18Name)) {
			return nil
		}
	}
	return fmt.Errorf("DELETE %s/%s answered %d %q, want %v (202 with a changeId and the name): %s", r.route, aipG18Name, res.Status, aipG13Error(res.Body), want, api.Snippet(res.Body))
}

// bao reads mounted/data/<path> as aip-g18-reader with role workload in an OpenBao server pod
// and returns the result word (ok, absent, denied or error) and, for ok, the key.
func (r *aipG18Run) bao(ctx context.Context, ev Evidence, path string) (string, string, error) {
	out, err := r.c.kubectl(r.region, ctx, nil, "-n", secScopeBaoNS, "get", "pods", "-l", secScopeBaoPods,
		"--field-selector=status.phase=Running", "-o", "jsonpath={.items[*].metadata.name}")
	if err != nil {
		return "", "", err
	}
	pods := strings.Fields(string(out))
	if len(pods) == 0 {
		return "", "", fmt.Errorf("no running OpenBao server pod in namespace %s", secScopeBaoNS)
	}
	out, err = r.c.kubectl(r.region, ctx, nil, "-n", r.ns, "create", "token", aipG18Reader, "--duration=10m", "--audience=openbao")
	if err != nil {
		return "", "", err
	}
	jwt := strings.TrimSpace(string(out))
	if strings.Count(jwt, ".") != 2 {
		return "", "", fmt.Errorf("the API server returned no token for %s/%s", r.ns, aipG18Reader)
	}
	script := "jwt=" + shellQuote(jwt) + "\npath=" + shellQuote(path) + "\n" + aipG18Script
	out, err = r.c.kubectl(r.region, ctx, strings.NewReader(secBaoEnv+script), "-n", secScopeBaoNS, "exec", "-i", pods[0], "-c", secScopeBaoTarget, "--", "sh", "-s")
	if err != nil {
		return "", "", errors.New("kubectl exec of the read in an OpenBao pod failed") // its output may hold the key
	}
	v := parseProbe(out)
	ev["pod"], ev["login"], ev["result"], ev["revoked"] = pods[0], v.one("login"), v.one("result"), v.one("revoked")
	if v.one("login") != "ok" {
		return "", "", fmt.Errorf("the token of %s/%s could not log in to OpenBao with role workload", r.ns, aipG18Reader)
	}
	return v.one("result"), v.one("key"), nil
}

// registry waits within apply until the ConfigMap model-keys-<ns> holds exactly the entry of the
// key (present true) or is gone (present false).
func (r *aipG18Run) registry(ctx context.Context, ev Evidence, present bool) error {
	name := "model-keys-" + r.ns
	start := time.Now()
	var why error
	last, err := poll(ctx, r.c.apply, r.c.every, func() (bool, string, error) {
		out, err := r.c.kubectl(r.region, ctx, nil, "-n", modelNS, "get", "configmap", name, "--ignore-not-found", "-o", "json")
		if err != nil {
			return false, "", err
		}
		if strings.TrimSpace(string(out)) == "" {
			return !present, "the ConfigMap " + name + " does not exist", nil
		}
		if !present {
			return false, "the ConfigMap " + name + " exists", nil
		}
		why = r.entry(out)
		if why != nil {
			return false, why.Error(), nil
		}
		return true, "the ConfigMap " + name + " holds the key's entry", nil
	})
	ev["configmap"], ev["observed"], ev["waited_seconds"] = modelNS+"/"+name, last, int(time.Since(start).Seconds())
	return err
}

// entry judges the ConfigMap JSON out against clause 3.
func (r *aipG18Run) entry(out []byte) error {
	var cm struct {
		Metadata struct {
			Labels      map[string]string `json:"labels"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(out, &cm); err != nil {
		return fmt.Errorf("the ConfigMap is not JSON: %v", err)
	}
	var e struct {
		KeyHash  string `json:"keyHash"`
		Metadata struct {
			Organization string `json:"organization"`
			Name         string `json:"name"`
			ID           string `json:"id"`
		} `json:"metadata"`
	}
	value, ok := cm.Data[aipG18Name]
	switch {
	case cm.Metadata.Labels[aipG18Label] != "true":
		return fmt.Errorf("the ConfigMap has the label %s=%q, want true", aipG18Label, cm.Metadata.Labels[aipG18Label])
	case cm.Metadata.Annotations[aipG18Change] != r.issue.ChangeID:
		return fmt.Errorf("the ConfigMap carries change %q, want %s", cm.Metadata.Annotations[aipG18Change], r.issue.ChangeID)
	case !ok || len(cm.Data) != 1:
		return fmt.Errorf("the ConfigMap has %d data entries and entry %s %v, want that one entry alone", len(cm.Data), aipG18Name, ok)
	case strings.Contains(value, r.key):
		return errors.New("the ConfigMap holds the plaintext key")
	case json.Unmarshal([]byte(value), &e) != nil:
		return fmt.Errorf("the entry %s is not JSON", aipG18Name)
	case e.KeyHash != aipG18Hash(r.key):
		return fmt.Errorf("the entry has keyHash %q, the key read from OpenBao hashes to %s", e.KeyHash, aipG18Hash(r.key))
	case e.Metadata.Organization != r.ns || e.Metadata.Name != aipG18Name || e.Metadata.ID != r.issue.ID:
		return fmt.Errorf("the entry's metadata is organization %q, name %q, id %q; want %s, %s, %s", e.Metadata.Organization, e.Metadata.Name, e.Metadata.ID, r.ns, aipG18Name, r.issue.ID)
	}
	return nil
}

func (r *aipG18Run) noSecret(ctx context.Context, ev Evidence, region kube.Region) error {
	out, err := r.c.kubectl(region, ctx, nil, "get", "secrets", "--all-namespaces", "-o", "json")
	if err != nil {
		return err
	}
	var list struct {
		Items []struct {
			Metadata struct{ Namespace, Name string } `json:"metadata"`
			Data     map[string]string                `json:"data"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return fmt.Errorf("[%s] the list of Secrets is not JSON: %v", region.ID, err)
	}
	values, holders := 0, []string{}
	for _, s := range list.Items {
		for k, v := range s.Data {
			values++
			raw, err := base64.StdEncoding.DecodeString(v)
			if err != nil {
				return fmt.Errorf("[%s] the Secret %s/%s key %s is not base64: %v", region.ID, s.Metadata.Namespace, s.Metadata.Name, k, err)
			}
			if strings.Contains(string(raw), r.key) {
				holders = append(holders, s.Metadata.Namespace+"/"+s.Metadata.Name+" key "+k)
			}
		}
	}
	ev["region"], ev["secrets"], ev["values"], ev["holders"] = region.ID, len(list.Items), values, holders
	switch {
	case values == 0:
		return fmt.Errorf("[%s] no Secret value was listed: nothing was measured", region.ID)
	case len(holders) > 0:
		return fmt.Errorf("[%s] the key is in %d Secret values: %s", region.ID, len(holders), strings.Join(holders, "; "))
	}
	return nil
}

// open forwards the gateway and every meter pod once.
func (r *aipG18Run) open(ctx context.Context, ev Evidence) error {
	if r.gateway != "" {
		return nil
	}
	gw, stop, err := r.c.forward(ctx, r.region, "service/model-gateway", modelGatewayPort)
	if err != nil {
		return err
	}
	r.stops = append(r.stops, stop)
	out, err := r.c.kubectl(r.region, ctx, nil, "-n", modelNS, "get", "pods", "-l", modelMeterLabel, "-o", "jsonpath={.items[*].metadata.name}")
	if err != nil {
		return err
	}
	pods := strings.Fields(string(out))
	if ev["meter_pods"] = pods; len(pods) == 0 {
		return fmt.Errorf("no pod in namespace %s has the label %s", modelNS, modelMeterLabel)
	}
	for _, p := range pods {
		addr, stop, err := r.c.forward(ctx, r.region, "pod/"+p, modelMeterAdmin)
		if err != nil {
			return err
		}
		r.stops = append(r.stops, stop)
		r.meters = append(r.meters, "http://"+addr)
	}
	r.gateway = gw
	return nil
}

// accepted calls the gateway with the key until it answers 200, within gateway of since, and
// judges the meter's entry of that request.
func (r *aipG18Run) accepted(ctx context.Context, ev Evidence, since time.Time) error {
	if err := r.open(ctx, ev); err != nil {
		return err
	}
	client := modelcontract.Client{BaseURL: "http://" + r.gateway + "/v1", Token: r.key}
	var reply modelcontract.Reply
	refusals := 0
	_, err := poll(ctx, time.Until(since.Add(r.c.gateway)), r.c.every, func() (bool, string, error) {
		var err error
		reply, err = client.Chat(ctx, modelcontract.ConformanceAlias, "probe", nil)
		switch reply.Status {
		case http.StatusOK:
			return true, "200", err // a 200 that is not a contract answer fails the step
		case http.StatusUnauthorized:
			refusals++
			return false, "401", nil
		case 0:
			return false, "", err
		}
		return false, "", fmt.Errorf("the call with the key answered %d %q, want 200", reply.Status, reply.Code)
	})
	ev["status"], ev["request_id"], ev["refusals_before"] = reply.Status, reply.RequestID, refusals
	ev["seconds_after_registry"] = int(time.Since(since).Seconds())
	if err != nil {
		return err
	}
	if reply.Usage == nil {
		return errors.New("the answer to the call with the key has no usage")
	}
	e, err := r.meterEntry(ctx, reply.RequestID)
	if err != nil {
		return err
	}
	ev["organization"], ev["principal_kind"], ev["principal"], ev["published"] = e.Organization, e.PrincipalKind, e.Principal, e.Published
	if e.Organization != r.ns || e.PrincipalKind != "application" || e.Principal != aipG18Name {
		return fmt.Errorf("the meter's entry names Organization %q, principal kind %q, principal %q; want %s, application, %s", e.Organization, e.PrincipalKind, e.Principal, r.ns, aipG18Name)
	}
	return e.Metered(modelcontract.ConformanceAlias, false, *reply.Usage)
}

// refused calls the gateway with the key until it answers 401, within gateway of since.
func (r *aipG18Run) refused(ctx context.Context, ev Evidence, since time.Time) error {
	if err := r.open(ctx, ev); err != nil {
		return err
	}
	client := modelcontract.Client{BaseURL: "http://" + r.gateway + "/v1", Token: r.key}
	accepted := 0
	var reply modelcontract.Reply
	_, err := poll(ctx, time.Until(since.Add(r.c.gateway)), r.c.every, func() (bool, string, error) {
		var err error
		reply, err = client.Chat(ctx, modelcontract.ConformanceAlias, "probe", nil)
		switch reply.Status {
		case http.StatusUnauthorized:
			return true, "401", nil
		case http.StatusOK:
			accepted++
			return false, "200", nil
		case 0:
			return false, "", err
		}
		return false, "", fmt.Errorf("the call with the deleted key answered %d %q, want 401", reply.Status, reply.Code)
	})
	ev["status"], ev["accepted_before"], ev["seconds_after_registry"] = reply.Status, accepted, int(time.Since(since).Seconds())
	return err
}

// aipG18Entry is a meter's entry with the principal the gateway set.
type aipG18Entry struct {
	modelcontract.Entry
	PrincipalKind string `json:"principalKind"`
	Principal     string `json:"principal"`
}

// meterEntry waits, as the model checks do, until exactly one meter pod has the entry of requestID.
func (r *aipG18Run) meterEntry(ctx context.Context, requestID string) (aipG18Entry, error) {
	var got []aipG18Entry
	_, err := poll(ctx, modelEntryWait, time.Second, func() (bool, string, error) {
		got = got[:0]
		for _, m := range r.meters {
			e, found, err := aipG18ReadEntry(ctx, m, requestID)
			if err != nil {
				return false, "", err
			}
			if found {
				got = append(got, e)
			}
		}
		if len(got) > 1 {
			return false, "", fmt.Errorf("%d meter pods have the entry of request %s, want exactly one", len(got), requestID)
		}
		return len(got) == 1, strconv.Itoa(len(got)) + " meter pods have the entry of request " + requestID, nil
	})
	if err != nil {
		return aipG18Entry{}, err
	}
	return got[0], nil
}

func aipG18ReadEntry(ctx context.Context, base, requestID string) (aipG18Entry, bool, error) {
	var e aipG18Entry
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/internal/events/"+url.PathEscape(requestID), nil)
	if err != nil {
		return e, false, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return e, false, fmt.Errorf("GET /internal/events/%s on %s got no answer", requestID, base)
	}
	defer func() { _ = res.Body.Close() }()
	switch {
	case res.StatusCode == http.StatusNotFound:
		return e, false, nil
	case res.StatusCode != http.StatusOK:
		return e, false, fmt.Errorf("GET /internal/events/%s on %s answered %d", requestID, base, res.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&e); err != nil {
		return e, false, fmt.Errorf("GET /internal/events/%s on %s answered no entry: %v", requestID, base, err)
	}
	return e, true, nil
}

// unauthenticated (clauses 10 and 11) sends one call of the alias conformance-echo through the
// gateway with the Authorization value authorization ("" sends none) and a request id of its
// own (aip-g18-<tag>-<run id>), wants 401, and then, after a pause of every, wants no meter pod
// to hold an entry of that request id.
func (r *aipG18Run) unauthenticated(ctx context.Context, ev Evidence, tag, what, authorization string) error {
	if err := r.open(ctx, ev); err != nil {
		return err
	}
	id := "aip-g18-" + tag + "-" + strings.ToLower(NewRunID(time.Now()))
	body := `{"model":"` + modelcontract.ConformanceAlias + `","messages":[{"role":"user","content":"probe"}]}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+r.gateway+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-Id", id)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("%s got no answer from the gateway: %v", what, errors.Unwrap(err))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
	_ = res.Body.Close()
	ev["status"], ev["request_id"] = res.StatusCode, id
	if res.StatusCode != http.StatusUnauthorized {
		return fmt.Errorf("%s answered %d, want 401", what, res.StatusCode)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(r.c.every):
	}
	holders := []string{}
	for _, m := range r.meters {
		_, found, err := aipG18ReadEntry(ctx, m, id)
		if err != nil {
			return err
		}
		if found {
			holders = append(holders, m)
		}
	}
	if ev["meter_entries"] = len(holders); len(holders) > 0 {
		return fmt.Errorf("%s answered 401 and %d meter pods hold an entry of its request %s", what, len(holders), id)
	}
	return nil
}

// aipG18BadToken is a well-formed RS256 agent token of issuer, the audience model-gateway (the
// chart's auth.audience) and the Organization org, valid for ten minutes, whose signature is
// random bytes: no key of catalyst-api made it, so it does not verify.
func aipG18BadToken(issuer, org string, now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	header, err := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": "aip-g18"})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(map[string]any{"iss": issuer, "aud": []string{"model-gateway"}, "sub": "agent:" + org + "/aip-g18",
		"typ": "agent", "org_id": org, "agent": "aip-g18", "iat": now.Unix(), "exp": now.Add(10 * time.Minute).Unix()})
	if err != nil {
		return "", err
	}
	sig := make([]byte, 256)
	if _, err := rand.Read(sig); err != nil {
		return "", err
	}
	return enc.EncodeToString(header) + "." + enc.EncodeToString(claims) + "." + enc.EncodeToString(sig), nil
}

// aipG18Hash is the keyHash of a key: sha256: and the hex of the SHA-256 of its bytes.
func aipG18Hash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(sum[:])
}
