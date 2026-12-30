package huawei

// The savings rules that read this kind's own resources: a stopped instance
// that is still billed, an unattached volume, an unbound address, an
// instance with low CPU and an oversized bandwidth reservation. The engine
// reaches them through Plugin.Recommend; the rules that are the same for
// every kind (unpriced SKUs, stale sources, missing price books) stay in the
// recommend package.
//
// The rules are pure: they read the sourcekind.Input the store gathered and
// return rows; nothing here touches a database. Savings are exact rational
// money rounded once at the end, like every rated amount in this service.

import (
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/chargeback/internal/sourcekind"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// The rule types this kind's rules emit. The recommend package exports the
// same values for the API's readers; TestRuleTypesAgree there holds them
// equal.
const (
	TypeStoppedInstanceBilled = "stopped-instance-billed"
	TypeUnattachedVolume      = "unattached-volume"
	TypeUnboundEIP            = "unbound-eip"
	TypeOversizedBandwidth    = "oversized-bandwidth"
	TypeLowCPU                = "low-cpu-utilisation"
)

// Thresholds of this kind's rules.
const (
	// HoursPerMonth turns an hourly rate into a monthly saving.
	HoursPerMonth = 730
	// LowCPUPct is the 7-day mean CPU % below which an instance is oversized.
	LowCPUPct = 10.0
	// MinCPUSamples is the number of hourly samples a mean needs (two days)
	// before it is trusted.
	MinCPUSamples = 48

	// Oversized-reservation thresholds (#6867).
	//
	// MinTrafficHours is how many hourly traffic samples a reservation
	// needs before it is judged — two days, like the CPU mean. Sizing a
	// pipe off one quiet afternoon is how a recommendation costs a customer
	// an outage.
	MinTrafficHours = 48
	// BandwidthHeadroom is the multiple of the BUSIEST observed hour a
	// suggested size must still cover. A pipe sized at exactly the peak has
	// no room for the next busy hour, so the suggestion doubles it.
	BandwidthHeadroom = 2.0
	// OversizedBandwidthFactor is how far above the headroom-covered peak a
	// reservation must sit before it is worth reporting. At 2 it would fire
	// on ordinary provisioning slack; at 4 the pipe is at least eight times
	// the busiest hour that was actually measured.
	OversizedBandwidthFactor = 4.0
	// MbpsPerGBHour converts one gigabyte moved in an hour into the average
	// megabits per second that took: 1 GB = 10^9 bytes = 8×10^9 bits, over
	// 3600 s, in units of 10^6 bit/s.
	MbpsPerGBHour = 8e9 / 3600 / 1e6
)

// BandwidthLadder is the ladder a suggested reservation is rounded UP to.
// A recommendation to move to 37 Mbps is not actionable; the sizes an
// operator can actually choose are round ones.
var BandwidthLadder = []float64{1, 2, 5, 10, 20, 50, 100, 200, 300, 500, 1000, 2000}

// cloudRules runs this kind's rules in the order the engine has always
// listed them: resource rules, low CPU, oversized bandwidth.
func cloudRules(in sourcekind.Input) []sourcekind.Recommendation {
	books := map[string]store.CustomerBook{}
	for _, b := range in.Books {
		books[b.CustomerID] = b
	}
	rows := []sourcekind.Recommendation{}
	rows = append(rows, resourceRules(in, books)...)
	rows = append(rows, lowCPU(in, books)...)
	rows = append(rows, oversizedBandwidth(in, books)...)
	return rows
}

// ---------------------------------------------------------------------------
// resource rules: stopped-instance-billed, unattached-volume, unbound-eip
// ---------------------------------------------------------------------------

func resourceRules(in sourcekind.Input, books map[string]store.CustomerBook) []sourcekind.Recommendation {
	var out []sourcekind.Recommendation
	for _, r := range in.Resources {
		book := books[r.CustomerID]
		switch r.Kind {
		case KindECS:
			status := strings.ToUpper(attrStr(r.Attrs, "status"))
			if !stoppedStatus(status) || !book.HasBook || book.BillStopped != "compute" {
				continue
			}
			saving, skus, unpriced := resourceSaving(book, r)
			if len(unpriced) == len(skus) {
				// Nothing is billed for it: the premise of the rule does not
				// hold (the unpriced-sku rule reports the missing rate).
				continue
			}
			flavor := attrStr(r.Attrs, "flavor")
			out = append(out, sourcekind.Recommendation{
				ID: TypeStoppedInstanceBilled + ":" + r.CustomerID + ":" + r.ResourceID, Type: TypeStoppedInstanceBilled, Severity: sourcekind.SeverityHigh,
				CustomerID: r.CustomerID, CustomerName: r.CustomerName, ResourceID: r.ResourceID, ResourceName: r.Name, Kind: r.Kind,
				Title:         "Stopped instance is still billed",
				Detail:        fmt.Sprintf("%s (%s) is %s, and price book %s bills stopped compute hours (bill_stopped = compute). Delete the instance, or move the book to storage-only.", label(r), flavor, status, book.BookName),
				MonthlySaving: sourcekind.Money(saving), Currency: book.Currency,
				Evidence: map[string]any{"status": status, "flavor": flavor, "skus": skus, "bill_stopped": book.BillStopped, "hours_per_month": HoursPerMonth},
			})
		case KindEVS:
			if attrStr(r.Attrs, "attached_to") != "" {
				continue
			}
			saving, skus, unpriced := resourceSaving(book, r)
			size := attrNum(r.Attrs, "size_gb")
			ev := map[string]any{"size_gb": size, "volume_type": attrStr(r.Attrs, "volume_type"), "status": attrStr(r.Attrs, "status"), "skus": skus, "hours_per_month": HoursPerMonth}
			if len(unpriced) > 0 {
				ev["unpriced_skus"] = unpriced
			}
			out = append(out, sourcekind.Recommendation{
				ID: TypeUnattachedVolume + ":" + r.CustomerID + ":" + r.ResourceID, Type: TypeUnattachedVolume, Severity: sourcekind.SeverityMedium,
				CustomerID: r.CustomerID, CustomerName: r.CustomerName, ResourceID: r.ResourceID, ResourceName: r.Name, Kind: r.Kind,
				Title:         "Unattached volume",
				Detail:        fmt.Sprintf("%s (%s GB %s) is attached to no instance and is billed while idle. Snapshot it and delete it.", label(r), fmtNum(size), attrStr(r.Attrs, "volume_type")),
				MonthlySaving: sourcekind.Money(saving), Currency: book.Currency, Evidence: ev,
			})
		case KindEIP:
			// Huawei reports an EIP that is bound to no port or instance as
			// status DOWN (ACTIVE = bound and routable). That status is the
			// signal; the inventory carries no association field to test.
			status := strings.ToUpper(attrStr(r.Attrs, "status"))
			if status != "DOWN" {
				continue
			}
			saving, skus, unpriced := resourceSaving(book, r)
			bw := attrNum(r.Attrs, "bandwidth_mbps")
			ev := map[string]any{"status": status, "public_ip_address": attrStr(r.Attrs, "public_ip_address"), "bandwidth_mbps": bw, "bandwidth_name": attrStr(r.Attrs, "bandwidth_name"), "skus": skus, "hours_per_month": HoursPerMonth}
			if len(unpriced) > 0 {
				ev["unpriced_skus"] = unpriced
			}
			out = append(out, sourcekind.Recommendation{
				ID: TypeUnboundEIP + ":" + r.CustomerID + ":" + r.ResourceID, Type: TypeUnboundEIP, Severity: sourcekind.SeverityMedium,
				CustomerID: r.CustomerID, CustomerName: r.CustomerName, ResourceID: r.ResourceID, ResourceName: r.Name, Kind: r.Kind,
				Title:         "Unbound Elastic IP",
				Detail:        fmt.Sprintf("%s is DOWN (bound to nothing) and still billed for the address and %s Mbps of bandwidth. Release it.", label(r), fmtNum(bw)),
				MonthlySaving: sourcekind.Money(saving), Currency: book.Currency, Evidence: ev,
			})
		}
	}
	return out
}

// resourceSaving is what the resource costs per month at the customer's
// rates: Σ over its SKUs of rate × multiplier × 730 h. SKUs the book does
// not price contribute nothing and are returned separately.
func resourceSaving(book store.CustomerBook, r store.LiveResource) (*big.Rat, []string, []string) {
	total := new(big.Rat)
	var skus, unpriced []string
	for _, sku := range SKUsFor(r.Kind, r.Attrs, "") {
		skus = append(skus, sku.Name)
		rate, ok := sourcekind.RateOf(book, sku.Name)
		if !ok {
			unpriced = append(unpriced, sku.Name)
			continue
		}
		total.Add(total, monthly(rate, sku.Multiplier))
	}
	return total, skus, unpriced
}

// ---------------------------------------------------------------------------
// low-cpu-utilisation
// ---------------------------------------------------------------------------

func lowCPU(in sourcekind.Input, books map[string]store.CustomerBook) []sourcekind.Recommendation {
	live := map[string]store.LiveResource{}
	for _, r := range in.Resources {
		live[r.SourceID+"/"+r.ResourceID] = r
	}
	var out []sourcekind.Recommendation
	for _, m := range in.CPUUtil {
		if m.Samples < MinCPUSamples || m.Mean >= LowCPUPct {
			continue
		}
		r, ok := live[m.SourceID+"/"+m.ResourceID]
		if !ok || r.Kind != KindECS {
			continue
		}
		flavor := attrStr(r.Attrs, "flavor")
		smaller, ok := StepDown(flavor)
		if !ok {
			continue
		}
		book := books[r.CustomerID]
		curSKU, smallSKU := "ecs."+flavor, "ecs."+smaller
		ev := map[string]any{"cpu_mean_7d_pct": math.Round(m.Mean*100) / 100, "samples": m.Samples, "flavor": flavor, "suggested_flavor": smaller, "sku": curSKU, "suggested_sku": smallSKU, "hours_per_month": HoursPerMonth}
		saving := new(big.Rat)
		cur, curOK := sourcekind.RateOf(book, curSKU)
		switch {
		case !curOK:
			ev["unpriced"] = true
		default:
			if small, ok := sourcekind.RateOf(book, smallSKU); ok {
				saving = monthly(new(big.Rat).Sub(cur, small), 1)
			} else {
				// The smaller SKU is not on the rate card: assume one size
				// step halves the price, and say so.
				saving = monthly(new(big.Rat).Quo(cur, big.NewRat(2, 1)), 1)
				ev["estimate"] = true
			}
			if saving.Sign() < 0 {
				saving = new(big.Rat)
			}
		}
		out = append(out, sourcekind.Recommendation{
			ID: TypeLowCPU + ":" + r.CustomerID + ":" + r.ResourceID, Type: TypeLowCPU, Severity: sourcekind.SeverityLow,
			CustomerID: r.CustomerID, CustomerName: r.CustomerName, ResourceID: r.ResourceID, ResourceName: r.Name, Kind: r.Kind,
			Title:         "Low CPU utilisation",
			Detail:        fmt.Sprintf("%s averaged %.1f %% CPU over %d hourly samples in the last 7 days on %s. Resize one step down to %s.", label(r), m.Mean, m.Samples, flavor, smaller),
			MonthlySaving: sourcekind.Money(saving), Currency: book.Currency, Evidence: ev,
		})
	}
	return out
}

// sizeLadder is the doubling ladder of flavor sizes.
var sizeLadder = []string{"small", "medium", "large", "xlarge", "2xlarge", "4xlarge", "8xlarge", "16xlarge", "32xlarge", "64xlarge"}

var nxlarge = regexp.MustCompile(`^(\d+)xlarge$`)

// StepDown returns the flavor one size smaller: the size segment of
// "<family>.<size>.<mem>" moves one rung down the ladder (m7n.2xlarge.8 →
// m7n.xlarge.8); a size off the doubling ladder (3xlarge, 6xlarge, 12xlarge)
// moves to the largest rung below it. ok is false when there is no smaller
// size or the flavor has no size segment.
func StepDown(flavor string) (string, bool) {
	parts := strings.Split(flavor, ".")
	for i, p := range parts {
		smaller, isSize, ok := smallerSize(p)
		if !isSize {
			continue
		}
		if !ok {
			return "", false
		}
		parts[i] = smaller
		return strings.Join(parts, "."), true
	}
	return "", false
}

// smallerSize returns the rung below size. isSize reports whether the
// token is a size at all; ok whether a smaller one exists.
func smallerSize(size string) (smaller string, isSize, ok bool) {
	s := strings.ToLower(size)
	for i, l := range sizeLadder {
		if l == s {
			if i == 0 {
				return "", true, false
			}
			return sizeLadder[i-1], true, true
		}
	}
	m := nxlarge.FindStringSubmatch(s)
	if m == nil {
		return "", false, false
	}
	n, _ := strconv.Atoi(m[1])
	best := "xlarge"
	for _, l := range sizeLadder[4:] {
		k, _ := strconv.Atoi(strings.TrimSuffix(l, "xlarge"))
		if k < n {
			best = l
		}
	}
	if n <= 1 {
		best = "large"
	}
	return best, true, true
}

// ---------------------------------------------------------------------------
// oversized-bandwidth
// ---------------------------------------------------------------------------

// oversizedBandwidth reports a reserved pipe that dwarfs the traffic that
// actually crossed it (#6867). On a Sovereign whose reserved bandwidth is
// about forty times its compute, this is the largest saving the product can
// name — and unlike the unbound-address rule it fires on pipes that are in
// use, which is where the money actually sits.
//
// The comparison is against the BUSIEST hour observed, not the mean: a pipe
// has to carry the peak. The suggested size covers that peak with headroom
// and is then rounded up to a size an operator can actually buy.
func oversizedBandwidth(in sourcekind.Input, books map[string]store.CustomerBook) []sourcekind.Recommendation {
	live := map[string]store.LiveResource{}
	for _, r := range in.Resources {
		live[r.SourceID+"/"+r.ResourceID] = r
	}
	var out []sourcekind.Recommendation
	for _, tw := range in.EIPTraffic {
		if tw.Hours < MinTrafficHours {
			continue
		}
		r, ok := live[tw.SourceID+"/"+tw.ResourceID]
		if !ok || (r.Kind != KindEIP && r.Kind != KindBandwidth) {
			continue
		}
		// A traffic-billed pipe reserves nothing, so there is nothing to
		// shrink — it already pays only for what it moved.
		if BillsTraffic(r.Attrs) {
			continue
		}
		// An address on a SHARED pipe does not carry the reservation; the
		// pipe's own resource does, and that is the row this rule reports.
		if r.Kind == KindEIP && SharesBandwidth(r.Attrs) {
			continue
		}
		reserved := attrNum(r.Attrs, "bandwidth_mbps")
		if reserved <= 0 {
			continue
		}
		peakMbps := tw.PeakGB * MbpsPerGBHour
		suggested := SuggestBandwidth(peakMbps)
		if suggested >= reserved || reserved < suggested*OversizedBandwidthFactor {
			continue
		}
		book := books[r.CustomerID]
		ev := map[string]any{
			"reserved_mbps": reserved, "suggested_mbps": suggested,
			"peak_hour_gb": round2(tw.PeakGB), "peak_hour_mbps": round2(peakMbps),
			"mean_hour_mbps": round2(tw.TotalGB / float64(tw.Hours) * MbpsPerGBHour),
			"total_gb":       round2(tw.TotalGB), "hours": tw.Hours,
			"sku": SKUEIPBandwidth, "headroom": BandwidthHeadroom, "hours_per_month": HoursPerMonth,
		}
		saving := new(big.Rat)
		if rate, priced := sourcekind.RateOf(book, SKUEIPBandwidth); priced {
			saving = monthly(rate, reserved-suggested)
		} else {
			// Without a rate the shrink is still worth doing, but this
			// product does not invent a price to make a number look big.
			ev["unpriced"] = true
		}
		out = append(out, sourcekind.Recommendation{
			ID: TypeOversizedBandwidth + ":" + r.CustomerID + ":" + r.ResourceID, Type: TypeOversizedBandwidth, Severity: sourcekind.SeverityHigh,
			CustomerID: r.CustomerID, CustomerName: r.CustomerName, ResourceID: r.ResourceID, ResourceName: r.Name, Kind: r.Kind,
			Title: "Oversized bandwidth reservation",
			Detail: fmt.Sprintf("%s reserves %s Mbps but its busiest hour in the last %d sampled hours moved %s GB — %s Mbps. Drop the reservation to %s Mbps, which still covers that peak %s times over.",
				label(r), fmtNum(reserved), tw.Hours, fmtNum(round2(tw.PeakGB)), fmtNum(round2(peakMbps)), fmtNum(suggested), fmtNum(BandwidthHeadroom)),
			MonthlySaving: sourcekind.Money(saving), Currency: book.Currency, Evidence: ev,
		})
	}
	return out
}

// SuggestBandwidth is the smallest size on the ladder that still covers the
// busiest observed hour with headroom; the top rung when the peak exceeds
// every rung, so the suggestion is never smaller than what was measured.
func SuggestBandwidth(peakMbps float64) float64 {
	want := peakMbps * BandwidthHeadroom
	for _, rung := range BandwidthLadder {
		if rung >= want {
			return rung
		}
	}
	return BandwidthLadder[len(BandwidthLadder)-1]
}

func round2(f float64) float64 { return math.Round(f*100) / 100 }

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// stoppedStatus is the set the cost engine bills as stopped
// (store.costBaseSQL), compared on the upper-cased status.
func stoppedStatus(status string) bool {
	switch status {
	case "SHUTOFF", "STOPPED", "SHUTDOWN":
		return true
	}
	return false
}

func label(r store.LiveResource) string {
	if r.Name != "" {
		return r.Name
	}
	return r.ResourceID
}

func attrStr(attrs map[string]any, key string) string {
	switch v := attrs[key].(type) {
	case nil:
		return ""
	case string:
		return v
	default:
		return fmt.Sprint(v)
	}
}

func attrNum(attrs map[string]any, key string) float64 {
	switch v := attrs[key].(type) {
	case float64:
		return v
	case float32:
		return float64(v)
	case int:
		return float64(v)
	case int64:
		return float64(v)
	case numberLike:
		f, _ := v.Float64()
		return f
	case string:
		f, _ := strconv.ParseFloat(v, 64)
		return f
	}
	return 0
}

// numberLike lets attrs decoded with json.Decoder.UseNumber pass through.
type numberLike interface{ Float64() (float64, error) }

func fmtNum(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// monthly is rate × multiplier × 730 h, exactly.
func monthly(rate *big.Rat, multiplier float64) *big.Rat {
	m := new(big.Rat).SetFloat64(multiplier)
	if m == nil {
		m = new(big.Rat)
	}
	out := new(big.Rat).Mul(rate, m)
	return out.Mul(out, big.NewRat(HoursPerMonth, 1))
}
