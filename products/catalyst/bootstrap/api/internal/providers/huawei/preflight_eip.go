// The NAT EIP pre-flight: every region's egress EIPs, the NAT gateway's and
// the primary control plane's, are chosen BEFORE `tofu plan`, so that
// OpenTofu's state holds the addresses the region egresses through.
//
// Why a choice at all (Wave 5.93, #2445): some EIPs of the Huawei me-east-215
// free pool are refused by third-party IP-reputation lists for Contabo
// 45.151.123.0/24 (harbor.openova.io), so a region whose NAT or control-plane
// EIP is one of them has no egress to harbor and cloudinit stalls.
// catalyst-api runs on Contabo and cannot probe a Huawei EIP's egress (that
// needs an ECS behind the EIP), so the choice reads a blocklist (blocklist()): the static seed
// below, CATALYST_HUAWEI_NAT_EIP_BLOCKLIST=ip1,ip2,..., and the learned store
// of eip_blocklist_store.go (#3722), into which every refused address is
// recorded with a TTL. CATALYST_HUAWEI_NAT_EIP_ROTATE_ALL=true (#3716)
// refuses the first draw of every egress EIP as well, to drain a poisoned
// pool.
//
// Why before the plan: until CLD-G12 (2026-11-21) the choice was a swap right
// after `tofu apply` — allocate a clean EIP, delete the SNAT rule, create a new
// one, delete the old EIP — through the cloud API alone. The state kept the
// deleted EIP and SNAT rule, so every later plan wanted to create both and to
// replace the security-group rules that name the NAT address, and the readers
// of the state (the network registry, the Crossplane adoption claims) named
// an address that no longer existed. Now chooseNATAddresses allocates the EIP
// that tofu would create, with the module's own bandwidth settings, until one
// is not on the blocklist, and returns it as an import: the engine imports it
// into huaweicloud_vpc_eip.nat[<region>] before the plan, the plan creates the
// SNAT rule and the security-group rules from it, and the first apply renames
// its bandwidth to the module's name. After the install a plan shows no change,
// and the wipe's `tofu destroy` deletes the EIP with the rest.
//
// Why the control plane's EIP as well: the refused addresses the choice held
// are released before the plan, and the pool hands a just-released address to
// the very next allocation, which is OpenTofu's. The primary control plane
// egresses through its own EIP (huaweicloud_vpc_eip.cp, main.tf
// egressAddresses), so it is chosen and imported the same way; what OpenTofu
// still allocates are the load balancers' EIPs, which carry no egress.

package huawei

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// hwBlocklistedEIPs is the seed list of Huawei me-east-215 EIPs observed
// 2026-05-25 to be blocklisted for outbound to Contabo 45.151.123.0/24
// (harbor.openova.io). Caller can extend via CATALYST_HUAWEI_NAT_EIP_BLOCKLIST.
var hwBlocklistedEIPs = map[string]bool{
	"212.72.24.48": true, // hw01 ~10-attempt observation, hw03 b-region NAT
	"212.72.24.14": true, // hw01 b-region NAT, hw03 b-region NAT
}

// blocklist returns the merged set of seed + env-supplied + persisted
// (learned) blocklist.
//
// Wave 5.157 (#3722): the third source is the zero-touch fix. The static
// seed only knows .48/.14; the kom4dc free-pool gets poisoned by repeated
// wipe→re-prov cycles (released EIPs stay un-routable to harbor for
// hours), so a fresh prov draws a poisoned IP that ISN'T in the seed.
// chooseNATAddresses RECORDS every EIP it refuses to an on-PVC store
// (eip_blocklist_store.go); merging that store here means prov N's poison
// becomes prov N+1's auto-avoid set — no operator env var, no flux
// suspend. TTL-pruned on load so a recovered EIP ages back in.
func blocklist() map[string]bool {
	out := map[string]bool{}
	for k := range hwBlocklistedEIPs {
		out[k] = true
	}
	if v := os.Getenv("CATALYST_HUAWEI_NAT_EIP_BLOCKLIST"); v != "" {
		for _, ip := range strings.Split(v, ",") {
			ip = strings.TrimSpace(ip)
			if ip != "" {
				out[ip] = true
			}
		}
	}
	// Learned poison persisted across provs on the catalyst-api PVC.
	for ip := range loadPersistedBlocklist(time.Now()) {
		out[ip] = true
	}
	return out
}

// egressEIPs are the module's EIPs through which a region reaches the
// internet, and so harbor.openova.io: the two that egressAddresses names in
// infra/providers/huawei/main.tf, the NAT gateway's (huaweicloud_vpc_eip.nat,
// the workers' SNAT) and the primary control plane's (huaweicloud_vpc_eip.cp,
// bound to it with eip_id, through which its cloud-init pulls). kind is the
// resource's name and bw the infix of its bandwidth name
// (<prefix>-<region>-<bw>-bw). The pre-flight chooses both, so the refused
// addresses it releases before the plan can reach only an EIP that OpenTofu
// still allocates, a load balancer's (elb_primary, elb_console), which carries
// no egress. The control plane's comes first, so the first address asked for is
// the first control plane's (CLD-605).
var egressEIPs = []struct{ kind, bw string }{{"cp", "cp1"}, {"nat", "nat"}}

// eipTarget is one egress EIP of one region that the state does not hold yet.
type eipTarget struct{ code, kind, bw string }

// resource is the module's resource instance of the target.
func (t eipTarget) resource() string {
	return fmt.Sprintf("huaweicloud_vpc_eip.%s[%q]", t.kind, t.code)
}

// The bandwidth of the module's egress EIPs (infra/providers/huawei/main.tf,
// resources huaweicloud_vpc_eip.nat and huaweicloud_vpc_eip.cp, which differ
// in the bandwidth's name alone). An allocated EIP carries the same settings,
// so the import differs from the configuration in the bandwidth's name alone,
// which the first apply changes in place.
const (
	natEIPType          = "5_bgp"
	natBandwidthSize    = 100
	natBandwidthShare   = "PER"
	natBandwidthCharged = "traffic"
)

// egressPrefix is the first part of the name of every egress EIP of spec's
// deployment. The caller has checked that the deployment id has 8 characters.
func egressPrefix(spec providers.ProvisionSpec) string {
	return "catalyst-" + strings.ReplaceAll(strings.TrimSpace(spec.SovereignFQDN), ".", "-") + "-" + spec.DeploymentID[:8]
}

// chooseNATAddresses gives every egress EIP (egressEIPs: the NAT and the
// primary control plane EIP) of every region of spec that the state does not
// hold yet (inState) an address that is not on the blocklist, and returns one
// import per EIP for the engine (providers.PreflightResult).
//
// An EIP that already exists is kept: the module's own (bandwidth
// <prefix>-<region>-<bw>-bw) or one an earlier attempt of this deployment
// allocated (<prefix>-<region>-<bw>-preflight-<n>, not on the blocklist), so a
// retried install allocates nothing twice. Otherwise EIPs are allocated with
// the module's bandwidth settings, one after the other; a refused one is held,
// so that the pool cannot hand the same address back, until every EIP has an
// address. The held ones are recorded to the learned blocklist and released
// before the plan. The pool hands a just-released address to the next
// allocation, and the next allocations are OpenTofu's: since both egress EIPs
// of every region are imported, those are the load balancers' EIPs only.
//
// The hold budget keeps the project within its EIP quota: the EIPs that exist
// (the listing) plus one per EIP still to draw plus the held ones never exceed
// the quota (publicIPQuota; 10 on kom4dc), and at most natMaxHeld are held.
// A draw always has its own room; when the draw is refused and the budget is
// spent, the refused EIP stays held in that room until the release, and that
// one EIP gets no import, so OpenTofu allocates it (from the released
// addresses, so its region may not reach harbor.openova.io). For two regions
// the pre-flight draws four EIPs, so next to the bastion's one five refused
// fit; right after a wipe the pool may hand back the six addresses the wipe
// released (provider.go records them all), and then the sixth falls to
// OpenTofu: the quota leaves no room to step past it.
//
// An EIP of an earlier attempt that is on the blocklist (leftoverEIPs) is held
// from the start and counts as one: it is never imported, and it is released
// with the others once every EIP has a better address (CLD-608).
//
// When the cloud answers that it has no address to give (noAddressFree), the
// choice waits and asks again for the same EIP, on the schedule of
// provisioner.NextTry over the whole choice, and keeps the EIPs it has. When the
// project's quota is the reason, a refused EIP held at that moment takes the
// room the draw needs, so the held ones are released first and none is held
// after that. When the cloud's pool is empty (poolSoldOut), a released address
// would only go to someone else, so the held ones stay. At the end of the
// schedule the error is a *noAddressError with the cloud's answer (CLD-605).
//
// What a choice that failed leaves:
//   - the wait or the time of the run is over: every EIP stays with the
//     installation, by its name. A second try takes the chosen ones up and holds
//     the refused ones, and the wipe removes them all;
//   - a wipe ended the run: every EIP is released;
//   - another cloud call failed: what this call allocated is released; where the
//     pool was empty before, it stays and the chosen ones are returned with the
//     error, because OpenTofu would find nothing in their place.
//
// After ctx ended no address is asked for and no import returned.
func chooseNATAddresses(ctx context.Context, spec providers.ProvisionSpec, inState map[string]bool, progress func(msg string)) ([]providers.StateImport, error) {
	if progress == nil {
		progress = func(string) {}
	}
	// #3716: the signing creds are the bare keys of the credentials map.
	hw := hwCreds{AccessKey: spec.Creds.Get("access_key"), SecretKey: spec.Creds.Get("secret_key"), ProjectID: spec.Creds.Get("project_id"),
		Region: strings.TrimSpace(spec.Creds.Get("region")), Domain: strings.TrimSpace(spec.Creds.Get(provisioner.CloudAPIDomainKey))}
	switch {
	case hw.AccessKey == "":
		return nil, fmt.Errorf("huawei: access_key is required (file cloud-credential.huawei.access_key missing on catalyst-api)")
	case hw.SecretKey == "":
		return nil, fmt.Errorf("huawei: secret_key is required (file cloud-credential.huawei.secret_key missing on catalyst-api)")
	case hw.ProjectID == "":
		return nil, fmt.Errorf("huawei: project_id is required (file cloud-credential.huawei.project_id missing on catalyst-api)")
	case len(spec.DeploymentID) < 8 || strings.TrimSpace(spec.SovereignFQDN) == "":
		return nil, fmt.Errorf("huawei: the NAT EIP pre-flight needs the Sovereign FQDN and a deployment id of at least 8 characters")
	}
	var targets []eipTarget
	for _, r := range spec.Regions {
		code := strings.TrimSpace(r.Code)
		if code == "" {
			code = strings.TrimSpace(r.CloudRegion)
		}
		if code == "" {
			continue
		}
		for _, k := range egressEIPs {
			t := eipTarget{code: code, kind: k.kind, bw: k.bw}
			if inState[t.resource()] {
				progress(fmt.Sprintf("egress EIP %s: the state holds it, nothing to choose", t.resource()))
				continue
			}
			targets = append(targets, t)
		}
	}
	if len(targets) == 0 {
		return nil, nil
	}
	if err := callSettings(&hw, spec.Creds.Get(provisioner.CloudAPIInsecureTLSKey)); err != nil {
		return nil, err
	}
	region := hw.Region
	client := httpClientFor(hw)
	existing, err := listPublicIPs(client, hw, region)
	if err != nil {
		return nil, err
	}
	bl := blocklist()
	rotateAll := strings.EqualFold(strings.TrimSpace(os.Getenv("CATALYST_HUAWEI_NAT_EIP_ROTATE_ALL")), "true")
	if rotateAll {
		progress("Wave 5.156 (#3716): CATALYST_HUAWEI_NAT_EIP_ROTATE_ALL=true — refusing the first EIP drawn for every egress EIP to drain a poisoned free-pool")
	}
	prefix := egressPrefix(spec)
	reused := map[int]rawPublicIP{}
	for i, t := range targets {
		if e, ok := reusableNATEIP(existing, prefix, t, bl); ok {
			reused[i] = e
		}
	}
	// held begins with the leftovers, which the listing counts already.
	held, earlier := leftoverEIPs(existing, prefix, targets, bl)
	leftover := map[string]bool{}
	for _, e := range held {
		leftover[e.ID] = true
		progress(fmt.Sprintf("NAT EIP pre-flight: %s (%s) of an earlier attempt is on the blocklist; it is held and not used", e.Address, e.BandwidthName))
	}
	holdBudget := natMaxHeld
	if len(reused) < len(targets) {
		if room := publicIPQuota(client, hw, region) - len(existing) - (len(targets) - len(reused)) + len(held); room < holdBudget {
			holdBudget = room
		}
	}
	var imports []providers.StateImport
	var chosen []rawPublicIP
	poolEmpty := false // the cloud's pool had no address during this choice
	gaveUp := 0        // the held EIPs that sit in the room of an EIP left to OpenTofu
	release := func(list []rawPublicIP) {
		for _, e := range list {
			if err := deleteEIP(context.WithoutCancel(ctx), client, hw, region, e.ID); err != nil {
				progress(fmt.Sprintf("NAT EIP pre-flight: could not release %s (%s): %v — the wipe's name-prefix purge removes it", e.Address, e.BandwidthName, err))
			}
		}
	}
	// letGo records the held EIPs to the learned blocklist (recordHeld) BEFORE it releases
	// them (Wave 5.157, #3722), so the next prov does not draw them again. The
	// pool hands them to the next allocations: OpenTofu's, for the load
	// balancers' EIPs and an egress EIP that gave up below.
	recordHeld := func() {
		if len(held) == 0 {
			return
		}
		addrs := make([]string, 0, len(held))
		for _, e := range held {
			addrs = append(addrs, e.Address)
		}
		if err := recordPoisonedEIPs(addrs, spec.DeploymentID, time.Now()); err != nil {
			progress(fmt.Sprintf("Wave 5.157: could not persist learned poison %v (non-fatal): %v", addrs, err))
		} else {
			progress(fmt.Sprintf("Wave 5.157 (#3722): recorded %d refused EIP(s) to the learned blocklist", len(addrs)))
		}
	}
	letGo := func() {
		recordHeld()
		release(held)
		held, gaveUp = nil, 0
	}
	// stop leaves the EIPs of a choice that err ended, and returns the chosen
	// ones where OpenTofu is to go on with them (see above).
	stop := func(err error) ([]providers.StateImport, error) {
		var none *noAddressError
		over := errors.As(err, &none) || ctx.Err() != nil
		switch {
		case errors.Is(err, context.Canceled):
			release(held)
			release(chosen)
			return nil, err
		case over || poolEmpty:
			recordHeld() // a second try knows them by it
			if n := len(imports) + len(held); n > 0 {
				progress(fmt.Sprintf("NAT EIP pre-flight: the %d public addresses this installation holds stay with it; a second try goes on with them, and a wipe releases them", n))
			}
			if over {
				return nil, err
			}
			return imports, err
		default:
			release(slices.DeleteFunc(held, func(e rawPublicIP) bool { return leftover[e.ID] }))
			release(chosen)
			return nil, err
		}
	}
	tried := 0 // the draws the cloud refused for want of an address
	draw := func(t eipTarget, n int) (rawPublicIP, error) {
		for {
			if err := ctx.Err(); err != nil {
				return rawPublicIP{}, fmt.Errorf("egress EIP %s: the run ended: %w", t.resource(), err)
			}
			e, err := allocateNATEIP(client, hw, region, fmt.Sprintf("%s-%s-%s-preflight-%d", prefix, t.code, t.bw, n))
			var none *noAddressError
			if !errors.As(err, &none) {
				return e, err
			}
			if poolSoldOut(none.answer) {
				poolEmpty = true
			} else if len(held) > 0 {
				letGo()
				holdBudget = 0
			}
			tried++
			now := time.Now()
			wait, again := provisioner.NextTry(ctx, tried, now)
			if !again {
				return rawPublicIP{}, fmt.Errorf("egress EIP %s: no address after %d tries: %w", t.resource(), tried, err)
			}
			progress(provisioner.NextTryNotice(ctx, fmt.Sprintf("egress EIP %s: the cloud has no public address to give; the %d chosen so far are kept", t.resource(), len(imports)),
				none.answer, tried, now, wait))
			if werr := pauseFor(ctx, wait); werr != nil {
				return rawPublicIP{}, fmt.Errorf("egress EIP %s: the wait for the next try ended (%w): %w", t.resource(), werr, err)
			}
		}
	}
	for i, t := range targets {
		if e, ok := reused[i]; ok {
			progress(fmt.Sprintf("egress EIP %s: keeps %s (%s) of an earlier attempt", t.resource(), e.Address, e.BandwidthName))
			imports = append(imports, providers.StateImport{Address: t.resource(), ID: e.ID, Label: e.Address})
			continue
		}
		// n goes on after the leftovers' numbers, so no two EIPs have one name; a
		// leftover is the refused first draw of ROTATE_ALL too.
		for n := earlier[t] + 1; ; n++ {
			e, err := draw(t, n)
			if err != nil {
				return stop(err)
			}
			if bl[e.Address] || (rotateAll && n == 1) {
				held = append(held, e)
				if len(held)-gaveUp <= holdBudget {
					progress(fmt.Sprintf("egress EIP %s: %s is refused (blocklist or ROTATE_ALL), holding it and drawing again", t.resource(), e.Address))
					continue
				}
				gaveUp++
				progress(fmt.Sprintf("egress EIP %s: %s is refused and the EIP quota leaves no room to hold another (%d held) — OpenTofu allocates it, and region %s may not reach harbor.openova.io", t.resource(), e.Address, len(held), t.code))
				break
			}
			progress(fmt.Sprintf("egress EIP %s: %s (%s), for the plan to import", t.resource(), e.Address, e.ID))
			chosen = append(chosen, e)
			imports = append(imports, providers.StateImport{Address: t.resource(), ID: e.ID, Label: e.Address})
			break
		}
	}
	letGo()
	if err := ctx.Err(); err != nil {
		return stop(fmt.Errorf("egress EIPs: the run ended: %w", err))
	}
	return imports, nil
}

// pauseFor waits between two draws; a variable only so a test need not wait.
var pauseFor = provisioner.Pause

// noAddressError is the cloud's answer that it has no public address to give
// at this moment. A later request can succeed.
type noAddressError struct{ answer string }

func (e *noAddressError) Error() string {
	return "the cloud has no public address to give: " + e.answer
}

// noAddressFree reports whether the cloud's answer to an EIP request says that
// it has no address to give. It is the one place that knows this answer: the
// pre-flight and ClassifyApplyError both ask it. The status is not judged, since
// the code decides:
//   - the project's EIP quota is in use: VPC.0521, OverQuota floatingip,
//     measured as a 409 (docs/ledger/plan/spikes/SOV-750.md);
//   - the cloud's address pool is sold out (poolSoldOut).
//
// Any other answer, also one that reads alike, is a failure with the cloud's
// own words and is not waited for.
func noAddressFree(answer string) bool {
	return strings.Contains(answer, "VPC.0521") || poolSoldOut(answer)
}

// poolSoldOut reports the cloud's answer that no address of its pool is left:
// VPC.0532, "The EIP pool has been sold out and no more ip addresses can be
// allocated." (also read by scripts/prov-preflight.sh). The sentence counts
// alone, because OpenTofu's provider may print it without the code.
func poolSoldOut(answer string) bool {
	return strings.Contains(answer, "VPC.0532") || strings.Contains(answer, "EIP pool has been sold out")
}

// reusableNATEIP returns the EIP of target t that this deployment already
// has: the module's own, or one an earlier attempt allocated that is not on
// the blocklist.
func reusableNATEIP(existing []rawPublicIP, prefix string, t eipTarget, bl map[string]bool) (rawPublicIP, bool) {
	base := prefix + "-" + t.code + "-" + t.bw
	for _, e := range existing {
		if e.BandwidthName == base+"-bw" {
			return e, true
		}
	}
	for _, e := range existing {
		if strings.HasPrefix(e.BandwidthName, base+"-preflight-") && !bl[e.Address] {
			return e, true
		}
	}
	return rawPublicIP{}, false
}

// leftoverEIPs returns the EIPs that an earlier attempt of this deployment
// allocated for targets and that are on the blocklist (reusableNATEIP passes
// them over), and for each target the highest number in their names. One that is
// bound to a port is in use and none of them.
func leftoverEIPs(existing []rawPublicIP, prefix string, targets []eipTarget, bl map[string]bool) ([]rawPublicIP, map[eipTarget]int) {
	var left []rawPublicIP
	last := map[eipTarget]int{}
	for _, t := range targets {
		for _, e := range existing {
			number, ok := strings.CutPrefix(e.BandwidthName, prefix+"-"+t.code+"-"+t.bw+"-preflight-")
			if !ok || !bl[e.Address] || e.PortID != "" || e.Address == bastionEIPAddress {
				continue
			}
			left = append(left, e)
			if n, err := strconv.Atoi(number); err == nil {
				last[t] = max(last[t], n)
			}
		}
	}
	return left, last
}

// natMaxHeld bounds the refused EIPs the NAT pre-flight holds at once (the
// attempts of the former post-apply swap).
const natMaxHeld = 8

// defaultPublicIPQuota is the project's EIP quota when the quota API does not
// answer: kom4dc grants 10.
const defaultPublicIPQuota = 10

// publicIPQuota returns the project's EIP quota (GET quotas?type=publicIp, the
// call VPCQuota makes for VPCs), or defaultPublicIPQuota when it cannot be read.
func publicIPQuota(client *http.Client, hw hwCreds, region string) int {
	url := fmt.Sprintf("%s/v1/%s/quotas?type=publicIp", endpointFor("vpc", region, hw.Domain), hw.ProjectID)
	body, status, err := doSignedRequest(client, hw, http.MethodGet, url, nil)
	if err != nil || status >= 400 {
		return defaultPublicIPQuota
	}
	var decoded struct {
		Quotas struct {
			Resources []struct {
				Type  string `json:"type"`
				Quota int    `json:"quota"`
			} `json:"resources"`
		} `json:"quotas"`
	}
	if json.Unmarshal(body, &decoded) != nil {
		return defaultPublicIPQuota
	}
	for _, r := range decoded.Quotas.Resources {
		if r.Type == "publicIp" && r.Quota > 0 {
			return r.Quota
		}
	}
	return defaultPublicIPQuota
}

// listPublicIPs lists the project's EIPs.
func listPublicIPs(client *http.Client, hw hwCreds, region string) ([]rawPublicIP, error) {
	url := fmt.Sprintf("%s/v1/%s/publicips", endpointFor("vpc", region, hw.Domain), hw.ProjectID)
	body, status, err := doSignedRequest(client, hw, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("list publicips: %w", err)
	}
	if status >= 400 {
		return nil, fmt.Errorf("list publicips: status %d: %s", status, snippet(body, 240))
	}
	var decoded struct {
		PublicIPs []rawPublicIP `json:"publicips"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, fmt.Errorf("decode publicips: %w", err)
	}
	return decoded.PublicIPs, nil
}

// allocateNATEIP allocates one EIP with the bandwidth settings of the module's
// NAT EIP and the given bandwidth name.
func allocateNATEIP(client *http.Client, hw hwCreds, region, name string) (rawPublicIP, error) {
	type publicIP struct {
		Type string `json:"type"`
	}
	type bandwidth struct {
		Name       string `json:"name"`
		Size       int    `json:"size"`
		ShareType  string `json:"share_type"`
		ChargeMode string `json:"charge_mode"`
	}
	req, err := json.Marshal(struct {
		PublicIP  publicIP  `json:"publicip"`
		Bandwidth bandwidth `json:"bandwidth"`
	}{publicIP{natEIPType}, bandwidth{name, natBandwidthSize, natBandwidthShare, natBandwidthCharged}})
	if err != nil {
		return rawPublicIP{}, err
	}
	url := fmt.Sprintf("%s/v1/%s/publicips", endpointFor("vpc", region, hw.Domain), hw.ProjectID)
	resp, status, err := doSignedRequest(client, hw, http.MethodPost, url, req)
	if err == nil && status >= 400 && noAddressFree(string(resp)) {
		return rawPublicIP{}, &noAddressError{answer: fmt.Sprintf("status %d: %s", status, snippet(resp, 240))}
	}
	if err != nil || status >= 400 {
		return rawPublicIP{}, fmt.Errorf("allocate NAT EIP %s: status %d err %v: %s", name, status, err, snippet(resp, 240))
	}
	var decoded struct {
		PublicIP rawPublicIP `json:"publicip"`
	}
	if err := json.Unmarshal(resp, &decoded); err != nil {
		return rawPublicIP{}, fmt.Errorf("decode the allocated NAT EIP %s: %w", name, err)
	}
	if decoded.PublicIP.ID == "" || decoded.PublicIP.Address == "" {
		return rawPublicIP{}, fmt.Errorf("allocate NAT EIP %s: the answer names no id or address: %s", name, snippet(resp, 240))
	}
	decoded.PublicIP.BandwidthName = name
	return decoded.PublicIP, nil
}
