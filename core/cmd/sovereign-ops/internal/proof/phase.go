package proof

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// holdKey is the prefix of a region's keys on the status ConfigMap.
func holdKey(region string) string { return "step.egress-block-test.region." + region + "." }

// MayGo is the last evidence of the phase probes when the origin login may be
// dropped: all four probes passed in a window that counted no regression and
// that every region held to its end. The step then runs origin-login-drop as
// its last command.
const MayGo = "origin login may go"

// named returns the regions of names: "primary" is the region the step runs
// in, any other name the secondary of that kubeconfig file. No names is every
// region.
func (p *Prober) named(names string) []Region {
	f := strings.Fields(names)
	if len(f) == 0 {
		return Regions(p.Cfg.SecondaryDir)
	}
	out := make([]Region, 0, len(f))
	for _, n := range f {
		r := Region{Name: n}
		if n != "primary" {
			r.Kubeconfig = filepath.Join(p.Cfg.SecondaryDir, n+".yaml")
		}
		out = append(out, r)
	}
	return out
}

// record merge-patches data onto the status ConfigMap; a nil value removes
// its key.
func (p *Prober) record(ctx context.Context, data map[string]any) error {
	patch, _ := json.Marshal(map[string]any{"data": data})
	if _, err := p.Kubectl(ctx, "", nil, "-n", p.Cfg.StatusNamespace, "patch", "configmap", p.Cfg.StatusName, "--type=merge", "-p", string(patch)); err != nil {
		return fmt.Errorf("record on %s/%s: %w", p.Cfg.StatusNamespace, p.Cfg.StatusName, err)
	}
	return nil
}

// callHomeClient answers whether a host answers at all: no certificate check
// and no redirect followed, as curl -k did before.
func callHomeClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}, // #nosec G402 -- any answer is the leak; the certificate is not judged
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// CallHome dials every host under the hold. Any HTTP answer is a leak: a host
// the Sovereign still reaches is one it may still depend on. With a variables
// document, the origin registry (over ORIGIN_REGISTRY_SCHEME, default https)
// and the parent API join the hosts.
func (p *Prober) CallHome(ctx context.Context, hosts []string) ([]string, error) {
	if p.Cfg.VarsName != "" {
		vars, err := p.variables(ctx, "")
		if err != nil {
			return nil, err
		}
		if h := registryHost(vars["ORIGIN_REGISTRY_HOST"]); h != "" {
			scheme := strings.TrimSpace(vars["ORIGIN_REGISTRY_SCHEME"])
			switch scheme {
			case "":
				scheme = "https"
			case "https", "http":
			default:
				return nil, fmt.Errorf("ORIGIN_REGISTRY_SCHEME %q is neither https nor http", scheme)
			}
			hosts = append(hosts, scheme+"://"+h+"/v2/")
		}
		if u := strings.TrimSpace(vars["ORIGIN_PARENT_API_URL"]); u != "" {
			hosts = append(hosts, u)
		}
	}
	var evidence, leaks []string
	for _, h := range hosts {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, h, nil)
		if err != nil {
			return evidence, fmt.Errorf("call-home host %q is not a URL: %w", h, err)
		}
		resp, err := p.HTTP.Do(req)
		if err != nil {
			evidence = append(evidence, "OK "+h+" unreachable")
			continue
		}
		_ = resp.Body.Close()
		evidence = append(evidence, fmt.Sprintf("LEAK %s answered %d", h, resp.StatusCode))
		leaks = append(leaks, h)
	}
	if len(leaks) > 0 {
		return evidence, fmt.Errorf("call-home: reachable under the hold: %s", strings.Join(leaks, " "))
	}
	return evidence, nil
}

// holdDefault is the default of HANDOVER_HOLD_SECONDS in contract C5
// (docs/contracts/c5-upstream-variables.schema.json). The first boot writes
// no key whose value is its default (SOV-153), so an absent or empty key
// holds this default.
const holdDefault = 600

// Hold reads each region's deny-egress hold back from that region's own
// apiserver and records policyReadBack and holdStart, stamped with the
// attempt's run id. The last evidence is the window in seconds: the longer of
// duration and HANDOVER_HOLD_SECONDS, which is the contract's default when
// the key is absent or empty and fails the phase when it is not a number.
func (p *Prober) Hold(ctx context.Context, regions []Region, duration int) ([]string, error) {
	vars, err := p.variables(ctx, "")
	if err != nil {
		return nil, err
	}
	hold := holdDefault
	if s := strings.TrimSpace(vars["HANDOVER_HOLD_SECONDS"]); s != "" {
		if hold, err = strconv.Atoi(s); err != nil || hold < 0 {
			return nil, fmt.Errorf("HANDOVER_HOLD_SECONDS of %s/%s is %q, not a number of seconds", p.Cfg.VarsNamespace, p.Cfg.VarsName, s)
		}
	}
	window := max(duration, hold)
	start := p.stamp(strconv.FormatInt(p.now().Unix(), 10))
	data := map[string]any{}
	var evidence []string
	for _, r := range regions {
		if err := p.held(ctx, r); err != nil {
			return evidence, err
		}
		data[holdKey(r.Name)+"policyReadBack"] = p.stamp("true")
		data[holdKey(r.Name)+"holdStart"] = start
		evidence = append(evidence, r.Name+": hold read back")
	}
	if err := p.record(ctx, data); err != nil {
		return evidence, err
	}
	return append(evidence, strconv.Itoa(window)), nil
}

// held reads a region's deny-egress hold back from that region's apiserver.
func (p *Prober) held(ctx context.Context, r Region) error {
	out, err := p.Kubectl(ctx, r.Kubeconfig, nil, "get", "ciliumclusterwidenetworkpolicy", "cutover-egress-block", "--ignore-not-found", "-o", "name")
	if err != nil {
		return fmt.Errorf("region %s: the hold cannot be read back: %w", r.Name, err)
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return fmt.Errorf("region %s: its apiserver holds no cutover-egress-block", r.Name)
	}
	return nil
}

// Probes runs and records the four probes, then reads each region's hold back
// once more: a region that still holds it records holdSeconds from the
// holdStart of this attempt, one that lost it records policyReadBack false and
// fails the phase. A probe that did not pass is recorded for the gate, not a
// failure of the phase. Only after all four passed, in a window that counted
// no regression (newFailures 0) and that every region held to its end, is the
// last evidence MayGo. The phase drops nothing: the drop of the origin login
// cannot be undone, so the step runs it last, after everything that can still
// fail.
func (p *Prober) Probes(ctx context.Context, regions []Region, newFailures int) ([]string, error) {
	evidence, err := p.Run(ctx)
	// Only four "pass" records let the login go.
	passed := len(evidence) >= len(Keys)
	for i := 0; passed && i < len(Keys); i++ {
		passed = evidence[i] == Keys[i]+"=pass"
	}
	if errors.Is(err, errProbeFailed) {
		evidence = append(evidence, err.Error())
		err = nil
	}
	st, serr := p.configMap(ctx, "", p.Cfg.StatusNamespace, p.Cfg.StatusName)
	if serr == nil && st == nil {
		serr = errors.New("it does not exist")
	}
	if serr != nil {
		return evidence, errors.Join(err, fmt.Errorf("read the status ConfigMap %s/%s: %w", p.Cfg.StatusNamespace, p.Cfg.StatusName, serr))
	}
	end := p.now().Unix()
	data := map[string]any{}
	for _, r := range regions {
		if herr := p.held(ctx, r); herr != nil {
			data[holdKey(r.Name)+"policyReadBack"] = p.stamp("false")
			err = errors.Join(err, fmt.Errorf("the hold ended before the probes did: %w", herr))
			continue
		}
		v, ok := strings.CutPrefix(st[holdKey(r.Name)+"holdStart"], p.Cfg.Run+":")
		start, perr := strconv.ParseInt(v, 10, 64)
		if !ok || perr != nil {
			err = errors.Join(err, fmt.Errorf("region %s: no holdStart of run %s on the status ConfigMap", r.Name, p.Cfg.Run))
			continue
		}
		data[holdKey(r.Name)+"holdSeconds"] = p.stamp(strconv.FormatInt(end-start, 10))
	}
	if len(data) > 0 {
		err = errors.Join(err, p.record(ctx, data))
	}
	switch {
	case err != nil:
		return evidence, err
	case !passed:
		return append(evidence, "origin login kept: not all four probes passed"), nil
	case newFailures != 0:
		return append(evidence, fmt.Sprintf("origin login kept: the window counted %d new regression cycles", newFailures)), nil
	}
	return append(evidence, MayGo), nil
}
