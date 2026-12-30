package focusfile

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/collector"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// The FOCUS columns the importer reads, by their names in versions 1.0 to
// 1.4. Every other column of the file, the cost columns among them, is
// ignored: the ledger holds quantities, and a price comes from the source's
// price book.
const (
	colBillingPeriodStart = "BillingPeriodStart"
	colBillingPeriodEnd   = "BillingPeriodEnd"
	colChargeCategory     = "ChargeCategory"
	colChargeClass        = "ChargeClass"
	colPeriodStart        = "ChargePeriodStart"
	colPeriodEnd          = "ChargePeriodEnd"
	colSkuID              = "SkuId"
	colQuantity           = "ConsumedQuantity"
	colUnit               = "ConsumedUnit"
	colResourceID         = "ResourceId"
	colResourceType       = "ResourceType"
	colServiceCategory    = "ServiceCategory"
	colServiceSubcategory = "ServiceSubcategory"
	colRegionID           = "RegionId"
)

// requiredColumns must all be in the header; the other columns read are
// optional, and a file without one is not an error.
var requiredColumns = []string{colPeriodStart, colPeriodEnd, colSkuID, colQuantity, colUnit, colServiceCategory}

// The reasons an import gives for a usage row it does not write.
const (
	// ReasonNoQuantity: the row's ConsumedQuantity is empty.
	ReasonNoQuantity = "no-quantity"
	// ReasonBadQuantity: ConsumedQuantity is not a decimal number, or the
	// ledger cannot hold it (or the sum it makes with earlier rows of the
	// same resource, SKU and period).
	ReasonBadQuantity = "bad-quantity"
	// ReasonNoUnit: the row has a quantity but no ConsumedUnit.
	ReasonNoUnit = "no-unit"
	// ReasonNoSKU: the row's SkuId is empty.
	ReasonNoSKU = "no-sku"
	// ReasonBadPeriod: a charge period bound is empty or not a date, or the
	// charge period does not end after it starts; or a billing period bound
	// the row gives is not a date, or the billing period does not end after
	// it starts.
	ReasonBadPeriod = "bad-period"
	// ReasonUnitConflict: an earlier row of the file has the same resource,
	// SKU and period start in another unit.
	ReasonUnitConflict = "unit-conflict"
)

// usageCategory is the ChargeCategory of the rows the importer reads.
const usageCategory = "Usage"

// correctionClass is the ChargeClass of a row that corrects a charge of an
// earlier bill.
const correctionClass = "Correction"

// ImportFile implements collector.FileImporter: it reads a FOCUS bill file
// and writes its usage rows to the ledger of src, in one call to the store's
// ImportUsage, which holds the source for the import's transaction.
//
// A row is read when the file has no ChargeCategory column or the row's
// value is Usage; rows of another category (purchases, taxes, credits,
// adjustments) are not usage and are not counted. Rows counts the usage rows
// read, Skipped those not written with the reason of each, and Written the
// ledger rows written.
//
// A ledger row is keyed by resource, SKU, period start, billing period and
// charge class, and its resource id is always the row's ResourceId, so every
// reader that sums or attributes by resource sees all of a resource's rows.
// A row whose ChargeClass is Correction is of the class correction with the
// BillingPeriodStart of its bill as billing period, so a correction replaces
// neither the charge it corrects nor a correction of that charge in another
// bill, and they all add. An ordinary charge whose ChargePeriodStart lies
// outside its billing period (from BillingPeriodStart up to BillingPeriodEnd,
// or with no upper bound when the row has no BillingPeriodEnd), a charge
// billed late, is of the class charge with that billing period the same way.
// An ordinary charge inside its billing period, or of a row without
// BillingPeriodStart, is of the class charge with an empty billing period:
// the billing periods of one source do not overlap, so two bills never write
// the same such key, and a bill imported before the billing period was kept
// is booked once when imported again. Rows of one file that share a key (a period
// split between a commitment and the on-demand rate, or two corrections of
// one charge in one bill) are one ledger row whose quantity is their exact
// sum; the first of them gives the other values and the raw_ref
// "<name>:<row>", with the header as row 1. Importing the same file again
// therefore writes the same keys with the same values.
//
// Only a correction may have a negative ConsumedQuantity, and a correction
// must name its bill. A file that is not CSV, is empty, lacks a required
// column, has a negative quantity on a row that is not a correction or has a
// correction without a BillingPeriodStart date is refused as a whole with an
// error wrapping store.ErrInvalid that names the row, and nothing is written.
func (p *Plugin) ImportFile(ctx context.Context, src collector.Source, name string, r io.Reader) (collector.ImportResult, error) {
	res := collector.ImportResult{SkippedReasons: map[string]int{}}
	if p.Store == nil {
		return res, errors.New("the file kind has no store to write bill files to")
	}
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	header, err := cr.Read()
	if errors.Is(err, io.EOF) {
		return res, fmt.Errorf("%w: the bill file %s is empty", store.ErrInvalid, name)
	}
	if err != nil {
		return res, readFailed("the header", name, err)
	}
	cols := columnIndex(header)
	var missing []string
	for _, c := range requiredColumns {
		if _, ok := cols[c]; !ok {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		return res, fmt.Errorf("%w: the bill file %s has no column %s, which FOCUS requires", store.ErrInvalid, name, strings.Join(missing, ", "))
	}

	type key struct {
		resource, sku string
		start         time.Time
		period, class string
	}
	type entry struct {
		rec    store.UsageRecord
		micros *big.Int
	}
	var order []key
	byKey := map[key]*entry{}
	skip := func(reason string) {
		res.Skipped++
		res.SkippedReasons[reason]++
	}

	for row := 2; ; row++ {
		fields, err := cr.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return collector.ImportResult{SkippedReasons: map[string]int{}},
				readFailed("row "+strconv.Itoa(row), name, err)
		}
		cell := func(col string) string {
			i, ok := cols[col]
			if !ok || i >= len(fields) {
				return ""
			}
			return strings.TrimSpace(fields[i])
		}
		if _, ok := cols[colChargeCategory]; ok && !strings.EqualFold(cell(colChargeCategory), usageCategory) {
			continue
		}
		res.Rows++

		correction := strings.EqualFold(cell(colChargeClass), correctionClass)
		billCell := cell(colBillingPeriodStart)
		bill, okBill := parseTime(billCell)
		if correction && !okBill {
			return collector.ImportResult{SkippedReasons: map[string]int{}},
				fmt.Errorf("%w: row %d of the bill file %s is a %s without a BillingPeriodStart date (%q); a correction is booked under the billing period of the bill it arrives in",
					store.ErrInvalid, row, name, correctionClass, billCell)
		}
		qty := cell(colQuantity)
		if qty == "" {
			skip(ReasonNoQuantity)
			continue
		}
		micros, ok := parseQuantity(qty)
		if !ok {
			skip(ReasonBadQuantity)
			continue
		}
		if micros.Sign() < 0 && !correction {
			return collector.ImportResult{SkippedReasons: map[string]int{}},
				fmt.Errorf("%w: row %d of the bill file %s has the negative ConsumedQuantity %s; only a row whose ChargeClass is %s may be negative",
					store.ErrInvalid, row, name, qty, correctionClass)
		}
		unit := cell(colUnit)
		if unit == "" {
			skip(ReasonNoUnit)
			continue
		}
		skuID := cell(colSkuID)
		if skuID == "" {
			skip(ReasonNoSKU)
			continue
		}
		start, okStart := parseTime(cell(colPeriodStart))
		end, okEnd := parseTime(cell(colPeriodEnd))
		if !okStart || !okEnd || !end.After(start) {
			skip(ReasonBadPeriod)
			continue
		}
		inBill := true
		if billCell != "" {
			if !okBill {
				skip(ReasonBadPeriod)
				continue
			}
			inBill = !start.Before(bill)
			if endCell := cell(colBillingPeriodEnd); endCell != "" {
				billEnd, ok := parseTime(endCell)
				if !ok || !billEnd.After(bill) {
					skip(ReasonBadPeriod)
					continue
				}
				inBill = inBill && start.Before(billEnd)
			}
		}

		sku := SkuPrefix + skuID
		resourceID := cell(colResourceID)
		if resourceID == "" {
			resourceID = "sku:" + skuID
		}
		chargeClass, period := store.ChargeClassCharge, ""
		switch {
		case correction:
			chargeClass, period = store.ChargeClassCorrection, bill.Format(time.RFC3339)
		case !inBill:
			period = bill.Format(time.RFC3339)
		}
		category := cell(colServiceCategory)
		k := key{resourceID, sku, start, period, chargeClass}
		if e, seen := byKey[k]; seen {
			if e.rec.Unit != unit {
				skip(ReasonUnitConflict)
				continue
			}
			sum := new(big.Int).Add(e.micros, micros)
			if !inLedgerRange(sum) {
				skip(ReasonBadQuantity)
				continue
			}
			e.micros = sum
			continue
		}
		kind := cell(colResourceType)
		if kind == "" {
			kind = category
		}
		byKey[k] = &entry{
			rec: store.UsageRecord{
				CustomerID:    src.CustomerID,
				SourceID:      src.ID,
				ResourceID:    resourceID,
				ResourceKind:  kind,
				SKU:           sku,
				Unit:          unit,
				WindowStart:   start,
				WindowEnd:     end,
				Region:        cell(colRegionID),
				RawRef:        name + ":" + strconv.Itoa(row),
				ChargeClass:   chargeClass,
				BillingPeriod: period,
				MeterClass:    Class(category, cell(colServiceSubcategory)),
			},
			micros: micros,
		}
		order = append(order, k)
	}

	recs := make([]store.UsageRecord, 0, len(order))
	for _, k := range order {
		e := byKey[k]
		e.rec.Quantity = store.Decimal(formatMicros(e.micros))
		recs = append(recs, e.rec)
	}
	n, err := p.Store.ImportUsage(ctx, src.ID, recs)
	if err != nil {
		return collector.ImportResult{SkippedReasons: map[string]int{}},
			fmt.Errorf("writing the usage of the bill file %s: %w", name, err)
	}
	res.Written = n
	for _, k := range order {
		e := byKey[k]
		p.classes.Store(e.rec.SKU, e.rec.MeterClass)
	}
	return res, nil
}

// readFailed names a failed read of part of the bill file. A CSV syntax
// error makes the file invalid (store.ErrInvalid); any other error is the
// reader's own (the upload ended early or passed its size cap) and is
// wrapped as it is, so the caller can tell the two apart.
func readFailed(part, name string, err error) error {
	var syntax *csv.ParseError
	if errors.As(err, &syntax) {
		return fmt.Errorf("%w: %s of the bill file %s cannot be read as CSV: %w", store.ErrInvalid, part, name, err)
	}
	return fmt.Errorf("%s of the bill file %s cannot be read: %w", part, name, err)
}

// columnIndex maps each column name of the header to its position; the
// first of two equal names wins. A byte-order mark before the first name
// and blanks around a name are not part of it.
func columnIndex(header []string) map[string]int {
	cols := make(map[string]int, len(header))
	for i, h := range header {
		if i == 0 {
			h = strings.TrimPrefix(h, "\ufeff")
		}
		h = strings.TrimSpace(h)
		if _, dup := cols[h]; !dup {
			cols[h] = i
		}
	}
	return cols
}

// quantityShape is a plain decimal number with an optional sign and an
// optional exponent of at most two digits. The length cap and the exponent
// cap keep a hostile cell from making the exact arithmetic expensive.
var quantityShape = regexp.MustCompile(`^[+-]?([0-9]+\.?[0-9]*|\.[0-9]+)([eE][+-]?[0-9]{1,2})?$`)

const maxQuantityLength = 64

// The ledger column is NUMERIC(20,6): six decimals, and fewer than 10^14 in
// magnitude. A quantity is held as an integer count of millionths, rounded
// half away from zero as the column rounds.
var (
	million      = big.NewInt(1_000_000)
	ledgerMicros = new(big.Int).Exp(big.NewInt(10), big.NewInt(20), nil) // 10^14 in millionths
)

// parseQuantity reads a ConsumedQuantity as millionths; false when it is
// not a decimal number or the ledger cannot hold it.
func parseQuantity(s string) (*big.Int, bool) {
	if len(s) > maxQuantityLength || !quantityShape.MatchString(s) {
		return nil, false
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return nil, false
	}
	n := new(big.Int).Mul(r.Num(), million)
	neg := n.Sign() < 0
	n.Abs(n)
	d := r.Denom()
	// round(n/d) half away from zero = floor((2n + d) / 2d)
	n.Lsh(n, 1).Add(n, d)
	n.Quo(n, new(big.Int).Lsh(d, 1))
	if neg {
		n.Neg(n)
	}
	if !inLedgerRange(n) {
		return nil, false
	}
	return n, true
}

// inLedgerRange reports whether the ledger column can hold micros millionths.
func inLedgerRange(micros *big.Int) bool {
	return new(big.Int).Abs(micros).Cmp(ledgerMicros) < 0
}

// formatMicros writes millionths as the shortest plain decimal: no exponent,
// no trailing zero after the point, "0" for zero.
func formatMicros(micros *big.Int) string {
	sign := ""
	if micros.Sign() < 0 {
		sign = "-"
	}
	digits := new(big.Int).Abs(micros).String()
	if len(digits) < 7 {
		digits = strings.Repeat("0", 7-len(digits)) + digits
	}
	whole, frac := digits[:len(digits)-6], strings.TrimRight(digits[len(digits)-6:], "0")
	if frac == "" {
		return sign + whole
	}
	return sign + whole + "." + frac
}

// timeLayouts are the date forms a period bound may take: FOCUS writes ISO
// 8601 in UTC; a bound with no zone is read as UTC.
var timeLayouts = []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"}

// parseTime reads a period bound; false when it is empty or not a date.
func parseTime(s string) (time.Time, bool) {
	for _, layout := range timeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}
