package suite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/engine"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check BSS-G10, Provider modules follow the setting (BSS-150), on the first
// region, behind the gate through a port forward to chargeback/chargeback with
// the first address of the engine's OPERATOR_EMAILS in X-Forwarded-Email:
//  1. GET /api/v1/me carries the list `modules` (a missing list fails: an
//     absent measurement is never a pass) and, on a fresh Sovereign, it lists
//     no module.
//  2. GET /api/v1/capacity/regions answers 404 with code module-disabled and
//     the module capacity.
//  3. With capacity switched on (PUT /api/v1/billing-settings, modules
//     [capacity]) it answers 200 and /api/v1/me lists capacity.
//  4. Switched off again (modules []) it answers the refusal again.
//  5. The setting is put back as it was, also after a failed step: null when
//     it had never been written.
const modulesID = "BSS-G10"

// modulesProbe is a read of the capacity module that answers 200 while the
// module is on, whatever the Sovereign holds.
const modulesProbe = "/api/v1/capacity/regions"

type modulesCheck struct {
	kubectl kubectlFunc
	forward forwardFunc
	http    *http.Client
}

func init() {
	RegisterCheck(modulesCheck{kubectl: kube.Region.Run, forward: portForward, http: &http.Client{Timeout: 30 * time.Second}})
}

func (modulesCheck) ID() string { return modulesID }

// call sends one request as the engine client's caller and returns the
// status and the body, whatever the status.
func (c modulesCheck) call(ctx context.Context, eng *engine.Client, method, path string, in any) (int, []byte, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, eng.Base+path, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("X-Forwarded-Email", eng.Email)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw, err
}

// modules reads the enabled list of GET /api/v1/me; an answer without the
// list is an error.
func (c modulesCheck) modules(ctx context.Context, eng *engine.Client) ([]string, []string, error) {
	status, raw, err := c.call(ctx, eng, http.MethodGet, "/api/v1/me", nil)
	var me struct {
		Scopes  []string  `json:"scopes"`
		Modules *[]string `json:"modules"`
	}
	if err == nil && status == http.StatusOK {
		err = json.Unmarshal(raw, &me)
	}
	if err != nil || status != http.StatusOK {
		return nil, nil, fmt.Errorf("GET /api/v1/me answered %d: %.300s (%v)", status, raw, err)
	}
	if me.Modules == nil {
		return nil, me.Scopes, errors.New("GET /api/v1/me carries no list modules: the engine does not report its provider modules")
	}
	return *me.Modules, me.Scopes, nil
}

// refused asserts the capacity module's refusal on the probe.
func (c modulesCheck) refused(ctx context.Context, eng *engine.Client, ev Evidence) error {
	status, raw, err := c.call(ctx, eng, http.MethodGet, modulesProbe, nil)
	var body struct{ Error, Code, Module string }
	if err == nil {
		err = json.Unmarshal(raw, &body)
	}
	ev["status"], ev["code"], ev["refusal"] = status, body.Code, body.Error
	if err != nil || status != http.StatusNotFound || body.Code != "module-disabled" || body.Module != "capacity" || body.Error == "" {
		return fmt.Errorf("GET %s answered %d: %.300s (%v); want 404 with code module-disabled, module capacity and its sentence", modulesProbe, status, raw, err)
	}
	return nil
}

// setModules writes the list (nil writes null) with the stored discount rule,
// which the PUT requires.
func (c modulesCheck) setModules(ctx context.Context, eng *engine.Client, rule string, list json.RawMessage) error {
	status, raw, err := c.call(ctx, eng, http.MethodPut, "/api/v1/billing-settings", map[string]any{"discount_rule": rule, "modules": list})
	if err != nil || status/100 != 2 {
		return fmt.Errorf("PUT /api/v1/billing-settings modules %s answered %d: %.300s (%v)", list, status, raw, err)
	}
	return nil
}

func (c modulesCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	if len(cc.Regions) == 0 {
		return errors.New("the run has no region")
	}
	region := cc.Regions[0]
	var eng *engine.Client
	var rule string
	var saved json.RawMessage
	stop := func() {}
	defer func() { stop() }()
	if !checkStep(rec, modulesID, 1, "GET /api/v1/me reports the modules, and a fresh Sovereign has none on", func(ev Evidence) error {
		out, err := c.kubectl(region, ctx, nil, "-n", "chargeback", "get", "deploy", "chargeback", "-o", `jsonpath={.spec.template.spec.containers[0].env[?(@.name=="OPERATOR_EMAILS")].value}`)
		email := strings.TrimSpace(strings.Split(string(out), ",")[0])
		if err != nil || email == "" {
			return fmt.Errorf("OPERATOR_EMAILS of deploy/chargeback names no sovereign-admin (%v)", err)
		}
		addr, end, err := c.forward(ctx, region, "chargeback", "chargeback", 8080)
		if err != nil {
			return err
		}
		stop, eng = end, &engine.Client{Base: "http://" + addr, Email: email, HTTP: c.http}
		mods, scopes, err := c.modules(ctx, eng)
		if err != nil {
			return err
		}
		if !slices.Contains(scopes, "sovereign") {
			return fmt.Errorf("GET /api/v1/me as %s: scopes %v; want sovereign", email, scopes)
		}
		ev["modules"] = mods
		if len(mods) != 0 {
			return fmt.Errorf("a fresh Sovereign has the modules %v on; want none", mods)
		}
		status, raw, err := c.call(ctx, eng, http.MethodGet, "/api/v1/billing-settings", nil)
		var s struct {
			DiscountRule string          `json:"discount_rule"`
			Modules      json.RawMessage `json:"modules"`
		}
		if err == nil {
			err = json.Unmarshal(raw, &s)
		}
		if err != nil || status != http.StatusOK || s.DiscountRule == "" || len(s.Modules) == 0 {
			return fmt.Errorf("GET /api/v1/billing-settings answered %d: %.300s (%v); want the discount rule and the stored modules", status, raw, err)
		}
		rule, saved = s.DiscountRule, s.Modules
		ev["stored"] = string(saved)
		return nil
	}) {
		return nil
	}
	if !checkStep(rec, modulesID, 2, "a route of capacity answers the module's refusal while it is off", func(ev Evidence) error {
		return c.refused(ctx, eng, ev)
	}) {
		return nil
	}
	changed := false
	defer func() {
		if !changed {
			return
		}
		checkStep(rec, modulesID, 5, "the setting is put back as it was", func(ev Evidence) error {
			restore, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute) // also when the run is interrupted
			defer cancel()
			ev["stored"] = string(saved)
			return c.setModules(restore, eng, rule, saved)
		})
	}()
	if !checkStep(rec, modulesID, 3, "switched on, the route answers 200 and /api/v1/me lists capacity", func(ev Evidence) error {
		changed = true // the engine may store the list and still answer an error
		if err := c.setModules(ctx, eng, rule, json.RawMessage(`["capacity"]`)); err != nil {
			return err
		}
		status, raw, err := c.call(ctx, eng, http.MethodGet, modulesProbe, nil)
		ev["status"] = status
		if err != nil || status != http.StatusOK {
			return fmt.Errorf("GET %s with capacity on answered %d: %.300s (%v); want 200", modulesProbe, status, raw, err)
		}
		mods, _, err := c.modules(ctx, eng)
		if err != nil || !slices.Equal(mods, []string{"capacity"}) {
			return fmt.Errorf("GET /api/v1/me with capacity on lists %v (%v); want [capacity]", mods, err)
		}
		return nil
	}) {
		return nil
	}
	checkStep(rec, modulesID, 4, "switched off again, the route answers the refusal again", func(ev Evidence) error {
		if err := c.setModules(ctx, eng, rule, json.RawMessage(`[]`)); err != nil {
			return err
		}
		return c.refused(ctx, eng, ev)
	})
	return nil
}
