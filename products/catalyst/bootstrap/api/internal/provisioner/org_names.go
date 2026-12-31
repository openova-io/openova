package provisioner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// org_names.go — SOV-330: where the names of a Sovereign's Organizations live.
//
// A pool domain for Organizations (a ParentDomain of role org-pool) is given
// whole to one Sovereign. The parent decides once, right after the decision on
// the Sovereign's own zone, and keeps it (Request.OrgNames): local exactly when
// the own zone is delegated (one region or more, NET-200); every deployment
// decided otherwise or created before keeps the central write. The child reads it as the
// kit keys ORG_DNS=local, the one switch of both writers of the names, and
// ORG_POOL_DOMAINS, the pool domains it serves. At T1 the parent delegates each
// pool zone at its registrar to the names of the Sovereign's name servers once
// they answer (StartPoolZoneDelegation); the wipe gives each back
// (RemovePoolZoneDelegation). After T1 no parent is called when an
// Organization is created.

// OrgDNSKitKey carries the decision to the child, OrgDNSLocal is its value for
// a local one (absent otherwise: the central write), and OrgPoolsKitKey the pool
// domains the Sovereign serves (PoolZones).
const (
	OrgDNSKitKey   = "ORG_DNS"
	OrgDNSLocal    = "local"
	OrgPoolsKitKey = "ORG_POOL_DOMAINS"
)

// OrgNames is the parent's kept decision on the names of the Sovereign's
// Organizations; the zero value is the central write of a deployment created
// before SOV-330. Zones are lower case, without a trailing dot.
type OrgNames struct {
	Local     bool     `json:"local,omitempty"`     // every name in a zone the Sovereign's own PowerDNS serves
	PoolZones []string `json:"poolZones,omitempty"` // the pool domains given to it (local), or its served set (central, Decided)
	Delegated []string `json:"delegated,omitempty"` // the pool zones whose name servers the parent set at their registrar
}

// DecideOrgNames decides for req, whose ZoneDelegation is already decided: local exactly when the zone is delegated, with every org-pool domain of req.
func DecideOrgNames(req Request) OrgNames {
	if !req.ZoneDelegation.Delegated() {
		return OrgNames{}
	}
	return OrgNames{Local: true, PoolZones: orgPoolZones(req.ParentDomains)}
}

// orgPoolZones is the names of the org-pool entries of domains, lower case, without a trailing dot, each once, in their order.
func orgPoolZones(domains []ParentDomain) []string {
	out := []string{}
	for _, pd := range domains {
		zone := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(pd.Name)), ".")
		if pd.Role == ParentDomainRoleOrgPool && zone != "" && !slices.Contains(out, zone) {
			out = append(out, zone)
		}
	}
	return out
}

// Who holds a pool domain. A deployment is released when it is wiped and no
// pool zone of it is still delegated; until then it counts. A zone is held
// locally by a deployment that decided local for it and is not released, and
// used centrally by one that is not wiped and is central and serves it (its
// served set; every seeded pool domain for a record without one, which cannot
// be narrowed) or names it as an org-pool entry, or whose own domain is the
// zone or lies under it. Domains are compared as zones. The create's cells of
// the rule are the table of TestTheRuleOfWhoHoldsAPoolDomainAsOneTable; a cell
// the rule leaves open is refused.

// zoneName is name as a zone is compared: lower case, without a trailing dot.
func zoneName(name string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
}

// overlaps reports whether the zones a and b are one, or one lies under the other.
func overlaps(a, b string) bool {
	return a != "" && b != "" && (a == b || strings.HasSuffix(a, "."+b) || strings.HasSuffix(b, "."+a))
}

// Holder is another deployment as the rule reads it: its id, whether it is wiped, and its kept request.
type Holder struct {
	ID      string
	Wiped   bool
	Request Request
}

// Released reports whether h no longer counts: wiped, with no pool zone still delegated.
func (h Holder) Released() bool { return h.Wiped && len(h.Request.OrgNames.Delegated) == 0 }

// NameHolder is the id of the deployment of holders that runs under fqdn now, "" when none does: a wiped record of that name
// destroys nothing under it any more.
func NameHolder(holders []Holder, fqdn string) string {
	for _, h := range holders {
		if !h.Wiped && strings.EqualFold(strings.TrimSpace(h.Request.SovereignFQDN), strings.TrimSpace(fqdn)) {
			return h.ID
		}
	}
	return ""
}

// localZones is the zones h holds locally.
func (h Holder) localZones() []string {
	if !h.Request.OrgNames.Local || h.Released() {
		return nil
	}
	return h.Request.OrgNames.PoolZones
}

// servedZones is the pool domains h serves or names centrally (seeded: the pool domains the parent seeds, served by a central record without a served
// set): its served set and the org-pool entries it names, the first its Applications pool; none when h is local or wiped.
func (h Holder) servedZones(seeded []string) []string {
	if h.Wiped || h.Request.OrgNames.Local {
		return nil
	}
	served := h.Request.OrgNames.PoolZones
	if len(served) == 0 {
		served = seeded
	}
	return slices.Concat(served, orgPoolZones(h.Request.ParentDomains))
}

// heldLocally returns a deployment of others that holds locally a zone match accepts, with that zone; "" when none does.
func heldLocally(others []Holder, match func(zone string) bool) (Holder, string) {
	for _, o := range others {
		for _, zone := range o.localZones() {
			if match(zoneName(zone)) {
				return o, zoneName(zone)
			}
		}
	}
	return Holder{}, ""
}

// HeldLocally reports whether a deployment of others holds zone locally: the wipe of another one never gives it back.
func HeldLocally(others []Holder, zone string) bool {
	_, held := heldLocally(others, func(z string) bool { return z == zoneName(zone) })
	return held != ""
}

// Served is the seeded pool domains, in their order, that no deployment of others holds locally.
func Served(others []Holder, seeded []string) []string {
	out := []string{}
	for _, s := range seeded {
		if _, held := heldLocally(others, func(z string) bool { return overlaps(z, zoneName(s)) }); held == "" {
			out = append(out, zoneName(s))
		}
	}
	return out
}

// OrgPoolRefusal returns why the create req, decided beside others (Decided),
// is refused, "" when it is not, in this order: a local create given a pool
// zone over its own domain (OrgPoolSelfConflict); any create whose own domain,
// or a pool zone it is given (local) or names (central, the first its
// Applications pool), is, or lies under, a zone another holds locally (a wiped
// holder is named with its wipe to run again); a local create given a zone
// another uses centrally, or whose own zone, delegated away from the parent,
// is or lies over a pool domain another serves or names centrally (a case the
// rule leaves open, refused); a central create that would serve nothing. A
// central create is never refused only because a local holder exists.
func OrgPoolRefusal(req Request, others []Holder, seeded []string) string {
	if zone := OrgPoolSelfConflict(req); zone != "" {
		return "the domain " + zone + " is, or lies over, this Sovereign's own domain"
	}
	own := zoneName(req.SovereignFQDN)
	pools := req.OrgNames.PoolZones
	if !req.OrgNames.Local {
		pools = orgPoolZones(req.ParentDomains) // written centrally: its Organizations fall back to the first (TENANT_PARENT_DOMAIN)
	}
	mine := func(z string) bool {
		return overlaps(z, own) || slices.ContainsFunc(pools, func(p string) bool { return overlaps(z, zoneName(p)) })
	}
	if o, zone := heldLocally(others, mine); zone != "" && o.Wiped {
		return "the domain " + zone + " is held by the deployment " + o.ID + ", wiped without giving it back to the parent: run the wipe of " + o.ID + " again"
	} else if zone != "" {
		return "the domain " + zone + " is held locally by the deployment " + o.ID
	}
	for _, o := range others {
		if !req.OrgNames.Local || o.Wiped {
			continue
		}
		served := o.servedZones(seeded)
		for _, used := range append([]string{o.Request.SovereignFQDN}, served...) { // the zones o uses centrally, its own domain first
			for _, zone := range pools {
				if overlaps(zoneName(zone), zoneName(used)) {
					return "the domain " + zoneName(zone) + " is used centrally by the deployment " + o.ID
				}
			}
		}
		for _, used := range served { // left open by the rule: its own zone, delegated away from the parent, over a pool domain o writes centrally
			if used = zoneName(used); own != "" && (used == own || strings.HasSuffix(used, "."+own)) {
				return "the domain " + own + " is used centrally by the deployment " + o.ID
			}
		}
	}
	if !req.OrgNames.Local && len(req.OrgNames.PoolZones) == 0 {
		return "no pool domain the parent seeds is left to serve centrally: each one is held locally by another deployment"
	}
	return ""
}

// OrgPoolSelfConflict returns an Organization pool domain that req, decided local, would be given whole although it is, or lies above or under, req's
// own domain or another of its parent domains: "" when there is none.
func OrgPoolSelfConflict(req Request) string {
	own := []string{zoneName(req.SovereignFQDN)}
	for _, pd := range req.ParentDomains {
		if pd.Role != ParentDomainRoleOrgPool {
			own = append(own, zoneName(pd.Name))
		}
	}
	for _, zone := range req.OrgNames.PoolZones {
		if req.OrgNames.Local && slices.ContainsFunc(own, func(name string) bool { return overlaps(zone, name) }) {
			return zone
		}
	}
	return ""
}

// PoolZoneRegistrar sets the name servers of a pool domain at its registrar
// (through the pool-domain manager, with the parent's own credential); glueIP,
// when set, is the address each name-server host is registered at first (issue
// #900): always the Sovereign's own, never one of the parent's.
type PoolZoneRegistrar interface {
	SetNameServers(ctx context.Context, registrarKind, zone string, nameServers []string, glueIP string) error
}

// Decided returns req with the parent's decisions made as a create keeps them beside others: the mail mode (childMail, ADR-0044), the zone's (DecideZoneDelegation, SOV-310), then the
// Organization names' (DecideOrgNames), a central one with its served set: the org-pool entries it names first, so the first of the set is always its
// Applications pool (the child's TENANT_PARENT_DOMAIN, or the first of ORG_POOL_DOMAINS when it names none), then the seeded ones Served leaves.
func Decided(req Request, others []Holder, seeded []string) (Request, error) {
	var err error
	if req.ZoneDelegation, err = DecideZoneDelegation(req); err != nil {
		return req, err
	}
	if req.OrgNames = DecideOrgNames(req); !req.OrgNames.Local {
		served := orgPoolZones(req.ParentDomains)
		for _, zone := range Served(others, seeded) {
			if !slices.Contains(served, zone) {
				served = append(served, zone)
			}
		}
		req.OrgNames.PoolZones = served
	}
	if req.MailMode, _, err = childMail(req, req.OwnDoc); err != nil {
		return req, err
	}
	return req, nil
}

// CreateRefusal is why a create is refused before anything is reserved: the HTTP status of the answer, and the error and detail of its body.
type CreateRefusal struct {
	Status int
	Error  string
	Detail string
}

// ReadForCreate reads the parent's own variables document once for a create (ReadParentDocument), before anything is reserved (SOV-810): the one
// read the decisions of the create and its first run are made from.
func ReadForCreate(ctx context.Context) (*OwnDocResult, error) {
	own, found, err := ReadParentDocument(ctx)
	if err != nil {
		return nil, err
	}
	return &OwnDocResult{Own: own, Found: found}, nil
}

// DecideCreate makes a create's decisions (Decided) from the one read of ReadForCreate (own, or readErr when the read failed) and returns them, or
// why the create is refused: 503 variables-document-unreadable when the read failed, 409 parent-not-a-mothership when the parent's document does not
// make it a mothership (ErrNotAMothership), 409 mail-mode-not-served when it cannot give the child the mail mode it asked for (ErrMailMode), 500 variables-document-not-built on any other error of the decisions, and 409 org-pool-domain-taken when
// an Organization pool domain is another's (OrgPoolRefusal, SOV-330).
func DecideCreate(req Request, own *OwnDocResult, readErr error, others []Holder, seeded []string) (Request, *CreateRefusal) {
	if readErr != nil {
		return req, &CreateRefusal{Status: http.StatusServiceUnavailable, Error: "variables-document-unreadable", Detail: readErr.Error()}
	}
	decided, err := Decided(req.WithOwnDoc(own), others, seeded)
	if errors.Is(err, ErrNotAMothership) {
		return decided, &CreateRefusal{Status: http.StatusConflict, Error: "parent-not-a-mothership", Detail: err.Error()}
	}
	if errors.Is(err, ErrMailMode) {
		return decided, &CreateRefusal{Status: http.StatusConflict, Error: "mail-mode-not-served", Detail: err.Error()}
	}
	if err != nil {
		return decided, &CreateRefusal{Status: http.StatusInternalServerError, Error: "variables-document-not-built", Detail: err.Error()}
	}
	if why := OrgPoolRefusal(decided, others, seeded); why != "" {
		return decided, &CreateRefusal{Status: http.StatusConflict, Error: "org-pool-domain-taken", Detail: why + ": an Organization pool domain is given whole to one Sovereign"}
	}
	return decided, nil
}

// glueOf returns the one address of servers, the glue each of them is registered with at the registrar: "" when they name none or more than one.
func glueOf(servers []NameServer) string {
	glue := ""
	for i, s := range servers {
		if i > 0 && s.Address != glue {
			return ""
		}
		glue = s.Address
	}
	return glue
}

// ParentNameServers reads the name servers of a zone of the parent's own PowerDNS (internal/powerdns.Client).
type ParentNameServers interface {
	ZoneNameServers(ctx context.Context, zone string) ([]string, error)
}

// ParentNameServersOf is client as the wipe needs it: nil when client is nil or cannot read a zone's name servers.
func ParentNameServersOf(client any) ParentNameServers {
	p, _ := client.(ParentNameServers)
	return p
}

// PoolZonesOwed returns the pool zones of a local decision that are not yet delegated while result names the Sovereign's name servers: the zones
// StartPoolZoneDelegation delegates, also at the parent's start.
func PoolZonesOwed(decision OrgNames, result *Result) []string {
	if !decision.Local || result == nil || len(result.NameServers) == 0 {
		return nil
	}
	out := []string{}
	for _, zone := range decision.PoolZones {
		if !slices.Contains(decision.Delegated, zone) {
			out = append(out, zone)
		}
	}
	return out
}

// registrarKindOf returns the registrar of the pool domain zone in domains, the default registrar when its entry names none.
func registrarKindOf(domains []ParentDomain, zone string) string {
	for _, pd := range domains {
		if strings.EqualFold(strings.TrimSuffix(strings.TrimSpace(pd.Name), "."), zone) && strings.TrimSpace(pd.RegistrarKind) != "" {
			return strings.ToLower(strings.TrimSpace(pd.RegistrarKind))
		}
	}
	return defaultRegistrarKind
}

// registrarNames returns the names of servers as a registrar takes them: without the trailing dot.
func registrarNames(servers []NameServer) []string {
	out := make([]string, 0, len(servers))
	for _, s := range servers {
		out = append(out, strings.TrimSuffix(canonicalZone(s.Name), "."))
	}
	return out
}

// StartPoolZoneDelegation delegates, in the background, each pool zone that
// PoolZonesOwed returns at its registrar to the names of result's name servers
// once each answers for the zone over UDP and TCP, with their one address as
// glue. A run goes on while holder is being installed and for DelegationDeadline
// after that, then keeps its reason there; StopDelegation(zone) ends it. Each wait,
// write and failure is an Event of phase dns-delegation (emit), and written
// gets each zone set. Without a registrar or that address nothing starts and
// an error Event names the zones.
func StartPoolZoneDelegation(reg PoolZoneRegistrar, decision OrgNames, domains []ParentDomain, result *Result, holder DelegationHolder, emit func(Event), written func(zone string)) {
	if emit == nil {
		emit = func(Event) {}
	}
	say := func(level, message string) {
		emit(Event{Time: time.Now().UTC().Format(time.RFC3339), Phase: "dns-delegation", Level: level, Message: message})
	}
	owed := PoolZonesOwed(decision, result)
	if len(owed) == 0 {
		return
	}
	if reg == nil {
		say("error", "the Organization pool domains "+strings.Join(owed, ", ")+" are not delegated: the parent has no client of the pool-domain manager that sets name servers; no Organization name under them resolves")
		return
	}
	servers := append([]NameServer(nil), result.NameServers...)
	names, glue := registrarNames(servers), glueOf(servers)
	if glue == "" {
		say("error", "the Organization pool domains "+strings.Join(owed, ", ")+" are not delegated: the Sovereign's name servers name no one address to register them at (glue), and the registrar is never asked without it")
		return
	}
	// Read before the runs, so a test that replaces them never races the runs.
	d := Delegator{Probe: DelegationProbe, Every: DelegationEvery, Emit: say}
	for _, zone := range owed {
		kind := registrarKindOf(domains, zone)
		startDelegationRun(canonicalZone(zone), holder, func(ctx context.Context) {
			err := d.whenAnswering(ctx, zone, servers, func(emit func(string, string)) error {
				if err := reg.SetNameServers(ctx, kind, zone, names, glue); err != nil {
					return fmt.Errorf("set the name servers of %s at its registrar %s: %w", zone, kind, err)
				}
				emit("info", fmt.Sprintf("the parent delegates the Organization pool domain %s at its registrar %s to %s", zone, kind, strings.Join(names, ", ")))
				return nil
			})
			if holder.ended(ctx, zone, err, say) && written != nil {
				written(zone)
			}
		})
	}
}

// RemovePoolZoneDelegation gives, for the wipe, each pool zone of the kept
// decision (read; a central one sends nothing) that the parent set at its
// registrar (Delegated) back to the name servers of the parent's own zone of
// that name, after ending its run, and forgets it. A zone another deployment
// now holds locally (heldByAnother) is theirs: its run goes on and it is only
// forgotten; a central user of it, or a Sovereign under it, is a reason to give
// it back. A zone never delegated gets no request; one whose give-back fails
// stays delegated, so the wipe may run again. Failures are emitted and returned.
func RemovePoolZoneDelegation(ctx context.Context, reg PoolZoneRegistrar, parent ParentNameServers, read func() OrgNames, domains []ParentDomain, heldByAnother func(zone string) bool, forget func(zone string), emit func(level, message string)) error {
	if emit == nil {
		emit = func(string, string) {}
	}
	if forget == nil {
		forget = func(string) {}
	}
	held := func(zone string) bool { return heldByAnother != nil && heldByAnother(zone) }
	if !read().Local {
		return nil
	}
	for _, zone := range read().PoolZones {
		if !held(zone) {
			StopDelegation(zone)
		}
	}
	var errs []error
	for _, zone := range read().Delegated {
		if held(zone) {
			emit("info", "the Organization pool domain "+zone+" is now held locally by another deployment: it is not given back to the parent, only forgotten here")
			forget(zone)
			continue
		}
		kind := registrarKindOf(domains, zone)
		err := func() error {
			if reg == nil || parent == nil {
				return errors.New("no client of the pool-domain manager or of the parent's PowerDNS is wired")
			}
			servers, err := parent.ZoneNameServers(ctx, zone)
			if err != nil {
				return fmt.Errorf("read the name servers of the parent's zone %s: %w", zone, err)
			}
			if len(servers) == 0 {
				return fmt.Errorf("the parent's zone %s names no name server", zone)
			}
			if err := reg.SetNameServers(ctx, kind, zone, servers, ""); err != nil {
				return fmt.Errorf("set the name servers of %s at its registrar %s: %w", zone, kind, err)
			}
			emit("info", fmt.Sprintf("the Organization pool domain %s is given back to the parent's name servers %s at its registrar %s", zone, strings.Join(servers, ", "), kind))
			return nil
		}()
		if err != nil {
			err = fmt.Errorf("the Organization pool domain %s is not given back to the parent: %w", zone, err)
			emit("error", err.Error()+"; the wipe may run again (idempotent), or set its name servers by hand")
			errs = append(errs, err)
		} else {
			forget(zone)
		}
	}
	return errors.Join(errs...)
}
