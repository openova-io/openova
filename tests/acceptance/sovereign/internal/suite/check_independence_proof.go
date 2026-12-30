package suite

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check SOV-G07, Independence proof: the step egress-block-test of
// bp-self-sovereign-cutover proved, inside its deny-egress hold, that the
// Sovereign works with no outside source (SOV-270). It reads the record the
// step wrote into catalyst/self-sovereign-cutover-status, in the first region
// that holds it, and asserts:
//
//  0. One attempt: each attempt of the step has a run id (proof.run). At its
//     start the step clears every record it owns and then writes each as
//     "<run>:<value>". Every record carries the run of proof.run, the last
//     attempt, and that attempt ended with proofResult success, written only
//     after the drop of the origin login, the step's last sub-step. A record
//     of another attempt fails by name. The step's own result, written by the
//     cutover, is success: an attempt that dies before independence-begin
//     leaves the records of an earlier attempt, and only that result names it.
//  1. The hold covered every region: there is one record
//     step.egress-block-test.region.<r> per region of the run, each read its
//     hold back from that region's apiserver (policyReadBack true) and held it
//     at least HANDOVER_HOLD_SECONDS of flux-system/sovereign-variables
//     (holdSeconds; without that key the chart's floor of 600 seconds).
//  2. A fresh pull ran inside the hold and passed (freshPull pass).
//  3. The four probes of `sovereign-ops independence-proof` passed:
//     proof.certificate, proof.mail, proof.organization and proof.inbound
//     are each "pass". A skip or a missing key fails.
//  4. In every region the pull Secret (REGISTRY_PULL_SECRET, default
//     ghcr-pull, in flux-system) holds no login of ORIGIN_REGISTRY_HOST: the
//     step removes it once the hold passed. Only the registry hosts of the
//     Secret are recorded, never a login. ORIGIN_REGISTRY_HOST must be a key
//     of the document; it is empty only when SOVEREIGN_CONSUME is local, a
//     Sovereign that names no origin and so has no origin login to hold. An
//     entry with the very login of LOCAL_REGISTRY_HOST is no origin login.
//
// A ConfigMap, key or Secret the check cannot read fails the step that needs
// it; an absent value is never read as a pass.
const independenceProofID = "SOV-G07"

// independenceHoldFloor is the hold of the chart when HANDOVER_HOLD_SECONDS
// is not set: egressTest.durationSeconds of bp-self-sovereign-cutover.
const independenceHoldFloor = 600

// independenceProbes are the status keys of the four probes, in order.
var independenceProbes = []string{"proof.certificate", "proof.mail", "proof.organization", "proof.inbound"}

const independenceRecord = "step.egress-block-test."

// independenceRunRecord names the last attempt; independenceResultRecord is
// "<run>:success" once that attempt dropped the origin login;
// independenceStepResult is the step's own result, written unstamped by the
// cutover (catalyst-api cutover.go), success once the step's Job succeeded.
const (
	independenceRunRecord    = "proof.run"
	independenceResultRecord = independenceRecord + "proofResult"
	independenceStepResult   = independenceRecord + "result"
)

// independenceProofCheck is check SOV-G07. vars reads
// flux-system/sovereign-variables of a region (bornLocalVariables).
type independenceProofCheck struct {
	vars func(context.Context, kube.Region) (map[string]string, error)
}

func init() {
	RegisterCheck(independenceProofCheck{vars: bornLocalVariables})
}

func (independenceProofCheck) ID() string { return independenceProofID }

// Run reads the status record once; every step judges a part of it.
func (c independenceProofCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	status, where, serr := independenceStatus(ctx, cc.Regions)
	run := status[independenceRunRecord]
	n := 1
	checkStep(rec, independenceProofID, n, "every record is of the last attempt, and that attempt succeeded", func(ev Evidence) error {
		if serr != nil {
			return serr
		}
		ev["status"] = where
		return judgeIndependenceAttempt(status, ev)
	})
	n++
	checkStep(rec, independenceProofID, n, "the deny-egress hold covered every region, read back, for HANDOVER_HOLD_SECONDS", func(ev Evidence) error {
		if serr != nil {
			return serr
		}
		vars, err := c.vars(ctx, cc.Regions[0])
		if err != nil {
			return err
		}
		return judgeIndependenceHold(status, run, vars["HANDOVER_HOLD_SECONDS"], len(cc.Regions), ev)
	})
	n++
	checkStep(rec, independenceProofID, n, "a fresh pull ran inside the hold and passed", func(ev Evidence) error {
		if serr != nil {
			return serr
		}
		return independenceValue(status, run, independenceRecord+"freshPull", ev)
	})
	for _, key := range independenceProbes {
		n++
		checkStep(rec, independenceProofID, n, "the probe "+key+" passed inside the hold", func(ev Evidence) error {
			if serr != nil {
				return serr
			}
			ev["run"] = run
			return independenceValue(status, run, key, ev)
		})
	}
	for _, region := range cc.Regions {
		n++
		checkStep(rec, independenceProofID, n, "the pull Secret of region "+region.ID+" holds no login of the origin registry", func(ev Evidence) error {
			return c.originLoginGone(ctx, region, ev)
		})
	}
	return nil
}

// independenceStatus is the data of catalyst/self-sovereign-cutover-status of
// the first region that holds it, and where it was read.
func independenceStatus(ctx context.Context, regions []kube.Region) (map[string]string, string, error) {
	var errs []error
	for _, region := range regions {
		cm, ok, err := getNamed(ctx, region, "configmaps", "catalyst", "self-sovereign-cutover-status")
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if ok {
			return stringValues(cm.Get("data")), "region " + region.ID + " catalyst/self-sovereign-cutover-status", nil
		}
	}
	errs = append(errs, errors.New("no region holds the ConfigMap catalyst/self-sovereign-cutover-status"))
	return nil, "", errors.Join(errs...)
}

// independenceRegionRecords are the records the step writes per region.
var independenceRegionRecords = []string{"holdStart", "holdSeconds", "policyReadBack"}

// independenceStamped is the value of key as written by the attempt run: the
// record must be there and read "<run>:<value>".
func independenceStamped(status map[string]string, run, key string) (string, error) {
	v, ok := status[key]
	if !ok {
		return "", fmt.Errorf("the status records no %s", key)
	}
	at, value, stamped := strings.Cut(v, ":")
	if !stamped || at != run {
		return "", fmt.Errorf("%s is %q, a record of another attempt than run %q", key, v, run)
	}
	return value, nil
}

// independenceValue passes when key of the status reads "pass", written by
// the attempt run.
func independenceValue(status map[string]string, run, key string, ev Evidence) error {
	ev[key] = status[key]
	v, err := independenceStamped(status, run, key)
	if err != nil {
		return err
	}
	if v != "pass" {
		return fmt.Errorf("%s is %q, not pass", key, v)
	}
	return nil
}

// independenceRegions are the regions the hold records name, sorted.
func independenceRegions(status map[string]string) []string {
	held := map[string]bool{}
	for key := range status {
		rest, ok := strings.CutPrefix(key, independenceRecord+"region.")
		if i := strings.LastIndexByte(rest, '.'); ok && i > 0 {
			held[rest[:i]] = true
		}
	}
	names := make([]string, 0, len(held))
	for r := range held {
		names = append(names, r)
	}
	sort.Strings(names)
	return names
}

// judgeIndependenceAttempt is clause 0: proof.run names the last attempt,
// every record the step owns is there and carries that run, the attempt
// ended with proofResult success, and the step's own result is success.
func judgeIndependenceAttempt(status map[string]string, ev Evidence) error {
	run, ok := status[independenceRunRecord]
	ev["run"], ev["result"] = run, status[independenceStepResult]
	if !ok || run == "" {
		return fmt.Errorf("the status records no %s: no attempt of the step began", independenceRunRecord)
	}
	var errs []error
	if r := status[independenceStepResult]; r != "success" {
		errs = append(errs, fmt.Errorf("%s is %q, not success: the last attempt of the step failed, so the records of run %s prove nothing of it", independenceStepResult, r, run))
	}
	keys := append([]string{independenceResultRecord, independenceRecord + "freshPull"}, independenceProbes...)
	for _, r := range independenceRegions(status) {
		for _, f := range independenceRegionRecords {
			keys = append(keys, independenceRecord+"region."+r+"."+f)
		}
	}
	ev["records"] = len(keys)
	for _, key := range keys {
		v, err := independenceStamped(status, run, key)
		switch {
		case err != nil:
			errs = append(errs, err)
		case key == independenceResultRecord && v != "success":
			errs = append(errs, fmt.Errorf("%s is %q: attempt %s did not succeed", key, status[key], run))
		}
	}
	return errors.Join(errs...)
}

// judgeIndependenceHold is clause 1: one record per region, each read back
// and held at least the hold of the Sovereign, judged on the values the
// attempt run wrote.
func judgeIndependenceHold(status map[string]string, run, holdVar string, regions int, ev Evidence) error {
	need := independenceHoldFloor
	if holdVar != "" {
		v, err := strconv.Atoi(holdVar)
		if err != nil || v <= 0 {
			return fmt.Errorf("HANDOVER_HOLD_SECONDS of sovereign-variables is %q, not a number of seconds", holdVar)
		}
		need = max(need, v)
	}
	ev["needSeconds"] = need
	names := independenceRegions(status)
	ev["regions"] = names
	var errs []error
	if len(names) < regions {
		errs = append(errs, fmt.Errorf("the hold records %d regions %v, the run has %d", len(names), names, regions))
	}
	for _, r := range names {
		base := independenceRecord + "region." + r + "."
		readBack := strings.TrimPrefix(status[base+"policyReadBack"], run+":")
		if readBack != "true" {
			errs = append(errs, fmt.Errorf("region %s: the hold was not read back from its apiserver (policyReadBack %q)", r, readBack))
		}
		held := strings.TrimPrefix(status[base+"holdSeconds"], run+":")
		s, err := strconv.Atoi(held)
		ev[r+".holdSeconds"] = status[base+"holdSeconds"]
		if err != nil || s < need {
			errs = append(errs, fmt.Errorf("region %s: the hold lasted %q seconds, less than %d", r, held, need))
		}
	}
	return errors.Join(errs...)
}

// originLoginGone is clause 4 in one region.
func (c independenceProofCheck) originLoginGone(ctx context.Context, region kube.Region, ev Evidence) error {
	held, name, origin, err := c.originLogin(ctx, region, ev)
	if err != nil {
		return err
	}
	if held {
		return fmt.Errorf("region %s: flux-system/%s still holds a login of %s", region.ID, name, origin)
	}
	return nil
}

// originLogin says whether the pull Secret name of region holds a login of the
// origin registry.
func (c independenceProofCheck) originLogin(ctx context.Context, region kube.Region, ev Evidence) (held bool, name, origin string, err error) {
	vars, err := c.vars(ctx, region)
	if err != nil {
		return false, "", "", err
	}
	host, named := vars["ORIGIN_REGISTRY_HOST"]
	origin = independenceHost(host)
	switch {
	case !named:
		return false, name, origin, fmt.Errorf("sovereign-variables of region %s has no key ORIGIN_REGISTRY_HOST to name the origin login", region.ID)
	case origin == "" && vars["SOVEREIGN_CONSUME"] == "local":
		ev["origin"] = "none (SOVEREIGN_CONSUME local)"
		return false, name, origin, nil
	case origin == "":
		return false, name, origin, fmt.Errorf("sovereign-variables of region %s has an empty ORIGIN_REGISTRY_HOST while SOVEREIGN_CONSUME is %q, not local: nothing names the origin login", region.ID, vars["SOVEREIGN_CONSUME"])
	}
	name = vars["REGISTRY_PULL_SECRET"]
	if name == "" {
		name = "ghcr-pull"
	}
	ev["secret"], ev["origin"] = "flux-system/"+name, origin
	secret, ok, err := getNamed(ctx, region, "secrets", "flux-system", name)
	if err != nil {
		return false, name, origin, err
	}
	if !ok {
		ev["hosts"] = "no pull Secret"
		return false, name, origin, nil
	}
	enc, _ := secret.Get("data", ".dockerconfigjson").(string)
	raw, err := base64.StdEncoding.DecodeString(enc)
	var cfg struct {
		Auths map[string]any `json:"auths"`
	}
	if err != nil || json.Unmarshal(raw, &cfg) != nil {
		return false, name, origin, fmt.Errorf("region %s: the .dockerconfigjson of flux-system/%s cannot be read", region.ID, name)
	}
	hosts := make([]string, 0, len(cfg.Auths))
	local := cfg.Auths[vars["LOCAL_REGISTRY_HOST"]]
	for key, login := range cfg.Auths {
		host := independenceHost(key)
		hosts = append(hosts, host)
		held = held || host == origin && (key == vars["LOCAL_REGISTRY_HOST"] || local == nil || !reflect.DeepEqual(login, local))
	}
	sort.Strings(hosts)
	ev["hosts"] = hosts
	return held, name, origin, nil
}

// independenceHost is the host of a registry address or auths key: scheme
// and path dropped, lower case.
func independenceHost(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://")
	host, _, _ := strings.Cut(s, "/")
	return host
}
