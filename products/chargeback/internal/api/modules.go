package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/openova-io/openova/products/chargeback/internal/config"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// PROVIDER MODULES (BSS-150). store.Modules names six functions a provider
// uses and a Sovereign that only sells and meters does not. Each module owns
// route GROUPS: every path at or below a group belongs to it, whether its
// route exists today or is added later. While a module is off, every request
// into its groups gets ONE refusal that names it (404, the sentence in
// `error` like every refusal of this API, `code` module-disabled and
// `module`) before any handler runs: the guard wraps the whole mux (build),
// so no route can be registered past it. Rating, statements and customers
// are never a module.

// moduleDisabled is the code of the refusal.
const moduleDisabled = "module-disabled"

// moduleGroups lists the route groups of each module as paths whose segment
// "{}" matches any one segment.
var moduleGroups = []struct {
	module string
	groups []string
}{
	{store.ModulePartners, []string{"/api/v1/partners"}},
	{store.ModuleCapacity, []string{"/api/v1/capacity"}},
	// The contract-line dialog's SKU select is a page of the module.
	{store.ModuleContracts, []string{"/api/v1/contracts", "/api/v1/customers/{}/contracts", "/api/v1/customers/{}/skus"}},
	{store.ModuleFinance, []string{"/api/v1/finance"}},
	{store.ModuleEInvoice, []string{"/api/v1/statements/{}/einvoice", "/api/v1/statements/{}/einvoice.xml"}},
	{store.ModuleExternalBilling, []string{"/api/v1/commercial"}},
}

// moduleOfPath names the module whose group holds path, "" when none does.
func moduleOfPath(path string) string {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	for _, mg := range moduleGroups {
		for _, g := range mg.groups {
			if groupHolds(strings.Split(strings.Trim(g, "/"), "/"), segs) {
				return mg.module
			}
		}
	}
	return ""
}

// groupHolds reports whether the path segments start with the group's.
func groupHolds(group, segs []string) bool {
	if len(segs) < len(group) {
		return false
	}
	for i, g := range group {
		if g != "{}" && g != segs[i] {
			return false
		}
	}
	return true
}

// moduleText is each module's name on the console and what counts as its
// data (store.ModuleEvidence), in the words the settings screen shows.
var moduleText = map[string]struct{ label, data string }{
	store.ModulePartners:        {"Partners", "partners, partner tiers or partner entries in the audit trail"},
	store.ModuleCapacity:        {"Capacity", "capacity regions, resource classes, hand-entered shapes or capacity entries in the audit trail"},
	store.ModuleContracts:       {"Contracts", "contracts or contract entries in the audit trail"},
	store.ModuleFinance:         {"Finance", "closed periods, reconciliations, an edited account map or finance entries in the audit trail"},
	store.ModuleEInvoice:        {"E-invoicing", "e-invoice documents or e-invoice entries in the audit trail"},
	store.ModuleExternalBilling: {"External billing system", "documents in the commercial outbox or commercial entries in the audit trail"},
}

// ModuleFacts is what the module decision reads at one moment. All of it
// lives in the database or in the chart's configuration, so every replica
// decides the same.
type ModuleFacts struct {
	// Setting is billing_settings.modules; nil = never written.
	Setting []string
	// Evidence is store.ModuleEvidence, read only when Setting is nil.
	Evidence map[string]bool
	// External is true when the commercial provider is the operator's own
	// billing system.
	External bool
}

// ModuleSource reads ModuleFacts; New reads them from the store when
// Deps.Modules is nil.
type ModuleSource interface {
	ModuleFacts(ctx context.Context) (ModuleFacts, error)
}

type storeModules struct{ st *store.Store }

func (s storeModules) ModuleFacts(ctx context.Context) (ModuleFacts, error) {
	if s.st == nil {
		return ModuleFacts{}, errors.New("the engine has no database")
	}
	b, err := s.st.GetBillingSettings(ctx)
	if err != nil {
		return ModuleFacts{}, err
	}
	f := ModuleFacts{Setting: b.Modules, External: b.ExternalCommercial()}
	if f.Setting == nil {
		if f.Evidence, err = s.st.ModuleEvidence(ctx); err != nil {
			return ModuleFacts{}, err
		}
	}
	return f, nil
}

// Where a module's state comes from.
const (
	moduleFromSetting = "setting" // the stored list decides
	moduleFromDefault = "default" // never written: the computed default decides
	moduleRefused     = "refused" // the setting is malformed or could not be read
)

// moduleState is one module as the console shows it and the guard applies it.
type moduleState struct {
	Module  string `json:"module"`
	Label   string `json:"label"`
	Enabled bool   `json:"enabled"`
	Source  string `json:"source"`
	// Reason is the line beside the module's switch on the settings screen.
	Reason string `json:"reason"`
	// Refusal is what every route of the module answers while it is off.
	Refusal string `json:"refusal,omitempty"`
}

// moduleView is the six states at one moment; Error is the sentence of a
// malformed or unreadable setting, "" otherwise.
type moduleView struct {
	States []moduleState
	Error  string
}

func (v moduleView) state(module string) moduleState {
	for _, s := range v.States {
		if s.Module == module {
			return s
		}
	}
	return moduleState{Module: module, Source: moduleRefused, Refusal: "The " + module + " module is not a module of this engine."}
}

// enabled is the list GET /api/v1/me answers, in display order; never nil.
func (v moduleView) enabled() []string {
	out := []string{}
	for _, s := range v.States {
		if s.Enabled {
			out = append(out, s.Module)
		}
	}
	return out
}

// refusals maps every module that is off to its refusal.
func (v moduleView) refusals() map[string]string {
	out := map[string]string{}
	for _, s := range v.States {
		if !s.Enabled {
			out[s.Module] = s.Refusal
		}
	}
	return out
}

// decideModules is the rule. A setting that could not be read or names an
// unknown module refuses all six (fail closed). A written list switches on
// exactly what it names. A setting never written turns a module on by default
// when the installation is operator-central, when the provider's own
// settings use it (an e-invoicing profile, an external commercial provider),
// or when the installation has data of it; otherwise it is off by default.
func decideModules(f ModuleFacts, readErr error, c config.Config) moduleView {
	var v moduleView
	unknown := ""
	for _, m := range f.Setting {
		if !store.ValidModule(m) {
			unknown = m
			break
		}
	}
	switch {
	case readErr != nil:
		v.Error = "The module setting could not be read, so every provider module is refused. Try again; if it persists, the engine's database needs attention."
	case unknown != "":
		v.Error = fmt.Sprintf("The module setting is malformed: it names %q, which is not a module, so every provider module is refused until a sovereign-admin saves the module switches again under Billing settings.", unknown)
	}
	for _, m := range store.Modules {
		t := moduleText[m]
		s := moduleState{Module: m, Label: t.label}
		switch {
		case readErr != nil:
			s.Source = moduleRefused
			s.Reason = fmt.Sprintf("The %s module is refused because the module setting could not be read. Try again; if it persists, the engine's database needs attention.", t.label)
		case unknown != "":
			s.Source = moduleRefused
			s.Reason = fmt.Sprintf("The %s module is refused because the module setting is malformed: it names %q, which is not a module. A sovereign-admin saves the module switches again under Billing settings.", t.label, unknown)
		case f.Setting != nil:
			s.Source, s.Enabled = moduleFromSetting, contains(f.Setting, m)
			s.Reason = "off because it is switched off in the module setting"
			if s.Enabled {
				s.Reason = "on because it is switched on in the module setting"
			}
		default:
			s.Source = moduleFromDefault
			s.Enabled, s.Reason = moduleDefault(m, f, c)
		}
		if !s.Enabled {
			s.Refusal = s.Reason
			if s.Source != moduleRefused {
				s.Refusal = fmt.Sprintf("The %s module is %s. A sovereign-admin turns it on under Billing settings.", t.label, s.Reason)
			}
		}
		v.States = append(v.States, s)
	}
	return v
}

// moduleDefault is the computed default of a module whose setting was never
// written, with the reason the settings screen shows.
func moduleDefault(m string, f ModuleFacts, c config.Config) (bool, string) {
	switch {
	case c.Profile == "operator-central":
		return true, "on by default because this installation is operator-central"
	case m == store.ModuleEInvoice && c.EInvoiceProfile != "":
		return true, fmt.Sprintf("on by default because the e-invoicing profile %q is configured", c.EInvoiceProfile)
	case m == store.ModuleExternalBilling && f.External:
		return true, "on by default because the commercial provider is the operator's own billing system"
	case f.Evidence[m]:
		return true, "on by default because this Sovereign has " + moduleText[m].data
	}
	return false, "off by default because this Sovereign has no " + moduleText[m].data
}

// moduleView decides the six modules from the facts read now.
func (h *Handler) moduleView(ctx context.Context) moduleView {
	src := h.Modules
	if src == nil {
		src = storeModules{h.Store}
	}
	f, err := src.ModuleFacts(ctx)
	if err != nil {
		slog.Warn("module setting could not be read; every provider module is refused", "error", err)
	}
	return decideModules(f, err, h.Config)
}

// moduleRefusal is the body of a refused request.
type moduleRefusal struct {
	Error  string `json:"error"`
	Code   string `json:"code"`
	Module string `json:"module"`
}

// moduleGuard answers every request into a group of a module that is off with
// that module's refusal; every other request reaches next.
func (h *Handler) moduleGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m := moduleOfPath(r.URL.Path); m != "" {
			if s := h.moduleView(r.Context()).state(m); !s.Enabled {
				writeJSON(w, http.StatusNotFound, moduleRefusal{Error: s.Refusal, Code: moduleDisabled, Module: m})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// routeTable is the engine's ServeMux with every pattern it was given, in
// order: the module test walks them through the handler New returns.
type routeTable struct {
	*http.ServeMux
	patterns []string
}

func (t *routeTable) HandleFunc(pattern string, fn func(http.ResponseWriter, *http.Request)) {
	t.patterns = append(t.patterns, pattern)
	t.ServeMux.HandleFunc(pattern, fn)
}

func (t *routeTable) Handle(pattern string, hd http.Handler) {
	t.patterns = append(t.patterns, pattern)
	t.ServeMux.Handle(pattern, hd)
}
