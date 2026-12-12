package store_test

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/commercial"
	"github.com/openova-io/openova/products/chargeback/internal/settle"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// THE STATE TABLE of the wallet attempt (README "The wallet attempt"). ONE
// SOURCE: the table in the README is GENERATED from walletTable below, and
// TestWalletStateTableIsTheREADME fails when the README's block differs from
// what walletTable renders, when a cell has neither a row nor a reason it
// cannot happen, or both. TestIntegrationWalletAttemptTable runs every row as
// the subtest <state>/<event> through ONE harness and compares what it reads
// with the row. Regenerate the README after a change to a row:
//
//	go test ./internal/store -run TestWalletStateTableIsTheREADME -update-readme

var updateREADME = flag.Bool("update-readme", false, "write the wallet state table into ../../README.md")

// walletCell is one cell with a behaviour: a statement whose attempt is in
// state, the event applied, and the five things read after it.
type walletCell struct {
	state, event string
	says         string // the cell's words in the README
	after        string // the latest attempt's state after the event
	status, open string // the statement's status and open amount
	payments     int    // payment rows written
	notes        int    // credit notes written
	asked        int    // requests billing received
	got          string // what the caller got: ok, hold, wallet, conflict, invalid, notfound, other
	trail        string // the last trail entry the event wrote, "-" for none
}

// asked is a requested attempt billing was asked once and whose answer was
// lost: billing took the amount under it (a debit in its ledger), except in
// the declined row, where the first request never reached billing.
const asked = "asked"

var walletStates = []string{"none", store.AttemptRequested, asked, store.AttemptTaken, store.AttemptBooked, store.AttemptDeclined, store.AttemptMismatch, store.AttemptReleased}

var walletEvents = []struct{ key, label string }{
	{"issue", "issue"},
	{"retry", "retry (issue again)"},
	{"no-order", "retry, the Organization's order gone"},
	{"intent", "collection intent"},
	{"settled", "billing: settled"},
	{"declined", "billing: declined after the request lookup"},
	{"not-looked", "billing: refused before the request lookup"},
	{"duplicate-agreeing", "billing: duplicate, agreeing"},
	{"duplicate-disagreeing", "billing: duplicate, another row, the same amount"},
	{"blank-row", "billing: settled without a ledger row"},
	{"collision", "billing: settled under a manual payment's reference, then the booking"},
	{"error", "billing: error or timeout"},
	{"booking", "the booking"},
	{"booking-error", "the booking's database error"},
	{"resolve-book", "sovereign-admin: book the mismatch under a ledger row"},
	{"resolve-release", "sovereign-admin: release the mismatch"},
	{"CreditNote", "CreditNote"},
	{"StatementPayment", "StatementPayment"},
	{"CustomerPayment", "CustomerPayment"},
	{"Allocation", "Allocation"},
	{"AppliedCredit", "AppliedCredit"},
	{"Cancel", "Cancel"},
	{"Void", "Void"},
	{"ReRate", "ReRate"},
	{"Refund", "Refund"},
	{"Dispute", "Dispute upheld"},
	{"ExternalPaid", "billing system import: paid"},
	{"ExternalCancel", "billing system import: cancelled"},
}

var walletAnswerEvents = []string{"settled", "declined", "not-looked", "duplicate-agreeing", "duplicate-disagreeing", "blank-row", "collision", "error"}

var printMissing = flag.Bool("print-missing", false, "also run every cell without a row and print its literal")

// walletImpossible is a kind of cell that cannot happen, with the reason and
// the test that proves the reason.
type walletImpossible struct {
	mark, reason, proof string
	events, states      []string
}

var walletImpossibles = []walletImpossible{
	{"¹", "an attempt is written only for an issued statement, and a statement is issued once: no issue follows an attempt",
		"TestIntegrationWalletAttemptCannotHappen/issued_once",
		[]string{"issue"}, []string{store.AttemptRequested, asked, store.AttemptTaken, store.AttemptBooked, store.AttemptDeclined, store.AttemptMismatch, store.AttemptReleased}},
	{"²", "billing answers only the request the engine made, inside the ask, on a requested attempt under its row lock; the store records an answer only on a requested or taken attempt",
		"TestIntegrationWalletAttemptCannotHappen/answer_only_on_an_asked_attempt",
		walletAnswerEvents, []string{"none", store.AttemptBooked, store.AttemptDeclined, store.AttemptMismatch, store.AttemptReleased}},
	{"³", "only an attempt billing has taken is booked",
		"TestIntegrationWalletAttemptCannotHappen/only_a_taken_attempt_is_booked",
		[]string{"booking", "booking-error"}, []string{"none", store.AttemptRequested, asked, store.AttemptBooked, store.AttemptDeclined, store.AttemptMismatch, store.AttemptReleased}},
}

// The words of the writer cells without an open attempt: no hold, the
// writer's own rules for a wallet Organization.
const (
	sb             = "statement.settlement.booked"
	noHoldNote     = "no hold: the credit note is written"
	noHoldPaid     = "no hold: the payment is booked"
	noHoldNoCredit = "no hold; refused: no credit is kept in the engine"
	noHoldOverOwed = "no hold; refused: the credit note exceeds what is owed"
	noHoldNoReturn = "no hold; refused: the engine hands no money back"
)

var walletTable = []walletCell{
	{"none", "issue", "write the attempt, ask, record, book; paid", "booked", "paid", "0", 1, 0, 1, "ok", sb},
	{"none", "retry", "write the attempt, ask, record, book; paid", "booked", "paid", "0", 1, 0, 1, "ok", sb},
	{"none", "intent", "write the attempt, ask, record, book; paid", "booked", "paid", "0", 1, 0, 1, "ok", sb},
	{"requested", "retry", "ask again, same id and amount; book", "booked", "paid", "0", 1, 0, 1, "ok", sb},
	{"requested", "intent", "ask again, same id and amount; book", "booked", "paid", "0", 1, 0, 1, "ok", sb},
	{"taken", "retry", "book the attempt, billing not asked", "booked", "paid", "0", 1, 0, 0, "ok", sb},
	{"taken", "intent", "book the attempt, billing not asked", "booked", "paid", "0", 1, 0, 0, "ok", sb},
	{"booked", "retry", "paid: nothing open, nothing asked", "booked", "paid", "0", 0, 0, 0, "invalid", "-"},
	{"booked", "intent", "409, nothing to collect", "booked", "paid", "0", 0, 0, 0, "conflict", "-"},
	{"declined", "retry", "a new attempt, a new request id", "booked", "paid", "0", 1, 0, 1, "ok", sb},
	{"declined", "intent", "a new attempt, a new request id", "booked", "paid", "0", 1, 0, 1, "ok", sb},
	{"mismatch", "retry", "409, nothing asked or booked", "mismatch", "issued", "4", 0, 0, 0, "conflict", "-"},
	{"mismatch", "intent", "409, nothing asked or booked", "mismatch", "issued", "4", 0, 0, 0, "conflict", "-"},

	{"requested", "settled", "`taken` with its row", "taken", "issued", "4", 0, 0, 0, "ok", "-"},
	{"requested", "declined", "`declined`, the hold ends", "declined", "issued", "4", 0, 0, 0, "ok", "statement.settlement.declined"},
	{"requested", "duplicate-agreeing", "`taken` with its row", "taken", "issued", "4", 0, 0, 0, "ok", "-"},
	{"requested", "duplicate-disagreeing", "`taken` under the row billing names (nothing recorded to disagree with)", "taken", "issued", "4", 0, 0, 0, "ok", "-"},
	{"requested", "error", "stays `requested`, held", "requested", "issued", "4", 0, 0, 0, "ok", "statement.hook.error"},
	{"taken", "settled", "a late answer, same row: stays `taken`", "taken", "issued", "4", 0, 0, 0, "ok", "-"},
	{"taken", "declined", "contradicts the take: `mismatch`", "mismatch", "issued", "4", 0, 0, 0, "ok", "statement.settlement.mismatch"},
	{"taken", "duplicate-agreeing", "a late answer, same row: stays `taken`", "taken", "issued", "4", 0, 0, 0, "ok", "-"},
	{"taken", "duplicate-disagreeing", "`mismatch`, nothing booked, the trail names both", "mismatch", "issued", "4", 0, 0, 0, "ok", "statement.settlement.mismatch"},
	{"taken", "error", "stays `taken`, held", "taken", "issued", "4", 0, 0, 0, "ok", "statement.hook.error"},
	{"taken", "booking", "the attempt's amount under its row; `booked`", "booked", "paid", "0", 1, 0, 0, "ok", sb},
	{"taken", "booking-error", "nothing of it stays; stays `taken`, held", "taken", "issued", "4", 0, 0, 0, "conflict", "statement.settlement.error"},

	// asked: billing was asked once already (the count committed before the
	// ask) and took the amount under led-1, but its answer never arrived.
	{"asked", "retry", "asked again under the same id: the duplicate's row; book", "booked", "paid", "0", 1, 0, 1, "ok", sb},
	{"asked", "intent", "asked again under the same id: the duplicate's row; book", "booked", "paid", "0", 1, 0, 1, "ok", sb},
	{"asked", "settled", "`taken` with its row", "taken", "issued", "4", 0, 0, 0, "ok", "-"},
	{"asked", "declined", "billing looked the request up and refused: `declined`, the hold ends", "declined", "issued", "4", 0, 0, 0, "ok", "statement.settlement.declined"},
	{"asked", "not-looked", "a second ask refused before the lookup proves nothing: `mismatch`, held", "mismatch", "issued", "4", 0, 0, 0, "ok", "statement.settlement.mismatch"},
	{"asked", "duplicate-agreeing", "`taken` with its row", "taken", "issued", "4", 0, 0, 0, "ok", "-"},
	{"asked", "duplicate-disagreeing", "`taken` under the row billing names (nothing recorded to disagree with)", "taken", "issued", "4", 0, 0, 0, "ok", "-"},
	{"asked", "blank-row", "a take without a ledger row is no answer: stays `requested`, held", "requested", "issued", "4", 0, 0, 0, "ok", "statement.hook.error"},
	{"asked", "collision", "a manual reference is no ledger row: `taken`, then booked beside it; paid", "booked", "paid", "0", 1, 0, 0, "ok", sb},
	{"asked", "error", "stays `requested`, held", "requested", "issued", "4", 0, 0, 0, "ok", "statement.hook.error"},

	// the refusal before billing's request lookup, and the answers that are
	// no answer.
	{"requested", "not-looked", "the first ask refused before the lookup: nothing taken, `declined`", "declined", "issued", "4", 0, 0, 0, "ok", "statement.settlement.declined"},
	{"taken", "not-looked", "contradicts the take: `mismatch`", "mismatch", "issued", "4", 0, 0, 0, "ok", "statement.settlement.mismatch"},
	{"requested", "blank-row", "a take without a ledger row is no answer: stays `requested`, held", "requested", "issued", "4", 0, 0, 0, "ok", "statement.hook.error"},
	{"taken", "blank-row", "a take without a ledger row is no answer: stays `taken`, held", "taken", "issued", "4", 0, 0, 0, "ok", "statement.hook.error"},
	{"requested", "collision", "a manual reference is no ledger row: `taken`, then booked beside it; paid", "booked", "paid", "0", 1, 0, 0, "ok", sb},
	{"taken", "collision", "a late answer, same row: stays `taken`, then booked beside the manual payment; paid", "booked", "paid", "0", 1, 0, 0, "ok", sb},

	// no-order: the Organization has no billing order. Without an open
	// attempt that is decided before one is written, and none is; an open
	// attempt is never answered locally: billing is asked and refuses before
	// its lookup.
	{"none", "no-order", "no attempt written, nothing asked", "none", "issued", "4", 0, 0, 0, "conflict", "-"},
	{"requested", "no-order", "the first ask refused before the lookup: `declined`", "declined", "issued", "4", 0, 0, 1, "ok", "statement.settlement.declined"},
	{"asked", "no-order", "billing was asked 2 times and can no longer find the order: `mismatch`, held", "mismatch", "issued", "4", 0, 0, 1, "ok", "statement.settlement.mismatch"},
	{"taken", "no-order", "book the attempt, billing not asked", "booked", "paid", "0", 1, 0, 0, "ok", sb},
	{"booked", "no-order", "nothing open: no attempt written, nothing asked", "booked", "paid", "0", 0, 0, 0, "conflict", "-"},
	{"declined", "no-order", "no attempt written, nothing asked", "declined", "issued", "4", 0, 0, 0, "conflict", "-"},
	{"mismatch", "no-order", "409, nothing asked or booked", "mismatch", "issued", "4", 0, 0, 0, "conflict", "-"},

	{"none", "CreditNote", noHoldNote, "none", "issued", "3", 0, 1, 0, "ok", "-"},
	{"none", "StatementPayment", noHoldPaid, "none", "issued", "3", 1, 0, 0, "ok", "-"},
	{"none", "CustomerPayment", noHoldPaid, "none", "issued", "3", 1, 0, 0, "ok", "-"},
	{"none", "Allocation", noHoldNoCredit, "none", "issued", "4", 0, 0, 0, "wallet", "-"},
	{"none", "AppliedCredit", "no hold: no credit to apply", "none", "issued", "4", 0, 0, 0, "ok", "-"},
	{"none", "Cancel", noHoldOverOwed, "none", "issued", "4", 0, 0, 0, "wallet", "-"},
	{"none", "Void", noHoldOverOwed, "none", "issued", "4", 0, 0, 0, "wallet", "-"},
	{"none", "ReRate", "no hold; refused: the period is issued", "none", "issued", "4", 0, 0, 0, "conflict", "-"},
	{"none", "Refund", noHoldNoReturn, "none", "issued", "4", 0, 0, 0, "wallet", "-"},
	{"requested", "CreditNote", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"requested", "StatementPayment", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"requested", "CustomerPayment", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"requested", "Allocation", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"requested", "AppliedCredit", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"requested", "Cancel", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"requested", "Void", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"requested", "ReRate", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"requested", "Refund", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"taken", "CreditNote", "409 the hold, nothing written", "taken", "issued", "4", 0, 0, 0, "hold", "-"},
	{"taken", "StatementPayment", "409 the hold, nothing written", "taken", "issued", "4", 0, 0, 0, "hold", "-"},
	{"taken", "CustomerPayment", "409 the hold, nothing written", "taken", "issued", "4", 0, 0, 0, "hold", "-"},
	{"taken", "Allocation", "409 the hold, nothing written", "taken", "issued", "4", 0, 0, 0, "hold", "-"},
	{"taken", "AppliedCredit", "409 the hold, nothing written", "taken", "issued", "4", 0, 0, 0, "hold", "-"},
	{"taken", "Cancel", "409 the hold, nothing written", "taken", "issued", "4", 0, 0, 0, "hold", "-"},
	{"taken", "Void", "409 the hold, nothing written", "taken", "issued", "4", 0, 0, 0, "hold", "-"},
	{"taken", "ReRate", "409 the hold, nothing written", "taken", "issued", "4", 0, 0, 0, "hold", "-"},
	{"taken", "Refund", "409 the hold, nothing written", "taken", "issued", "4", 0, 0, 0, "hold", "-"},
	{"booked", "CreditNote", "refused: it would leave credit in the engine", "booked", "paid", "0", 0, 0, 0, "wallet", "-"},
	{"booked", "StatementPayment", "refused: a paid statement is final", "booked", "paid", "0", 0, 0, 0, "conflict", "-"},
	{"booked", "CustomerPayment", "refused: not an open invoice", "booked", "paid", "0", 0, 0, 0, "wallet", "-"},
	{"booked", "Allocation", "refused: no credit is kept in the engine", "booked", "paid", "0", 0, 0, 0, "wallet", "-"},
	{"booked", "AppliedCredit", "refused: the invoice is paid", "booked", "paid", "0", 0, 0, 0, "conflict", "-"},
	{"booked", "Cancel", "refused: a paid statement is final", "booked", "paid", "0", 0, 0, 0, "conflict", "-"},
	{"booked", "Void", "refused: it would leave credit in the engine", "booked", "paid", "0", 0, 0, 0, "wallet", "-"},
	{"booked", "ReRate", "refused: the period is paid", "booked", "paid", "0", 0, 0, 0, "conflict", "-"},
	{"booked", "Refund", "refused: the engine hands no money back", "booked", "paid", "0", 0, 0, 0, "wallet", "-"},
	{"declined", "CreditNote", noHoldNote, "declined", "issued", "3", 0, 1, 0, "ok", "-"},
	{"declined", "StatementPayment", noHoldPaid, "declined", "issued", "3", 1, 0, 0, "ok", "-"},
	{"declined", "CustomerPayment", noHoldPaid, "declined", "issued", "3", 1, 0, 0, "ok", "-"},
	{"declined", "Allocation", noHoldNoCredit, "declined", "issued", "4", 0, 0, 0, "wallet", "-"},
	{"declined", "AppliedCredit", "no hold: no credit to apply", "declined", "issued", "4", 0, 0, 0, "ok", "-"},
	{"declined", "Cancel", noHoldOverOwed, "declined", "issued", "4", 0, 0, 0, "wallet", "-"},
	{"declined", "Void", noHoldOverOwed, "declined", "issued", "4", 0, 0, 0, "wallet", "-"},
	{"declined", "ReRate", "no hold; refused: the period is issued", "declined", "issued", "4", 0, 0, 0, "conflict", "-"},
	{"declined", "Refund", noHoldNoReturn, "declined", "issued", "4", 0, 0, 0, "wallet", "-"},
	{"mismatch", "CreditNote", "409 the hold, nothing written", "mismatch", "issued", "4", 0, 0, 0, "hold", "-"},
	{"mismatch", "StatementPayment", "409 the hold, nothing written", "mismatch", "issued", "4", 0, 0, 0, "hold", "-"},
	{"mismatch", "CustomerPayment", "409 the hold, nothing written", "mismatch", "issued", "4", 0, 0, 0, "hold", "-"},
	{"mismatch", "Allocation", "409 the hold, nothing written", "mismatch", "issued", "4", 0, 0, 0, "hold", "-"},
	{"mismatch", "AppliedCredit", "409 the hold, nothing written", "mismatch", "issued", "4", 0, 0, 0, "hold", "-"},
	{"mismatch", "Cancel", "409 the hold, nothing written", "mismatch", "issued", "4", 0, 0, 0, "hold", "-"},
	{"mismatch", "Void", "409 the hold, nothing written", "mismatch", "issued", "4", 0, 0, 0, "hold", "-"},
	{"mismatch", "ReRate", "409 the hold, nothing written", "mismatch", "issued", "4", 0, 0, 0, "hold", "-"},
	{"mismatch", "Refund", "409 the hold, nothing written", "mismatch", "issued", "4", 0, 0, 0, "hold", "-"},
	{"none", "Dispute", "no hold: the dispute's credit note is written", "none", "paid", "0", 0, 1, 0, "ok", "-"},
	{"requested", "Dispute", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"taken", "Dispute", "409 the hold, nothing written", "taken", "issued", "4", 0, 0, 0, "hold", "-"},
	{"booked", "Dispute", "refused: nothing is open, the credit note would be 0", "booked", "paid", "0", 0, 0, 0, "invalid", "-"},
	{"declined", "Dispute", "no hold: the dispute's credit note is written", "declined", "paid", "0", 0, 1, 0, "ok", "-"},
	{"mismatch", "Dispute", "409 the hold, nothing written", "mismatch", "issued", "4", 0, 0, 0, "hold", "-"},
	{"none", "ExternalPaid", "no hold: the reported difference is booked as a payment", "none", "paid", "0", 1, 0, 0, "ok", "-"},
	{"requested", "ExternalPaid", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"taken", "ExternalPaid", "409 the hold, nothing written", "taken", "issued", "4", 0, 0, 0, "hold", "-"},
	{"booked", "ExternalPaid", "nothing to book: the reported amount is already paid", "booked", "paid", "0", 0, 0, 0, "ok", "-"},
	{"declined", "ExternalPaid", "no hold: the reported difference is booked as a payment", "declined", "paid", "0", 1, 0, 0, "ok", "-"},
	{"mismatch", "ExternalPaid", "409 the hold, nothing written", "mismatch", "issued", "4", 0, 0, 0, "hold", "-"},
	{"none", "ExternalCancel", "no hold: the statement is cancelled", "none", "cancelled", "4", 0, 0, 0, "ok", "-"},
	{"requested", "ExternalCancel", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"taken", "ExternalCancel", "409 the hold, nothing written", "taken", "issued", "4", 0, 0, 0, "hold", "-"},
	{"booked", "ExternalCancel", "refused: a paid statement is final", "booked", "paid", "0", 0, 0, 0, "conflict", "-"},
	{"declined", "ExternalCancel", "no hold: the statement is cancelled", "declined", "cancelled", "4", 0, 0, 0, "ok", "-"},
	{"mismatch", "ExternalCancel", "409 the hold, nothing written", "mismatch", "issued", "4", 0, 0, 0, "hold", "-"},
	{"asked", "CreditNote", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"asked", "StatementPayment", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"asked", "CustomerPayment", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"asked", "Allocation", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"asked", "AppliedCredit", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"asked", "Cancel", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"asked", "Void", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"asked", "ReRate", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"asked", "Refund", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"asked", "Dispute", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"asked", "ExternalPaid", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"asked", "ExternalCancel", "409 the hold, nothing written", "requested", "issued", "4", 0, 0, 0, "hold", "-"},
	{"released", "retry", "a new attempt, a new request id", "booked", "paid", "0", 1, 0, 1, "ok", sb},
	{"released", "intent", "a new attempt, a new request id", "booked", "paid", "0", 1, 0, 1, "ok", sb},
	{"released", "no-order", "no attempt written, nothing asked", "released", "issued", "4", 0, 0, 0, "conflict", "-"},
	{"released", "CreditNote", noHoldNote, "released", "issued", "3", 0, 1, 0, "ok", "-"},
	{"released", "StatementPayment", noHoldPaid, "released", "issued", "3", 1, 0, 0, "ok", "-"},
	{"released", "CustomerPayment", noHoldPaid, "released", "issued", "3", 1, 0, 0, "ok", "-"},
	{"released", "Allocation", noHoldNoCredit, "released", "issued", "4", 0, 0, 0, "wallet", "-"},
	{"released", "AppliedCredit", "no hold: no credit to apply", "released", "issued", "4", 0, 0, 0, "ok", "-"},
	{"released", "Cancel", noHoldOverOwed, "released", "issued", "4", 0, 0, 0, "wallet", "-"},
	{"released", "Void", noHoldOverOwed, "released", "issued", "4", 0, 0, 0, "wallet", "-"},
	{"released", "ReRate", "no hold; refused: the period is issued", "released", "issued", "4", 0, 0, 0, "conflict", "-"},
	{"released", "Refund", noHoldNoReturn, "released", "issued", "4", 0, 0, 0, "wallet", "-"},
	{"released", "Dispute", "no hold: the dispute's credit note is written", "released", "paid", "0", 0, 1, 0, "ok", "-"},
	{"released", "ExternalPaid", "no hold: the reported difference is booked as a payment", "released", "paid", "0", 1, 0, 0, "ok", "-"},
	{"released", "ExternalCancel", "no hold: the statement is cancelled", "released", "cancelled", "4", 0, 0, 0, "ok", "-"},
	{"mismatch", "resolve-book", "the row booked as one wallet payment; paid; the hold ends", "booked", "paid", "0", 1, 0, 0, "ok", sb},
	{"mismatch", "resolve-release", "released, nothing booked; the hold ends", "released", "issued", "4", 0, 0, 0, "ok", "statement.settlement.released"},
	{"none", "resolve-book", "409: no attempt in mismatch, nothing written", "none", "issued", "4", 0, 0, 0, "conflict", "-"},
	{"none", "resolve-release", "409: no attempt in mismatch, nothing written", "none", "issued", "4", 0, 0, 0, "conflict", "-"},
	{"requested", "resolve-book", "409: only a mismatch is resolved, nothing written", "requested", "issued", "4", 0, 0, 0, "conflict", "-"},
	{"requested", "resolve-release", "409: only a mismatch is resolved, nothing written", "requested", "issued", "4", 0, 0, 0, "conflict", "-"},
	{"asked", "resolve-book", "409: only a mismatch is resolved, nothing written", "requested", "issued", "4", 0, 0, 0, "conflict", "-"},
	{"asked", "resolve-release", "409: only a mismatch is resolved, nothing written", "requested", "issued", "4", 0, 0, 0, "conflict", "-"},
	{"taken", "resolve-book", "409: only a mismatch is resolved, nothing written", "taken", "issued", "4", 0, 0, 0, "conflict", "-"},
	{"taken", "resolve-release", "409: only a mismatch is resolved, nothing written", "taken", "issued", "4", 0, 0, 0, "conflict", "-"},
	{"booked", "resolve-book", "409: no attempt in mismatch, nothing written", "booked", "paid", "0", 0, 0, 0, "conflict", "-"},
	{"booked", "resolve-release", "409: no attempt in mismatch, nothing written", "booked", "paid", "0", 0, 0, 0, "conflict", "-"},
	{"declined", "resolve-book", "409: no attempt in mismatch, nothing written", "declined", "issued", "4", 0, 0, 0, "conflict", "-"},
	{"declined", "resolve-release", "409: no attempt in mismatch, nothing written", "declined", "issued", "4", 0, 0, 0, "conflict", "-"},
	{"released", "resolve-book", "409: no attempt in mismatch, nothing written", "released", "issued", "4", 0, 0, 0, "conflict", "-"},
	{"released", "resolve-release", "409: no attempt in mismatch, nothing written", "released", "issued", "4", 0, 0, 0, "conflict", "-"},
}

// walletTableProblems is every way walletTable and walletImpossibles fail to
// cover the states × events exactly once.
func walletTableProblems() []string {
	var problems []string
	known := map[string]bool{}
	for _, s := range walletStates {
		known["s:"+s] = true
	}
	for _, e := range walletEvents {
		known["e:"+e.key] = true
	}
	seen := map[string]int{}
	for _, r := range walletTable {
		if !known["s:"+r.state] || !known["e:"+r.event] {
			problems = append(problems, fmt.Sprintf("row %s/%s: unknown state or event", r.state, r.event))
		}
		if strings.Contains(r.says, "|") {
			problems = append(problems, fmt.Sprintf("row %s/%s: a pipe in its words", r.state, r.event))
		}
		seen[r.state+"/"+r.event]++
	}
	for _, k := range walletImpossibles {
		for _, e := range k.events {
			for _, s := range k.states {
				seen[s+"/"+e]++
			}
		}
	}
	for _, e := range walletEvents {
		for _, s := range walletStates {
			switch n := seen[s+"/"+e.key]; {
			case n == 0:
				problems = append(problems, fmt.Sprintf("cell %s/%s: neither a row nor a reason it cannot happen", s, e.key))
			case n > 1:
				problems = append(problems, fmt.Sprintf("cell %s/%s: %d rows or reasons, want one", s, e.key, n))
			}
		}
	}
	return problems
}

func walletImpossibleOf(state, event string) (walletImpossible, bool) {
	for _, k := range walletImpossibles {
		if contains(k.events, event) && contains(k.states, state) {
			return k, true
		}
	}
	return walletImpossible{}, false
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// walletTableMarkdown renders the README's block from walletTable.
func walletTableMarkdown() string {
	rows := map[string]walletCell{}
	for _, r := range walletTable {
		rows[r.state+"/"+r.event] = r
	}
	var b strings.Builder
	b.WriteString("<!-- generated from walletTable in internal/store/walletattempt_table_test.go; TestWalletStateTableIsTheREADME fails when this block differs -->\n\n")
	b.WriteString("**The state table.** One column per state of the statement's wallet attempt (`none`: no attempt yet), one row per event. ")
	b.WriteString("Every cell with a behaviour is one row of `walletTable` and runs as the subtest `TestIntegrationWalletAttemptTable/<state>/<event>`, ")
	b.WriteString("through one harness: a wallet Organization's statement of 5 OMR, 1 of it paid before the wallet moved to billing, so 4 is open ")
	b.WriteString("(for the issue, a draft of 4), its attempt brought to the column's state, the event applied, then read. A cell says what happens, then: ")
	b.WriteString("the latest attempt's state after the event · the statement's status and open amount · payments and credit notes written · ")
	b.WriteString("requests billing received · what the caller got (`ok`; `hold`: 409 `a wallet collection of <amount> is in progress for this statement`; ")
	b.WriteString("`wallet`: refused, the wallet is billing's; `conflict`: 409; `invalid`: 400; `notfound`: 404) · the last trail entry the event wrote.\n\n")
	b.WriteString("| event \\ state |")
	for _, s := range walletStates {
		b.WriteString(" " + s + " |")
	}
	b.WriteString("\n|---|")
	for range walletStates {
		b.WriteString("---|")
	}
	b.WriteString("\n")
	behaviour, impossible := 0, 0
	for _, e := range walletEvents {
		b.WriteString("| " + e.label + " |")
		for _, s := range walletStates {
			if r, ok := rows[s+"/"+e.key]; ok {
				behaviour++
				fmt.Fprintf(&b, " %s → `%s` · %s, open %s · payments +%d · notes +%d · asked %d · %s · trail %s |",
					r.says, r.after, r.status, r.open, r.payments, r.notes, r.asked, r.got, r.trail)
				continue
			}
			k, _ := walletImpossibleOf(s, e.key)
			impossible++
			b.WriteString(" cannot happen" + k.mark + " |")
		}
		b.WriteString("\n")
	}
	b.WriteString("\n")
	for _, k := range walletImpossibles {
		fmt.Fprintf(&b, "%s Cannot happen: %s. Proven by `%s`.\n", k.mark, k.reason, k.proof)
	}
	b.WriteString("\nTwo rules make the rest of the table: ONE open attempt per statement (the unique index `payment_intents_one_open_wallet_attempt` refuses a second; ")
	b.WriteString("proven by `TestIntegrationWalletAttemptOneOpen`), and THE HOLD (every writer is refused while the attempt is requested, taken or mismatch; ")
	b.WriteString("proven by the writer rows of those three columns).\n\n")
	fmt.Fprintf(&b, "%d cells: %d cannot happen, %d with a behaviour.\n", len(walletStates)*len(walletEvents), impossible, behaviour)
	return b.String()
}

const (
	walletTableBegin = "<!-- wallet-state-table:begin -->\n"
	walletTableEnd   = "<!-- wallet-state-table:end -->"
)

// The README's state table is walletTable, rendered: one source.
func TestWalletStateTableIsTheREADME(t *testing.T) {
	if p := walletTableProblems(); len(p) > 0 {
		t.Fatalf("the state table does not cover every cell once:\n%s", strings.Join(p, "\n"))
	}
	const path = "../../README.md"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	i, j := strings.Index(doc, walletTableBegin), strings.Index(doc, walletTableEnd)
	if i < 0 || j < i {
		t.Fatalf("%s has no %q ... %q block", path, strings.TrimSpace(walletTableBegin), walletTableEnd)
	}
	want := walletTableMarkdown()
	if have := doc[i+len(walletTableBegin) : j]; have != want {
		if !*updateREADME {
			t.Fatalf("the README's state table is not walletTable rendered; run go test ./internal/store -run TestWalletStateTableIsTheREADME -update-readme\nwant:\n%s", want)
		}
		if err := os.WriteFile(path, []byte(doc[:i+len(walletTableBegin)]+want+doc[j:]), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// tableBilling is billing's wallet route with billing's own ledger: it checks
// that every request names an attempt already written down, still requested,
// for exactly its amount; it refuses before the lookup when the order is
// gone, looks the request id up (a debit under it answers duplicate with its
// row) and otherwise debits the wallet under a new ledger row.
type tableBilling struct {
	t      *testing.T
	st     *store.Store
	asked  int
	mode   string
	rows   int
	ledger map[string][]tableDebit
}

func (g *tableBilling) RequestSettlement(_ context.Context, req settle.Request) (settle.Result, error) {
	g.asked++
	var state, amount, currency, order string
	if err := g.st.DB().QueryRow(`SELECT COALESCE(wallet_state, ''), amount::text, currency, wallet_order FROM payment_intents WHERE id::text = $1`, req.IntentID).Scan(&state, &amount, &currency, &order); err != nil {
		g.t.Errorf("billing was asked under %q before the attempt was written down: %v", req.IntentID, err)
		return settle.Result{}, err
	}
	w, ok1 := new(big.Rat).SetString(amount)
	r, ok2 := new(big.Rat).SetString(strings.TrimSpace(string(req.Amount)))
	if state != store.AttemptRequested || !ok1 || !ok2 || w.Cmp(r) != 0 || req.Currency != currency || req.OrderID != order {
		g.t.Errorf("billing was asked %s %s on order %q under %s, whose attempt is %q for %s %s on order %q", req.Amount, req.Currency, req.OrderID, req.IntentID, state, amount, currency, order)
	}
	if g.mode == "no-order" {
		// The order is gone by the time billing is asked: billing refuses
		// before its request lookup (404 unknown order).
		return settle.Result{Outcome: settle.NotLooked, Gateway: settle.GatewayWallet, Detail: "billing has no such order"}, nil
	}
	if d := g.ledger[req.IntentID]; len(d) > 0 {
		return settle.Result{Outcome: settle.Settled, Gateway: settle.GatewayWallet, Reference: d[0].row, Duplicate: true, Amount: d[0].amount}, nil
	}
	g.rows++
	row := fmt.Sprintf("led-%d", g.rows)
	g.ledger[req.IntentID] = append(g.ledger[req.IntentID], tableDebit{row, req.Amount})
	return settle.Result{Outcome: settle.Settled, Gateway: settle.GatewayWallet, Reference: row}, nil
}

// WalletOrder is the decision before an attempt exists: the Organization's
// order, or none (event no-order), which writes no attempt.
func (g *tableBilling) WalletOrder(context.Context, settle.Request) (string, string, error) {
	if g.mode == "no-order" {
		return "", "the Organization has no order in billing", nil
	}
	return "ord-acme", "", nil
}

// walletRowOf is the ledger row billing wrote when it gave the answer event.
func walletRowOf(event string) string {
	switch event {
	case "duplicate-disagreeing":
		return "led-other"
	case "collision":
		return "B-0"
	}
	return "led-1"
}

// walletTook is whether billing took the amount when it gave the answer
// event: it did unless it refused.
func walletTook(event string) bool {
	return event != "declined" && event != "not-looked"
}

func (g *tableBilling) ConfirmSettlement(context.Context, settle.Confirmation) (settle.Payment, error) {
	return settle.Payment{}, errors.New("not used")
}

func (g *tableBilling) VerifyCallback(*http.Request) (settle.Confirmation, error) {
	return settle.Confirmation{}, errors.New("not used")
}

func (g *tableBilling) SetupMethod(context.Context, settle.SetupRequest) (settle.SetupResult, error) {
	return settle.SetupResult{}, errors.New("not used")
}

func (g *tableBilling) ConfirmMethod(context.Context, settle.MethodConfirmation) (settle.SavedMethod, error) {
	return settle.SavedMethod{}, errors.New("not used")
}

func (g *tableBilling) Settlements(context.Context, time.Time, time.Time) ([]settle.Settlement, error) {
	return nil, errors.New("not used")
}

// walletAnswer is billing's answer an answer event records.
func walletAnswer(event string) store.WalletAnswer {
	switch event {
	case "settled":
		return store.WalletAnswer{Outcome: store.AnswerSettled, Gateway: settle.GatewayWallet, LedgerRow: "led-1"}
	case "declined":
		return store.WalletAnswer{Outcome: store.AnswerDeclined, Gateway: settle.GatewayWallet, Detail: "insufficient funds"}
	case "not-looked":
		return store.WalletAnswer{Outcome: store.AnswerNotLooked, Gateway: settle.GatewayWallet, Detail: "unknown order"}
	case "duplicate-agreeing":
		return store.WalletAnswer{Outcome: store.AnswerSettled, Gateway: settle.GatewayWallet, LedgerRow: "led-1", Duplicate: true}
	case "duplicate-disagreeing":
		return store.WalletAnswer{Outcome: store.AnswerSettled, Gateway: settle.GatewayWallet, LedgerRow: "led-other", Duplicate: true, Amount: "4"}
	case "blank-row":
		return store.WalletAnswer{Outcome: store.AnswerSettled, Gateway: settle.GatewayWallet}
	case "collision":
		return store.WalletAnswer{Outcome: store.AnswerSettled, Gateway: settle.GatewayWallet, LedgerRow: "B-0"}
	}
	return store.WalletAnswer{Outcome: store.AnswerError, Detail: "timeout"}
}

// walletCase is the harness: a statement with its attempt in a state.
type walletCase struct {
	st              *store.Store
	org             store.Customer
	d               store.Statement
	a               store.WalletAttempt
	prior           store.StatementPayment
	reg             *settle.Registry
	bill            *tableBilling
	payments, notes int
	lastAudit       int64
}

func walletCaseIn(t *testing.T, state, event string) *walletCase {
	t.Helper()
	ctx := context.Background()
	st := testdb.Open(t)
	c := &walletCase{st: st, org: walletOrganization(t, st, "acme"), reg: settle.NewRegistry(), bill: &tableBilling{t: t, st: st, mode: event, ledger: map[string][]tableDebit{}}}
	c.reg.Register("stripe", c.bill)
	defer func() {
		// What billing holds for the state: a taken, booked or mismatch
		// attempt was taken under led-1; an asked attempt was taken under
		// the row its event names, except when billing declines it. A
		// mismatch the sovereign-admin releases, and a released attempt, hold
		// nothing in billing: release is the answer when billing's ledger
		// shows no debit for the request.
		switch state {
		case store.AttemptTaken, store.AttemptBooked:
			c.bill.ledger[c.a.ID] = []tableDebit{{"led-1", c.a.Amount}}
			if event == "collision" {
				c.bill.ledger[c.a.ID] = []tableDebit{{walletRowOf(event), c.a.Amount}}
			}
		case store.AttemptMismatch:
			if event != "resolve-release" {
				c.bill.ledger[c.a.ID] = []tableDebit{{"led-1", c.a.Amount}}
			}
		case asked:
			if event != "declined" {
				c.bill.ledger[c.a.ID] = []tableDebit{{walletRowOf(event), c.a.Amount}}
			}
		}
	}()
	if event == "issue" {
		c.d = draft(t, st, c.org.ID, "2026-08-01", "4.000000")
		st.SetWalletOwnedByCommerce(true)
	} else {
		c.d = draft(t, st, c.org.ID, "2026-08-01", "5.000000")
		if _, _, err := st.IssueStatementOnce(ctx, c.d.ID); err != nil {
			t.Fatal(err)
		}
		_, prior, err := st.RecordStatementPayment(ctx, c.d.ID, store.PaymentInput{Amount: "1", PaidAt: time.Now().UTC(), Method: store.PaymentMethodGateway,
			Reference: "B-0", Status: store.PaymentReceived, Gateway: "stripe", Actor: "ops@example"})
		if err != nil {
			t.Fatal(err)
		}
		c.prior = prior
		st.SetWalletOwnedByCommerce(true)
		switch state {
		case store.AttemptTaken:
			if event != "collision" {
				c.a = attemptIn(t, st, c.d.ID, state)
				break
			}
			// taken under billing's row, the text of the manual payment's
			// reference: a manual reference is no ledger row.
			c.a = attemptIn(t, st, c.d.ID, store.AttemptRequested)
			a, err := st.RecordWalletAnswer(ctx, c.a.ID, "gateway:wallet", walletAnswer(event))
			if err != nil || a.State != store.AttemptTaken {
				t.Fatalf("the attempt under the manual payment's reference is %s (%v); want taken", a.State, err)
			}
			c.a = a
		case store.AttemptRequested, store.AttemptMismatch:
			c.a = attemptIn(t, st, c.d.ID, state)
		case asked:
			// billing was asked once: the count was committed before the ask.
			c.a = attemptIn(t, st, c.d.ID, store.AttemptRequested)
			if _, err := st.DB().Exec(`UPDATE payment_intents SET wallet_asks = 1 WHERE id = $1`, c.a.ID); err != nil {
				t.Fatal(err)
			}
			c.a.Asks = 1
		case store.AttemptBooked:
			c.a = attemptIn(t, st, c.d.ID, store.AttemptTaken)
			if _, err := st.BookWalletAttempt(ctx, c.a.ID, store.WalletTriggerIssue, "system", "gateway:wallet"); err != nil {
				t.Fatal(err)
			}
		case store.AttemptDeclined:
			c.a = attemptIn(t, st, c.d.ID, store.AttemptRequested)
			if _, err := st.RecordWalletAnswer(ctx, c.a.ID, "gateway:wallet", walletAnswer("declined")); err != nil {
				t.Fatal(err)
			}
		case store.AttemptReleased:
			c.a = attemptIn(t, st, c.d.ID, store.AttemptMismatch)
			if _, _, err := st.ResolveWalletMismatch(ctx, c.d.ID, store.WalletResolution{Outcome: store.ResolveRelease,
				Reason: "billing's ledger holds nothing", Actor: "ops@example"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	c.payments = paymentsOf(t, st, c.org.ID)
	c.notes = creditRows(t, st, `SELECT count(*) FROM credit_notes WHERE customer_id = $1`, c.org.ID)
	if err := st.DB().QueryRow(`SELECT COALESCE(max(id), 0) FROM audit_log`).Scan(&c.lastAudit); err != nil {
		t.Fatal(err)
	}
	return c
}

// collect is the issue's hook: the wallet Organization's statement collected
// from the wallet.
func (c *walletCase) collect(ctx context.Context, t *testing.T) error {
	cur, err := c.st.GetStatement(ctx, store.OperatorScope, c.d.ID)
	if err != nil {
		return err
	}
	if !c.reg.CollectsFromWallet(c.org, c.st.WalletOwnedByCommerce()) {
		t.Fatal("the wallet Organization does not collect from the wallet")
	}
	_, _, err = c.reg.CollectFromWallet(ctx, c.st, cur, c.org, "", store.WalletTriggerIssue, "system", "system")
	return err
}

func (c *walletCase) apply(t *testing.T, event string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, id, actor := c.st, c.d.ID, "ops@example"
	pay := store.PaymentInput{Amount: "1", PaidAt: time.Now().UTC(), Method: store.PaymentMethodGateway, Status: store.PaymentReceived, Gateway: "stripe", Actor: actor}
	var err error
	switch event {
	case "issue":
		if _, _, err = st.IssueStatementOnce(ctx, id); err == nil {
			err = c.collect(ctx, t)
		}
	case "retry", "no-order":
		err = c.collect(ctx, t)
	case "intent":
		_, err = (&commercial.Intents{Store: st, Commercial: commercial.NewSelector(st, nil), Settlement: c.reg}).Request(ctx,
			commercial.IntentRequest{CustomerID: c.org.ID, Purpose: store.PurposeCollection, StatementID: id, Actor: actor})
	case "settled", "declined", "not-looked", "duplicate-agreeing", "duplicate-disagreeing", "blank-row", "collision", "error":
		if c.a.State != store.AttemptRequested {
			_, err = st.RecordWalletAnswer(ctx, c.a.ID, "gateway:wallet", walletAnswer(event))
		} else {
			// The ask itself: billing answers inside it, and what it took is
			// in its ledger before the answer reaches the engine.
			_, err = st.AskWallet(ctx, c.a.ID, "gateway:wallet", func(a store.WalletAttempt) (store.WalletAnswer, error) {
				if len(c.bill.ledger[a.ID]) == 0 && walletTook(event) {
					amount := a.Amount
					if event == "duplicate-disagreeing" {
						amount = "4"
					}
					c.bill.ledger[a.ID] = []tableDebit{{walletRowOf(event), amount}}
				}
				return walletAnswer(event), nil
			})
		}
		// A manual payment's reference is no ledger row: the answer under
		// its text is taken, and the booking books it beside that payment.
		if event == "collision" && err == nil {
			_, err = st.BookWalletAttempt(ctx, c.a.ID, store.WalletTriggerIssue, "system", "gateway:wallet")
		}
	case "booking":
		_, err = st.BookWalletAttempt(ctx, c.a.ID, store.WalletTriggerIssue, "system", "gateway:wallet")
	case "booking-error":
		const drop = `ALTER TABLE payment_intents DROP CONSTRAINT IF EXISTS bss122_refuse_close`
		t.Cleanup(func() { _, _ = st.DB().Exec(drop) })
		if _, err := st.DB().Exec(`ALTER TABLE payment_intents ADD CONSTRAINT bss122_refuse_close CHECK (wallet_state IS DISTINCT FROM 'booked') NOT VALID`); err != nil {
			t.Fatal(err)
		}
		_, err = st.BookWalletAttempt(ctx, c.a.ID, store.WalletTriggerIssue, "system", "gateway:wallet")
		if _, derr := st.DB().Exec(drop); derr != nil {
			t.Fatal(derr)
		}
	case "resolve-book":
		_, _, err = st.ResolveWalletMismatch(ctx, id, store.WalletResolution{Outcome: store.ResolveBook, LedgerRow: "led-1",
			Reason: "billing's ledger holds led-1 for the request", Actor: actor})
	case "resolve-release":
		_, _, err = st.ResolveWalletMismatch(ctx, id, store.WalletResolution{Outcome: store.ResolveRelease,
			Reason: "billing's ledger holds nothing for the request", Actor: actor})
	case "CreditNote":
		_, err = st.CreateCreditNote(ctx, id, store.CreditNoteInput{Reason: "goodwill", Amount: "1.000000", Kind: store.CreditNotePartial, Actor: actor})
	case "Void":
		_, err = st.CreateCreditNote(ctx, id, store.CreditNoteInput{Reason: "void", Kind: store.CreditNoteFull, Actor: actor})
	case "StatementPayment":
		pay.Reference = "B-1"
		_, _, err = st.RecordStatementPayment(ctx, id, pay)
	case "CustomerPayment":
		pay.Reference = "B-2"
		_, err = st.RecordCustomerPayment(ctx, store.CustomerPaymentInput{CustomerID: c.org.ID, Purpose: store.PurposeCollection, Payment: pay,
			Allocations: []store.AllocationInput{{StatementID: id, Amount: "1"}}})
	case "Allocation":
		_, err = st.AllocatePayment(ctx, c.prior.ID, []store.AllocationInput{{StatementID: id, Amount: "1"}}, false, actor)
	case "AppliedCredit":
		_, err = st.ApplyCredit(ctx, c.org.ID, []string{id}, actor)
	case "Cancel":
		_, _, err = st.CancelStatementBy(ctx, id, "raised in error", actor)
	case "ReRate":
		_, err = st.WriteDraftStatement(ctx, store.StatementDraft{CustomerID: c.org.ID, PeriodStart: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
			PeriodEnd: time.Date(2026, 8, 31, 0, 0, 0, 0, time.UTC), Currency: "OMR", Subtotal: "6.000000", TaxRate: "0", Tax: "0", Total: "6.000000"})
	case "Refund":
		_, err = st.RefundPayment(ctx, c.prior.ID, "returned", actor)
	case "Dispute":
		var dp store.Dispute
		if dp, err = st.OpenDispute(ctx, id, store.DisputeInput{Reason: "not ordered", Actor: actor}); err == nil {
			_, err = st.ResolveDispute(ctx, dp.ID, store.DisputeUpheld, "agreed", actor)
		}
	case "ExternalPaid", "ExternalCancel":
		in := store.ExternalInvoiceStatus{Ref: "EXT-" + id, Actor: actor}
		if event == "ExternalPaid" {
			in.PaidAmount = "5"
		} else {
			in.Status = store.StatusCancelled
		}
		if err = st.SetStatementExternalRef(ctx, id, in.Ref); err == nil {
			_, err = st.ApplyExternalInvoiceStatus(ctx, in)
		}
	default:
		t.Fatalf("unknown event %q", event)
	}
	return err
}

func walletGot(err error, a store.WalletAttempt) string {
	switch {
	case err == nil:
		return "ok"
	case a.ID != "" && errors.Is(err, store.ErrConflict) && strings.Contains(err.Error(), store.WalletHoldRefusal(a.Amount, a.Currency)):
		return "hold"
	case errors.Is(err, store.ErrWalletOwnedByCommerce):
		return "wallet"
	case errors.Is(err, store.ErrConflict):
		return "conflict"
	case errors.Is(err, store.ErrInvalid):
		return "invalid"
	case errors.Is(err, store.ErrNotFound):
		return "notfound"
	}
	return "other"
}

func ratText(d store.Decimal) string {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(string(d)))
	if !ok {
		return fmt.Sprintf("%q", d)
	}
	return r.RatString()
}

// measure reads the five things after the event.
func (c *walletCase) measure(t *testing.T, want walletCell, err error) walletCell {
	t.Helper()
	got := walletCell{state: want.state, event: want.event, says: want.says, asked: c.bill.asked, got: walletGot(err, c.a)}
	db := c.st.DB()
	if qerr := db.QueryRow(`SELECT COALESCE((SELECT wallet_state FROM payment_intents WHERE statement_id = $1 AND wallet_state IS NOT NULL
		ORDER BY created_at DESC, id LIMIT 1), 'none')`, c.d.ID).Scan(&got.after); qerr != nil {
		t.Fatal(qerr)
	}
	s, serr := c.st.GetStatement(context.Background(), store.OperatorScope, c.d.ID)
	if serr != nil {
		t.Fatal(serr)
	}
	got.status, got.open = s.Status, ratText(s.Balance)
	got.payments = paymentsOf(t, c.st, c.org.ID) - c.payments
	got.notes = creditRows(t, c.st, `SELECT count(*) FROM credit_notes WHERE customer_id = $1`, c.org.ID) - c.notes
	if qerr := db.QueryRow(`SELECT COALESCE((SELECT action FROM audit_log WHERE id > $1 ORDER BY id DESC LIMIT 1), '-')`, c.lastAudit).Scan(&got.trail); qerr != nil {
		t.Fatal(qerr)
	}
	return got
}

// walletRowsByValue asserts the row by value: an attempt billing took is
// taken or booked under the very row billing wrote for it, the payment booked
// from it carries that row as its reference, the settled and duplicate-
// agreeing answers leave the attempt under led-1, and a cell whose event
// books (the booking, a sovereign-admin's book) shows the booked payment.
func walletRowsByValue(t *testing.T, c *walletCase, want walletCell) {
	t.Helper()
	rows, err := c.st.DB().Query(`SELECT pi.id::text, pi.wallet_state, pi.wallet_ledger_row, COALESCE(p.reference, ''), COALESCE(p.gateway, '')
		FROM payment_intents pi LEFT JOIN payments p ON p.id = pi.payment_id
		WHERE pi.statement_id = $1 AND pi.wallet_state IN ('taken', 'booked')`, c.d.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	booked := 0
	for rows.Next() {
		var id, state, row, ref, gateway string
		if err := rows.Scan(&id, &state, &row, &ref, &gateway); err != nil {
			t.Fatal(err)
		}
		if debits := c.bill.ledger[id]; len(debits) != 1 || debits[0].row != row {
			t.Errorf("ROW: the %s attempt is under the row %q; billing wrote %+v", state, row, debits)
		}
		if (want.event == "settled" || want.event == "duplicate-agreeing") && row != "led-1" {
			t.Errorf("ROW: billing answered led-1 and the %s attempt is under %q", state, row)
		}
		if state == store.AttemptBooked {
			booked++
			if ref != row || gateway != settle.GatewayWallet {
				t.Errorf("ROW: the booked attempt's payment is %q from %q; want the reference %q from the wallet", ref, gateway, row)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if (want.event == "booking" || want.event == "resolve-book" || want.event == "collision") && want.after == store.AttemptBooked && booked != 1 {
		t.Errorf("ROW: the %s cell books, and %d booked attempts carry a payment", want.event, booked)
	}
	// The collision: billing's row is the text of a manual payment's
	// reference, and the wallet payment is booked under it BESIDE that one.
	if want.event == "collision" {
		var wallet, other int
		if err := c.st.DB().QueryRow(`SELECT count(*) FILTER (WHERE gateway = 'wallet' AND amount = $3::numeric), count(*) FILTER (WHERE gateway <> 'wallet')
			FROM payments WHERE customer_id = $1 AND reference = $2`, c.org.ID, walletRowOf(want.event), string(c.a.Amount)).Scan(&wallet, &other); err != nil {
			t.Fatal(err)
		}
		if wallet != 1 || other != 1 {
			t.Errorf("ROW: under %s are %d wallet payments of %s and %d other payments; want one of each", walletRowOf(want.event), wallet, c.a.Amount, other)
		}
	}
}

func (r walletCell) literal() string {
	return fmt.Sprintf("{%q, %q, %q, %q, %q, %q, %d, %d, %d, %q, %q},", r.state, r.event, r.says, r.after, r.status, r.open, r.payments, r.notes, r.asked, r.got, r.trail)
}

// Every cell with a behaviour, through the one harness.
func TestIntegrationWalletAttemptTable(t *testing.T) {
	if p := walletTableProblems(); len(p) > 0 && !*printMissing {
		t.Fatalf("the state table does not cover every cell once:\n%s", strings.Join(p, "\n"))
	}
	for _, want := range walletTable {
		t.Run(want.state+"/"+want.event, func(t *testing.T) {
			c := walletCaseIn(t, want.state, want.event)
			err := c.apply(t, want.event)
			t.Logf("the caller got: %v", err)
			if got := c.measure(t, want, err); got != want {
				t.Errorf("the cell differs (error %v)\n got  %s\n want %s", err, got.literal(), want.literal())
			}
			// The money invariant, the last line of every row.
			for _, p := range moneyProblems(t, c.st, c.d.ID, c.bill.ledger) {
				t.Errorf("MONEY: %s", p)
			}
			walletRowsByValue(t, c, want)
			// A second ask refused before billing's lookup is a mismatch
			// that says so: billing may have taken the amount.
			if want.state == asked && (want.event == "no-order" || want.event == "not-looked") {
				a, err := c.st.GetWalletAttempt(context.Background(), c.a.ID)
				if err != nil || a.Asks != 2 || !strings.Contains(a.Detail, "billing was asked 2 times and can no longer find the order; whether it took the amount is not known") {
					t.Errorf("the mismatch says %q after %d asks (%v), want billing's two asks and that the take is not known", a.Detail, a.Asks, err)
				}
			}
		})
	}
	if !*printMissing {
		return
	}
	have := map[string]bool{}
	for _, r := range walletTable {
		have[r.state+"/"+r.event] = true
	}
	for _, e := range walletEvents {
		for _, s := range walletStates {
			if _, no := walletImpossibleOf(s, e.key); no || have[s+"/"+e.key] {
				continue
			}
			t.Run("missing/"+s+"/"+e.key, func(t *testing.T) {
				c := walletCaseIn(t, s, e.key)
				err := c.apply(t, e.key)
				got := c.measure(t, walletCell{state: s, event: e.key, says: "?"}, err)
				t.Logf("LITERAL %s (error %v)", got.literal(), err)
				for _, p := range moneyProblems(t, c.st, c.d.ID, c.bill.ledger) {
					t.Logf("MISSING-MONEY %s/%s: %s", s, e.key, p)
				}
			})
		}
	}
}

// The three kinds of cell that cannot happen, each reason proven.
func TestIntegrationWalletAttemptCannotHappen(t *testing.T) {
	ctx := context.Background()
	t.Run("issued_once", func(t *testing.T) {
		st, org, d := walletStatement(t, "4.000000")
		again, transitioned, err := st.IssueStatementOnce(ctx, d.ID)
		if err != nil || transitioned || again.Status != store.StatusIssued {
			t.Fatalf("a second issue = %s, %v, %v; want the issued statement, not issued again", again.Status, transitioned, err)
		}
		_, err = st.WriteDraftStatement(ctx, store.StatementDraft{CustomerID: org.ID, PeriodStart: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
			PeriodEnd: time.Date(2026, 8, 31, 0, 0, 0, 0, time.UTC), Currency: "OMR", Subtotal: "6.000000", TaxRate: "0", Tax: "0", Total: "6.000000"})
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("a draft over the issued period = %v; want ErrConflict", err)
		}
		dr := draft(t, st, org.ID, "2026-09-01", "3.000000")
		if a, _, err := st.WalletAttemptFor(ctx, dr.ID, "", "ops@example", "ord-acme"); err == nil {
			t.Fatalf("an attempt for a draft = %+v; want it refused", a)
		}
		if n := creditRows(t, st, `SELECT count(*) FROM payment_intents WHERE statement_id = $1`, dr.ID); n != 0 {
			t.Fatalf("attempts for the draft = %d, want 0", n)
		}
	})
	// one Organization, one statement per state
	inState := func(t *testing.T, st *store.Store, org store.Customer, period, state string) store.WalletAttempt {
		t.Helper()
		d := draft(t, st, org.ID, period, "4.000000")
		if _, _, err := st.IssueStatementOnce(ctx, d.ID); err != nil {
			t.Fatal(err)
		}
		switch state {
		case store.AttemptBooked:
			a := attemptIn(t, st, d.ID, store.AttemptTaken)
			b, err := st.BookWalletAttempt(ctx, a.ID, store.WalletTriggerIssue, "system", "gateway:wallet")
			if err != nil {
				t.Fatal(err)
			}
			a.State, a.PaymentID = store.AttemptBooked, b.Payment.ID
			return a
		case store.AttemptDeclined:
			a, err := st.RecordWalletAnswer(ctx, attemptIn(t, st, d.ID, store.AttemptRequested).ID, "gateway:wallet", walletAnswer("declined"))
			if err != nil {
				t.Fatal(err)
			}
			return a
		case store.AttemptTaken:
			// a row of its own: led-1 is the booked statement's payment
			a, err := st.RecordWalletAnswer(ctx, attemptIn(t, st, d.ID, store.AttemptRequested).ID, "gateway:wallet",
				store.WalletAnswer{Outcome: store.AnswerSettled, Gateway: settle.GatewayWallet, LedgerRow: "led-" + period})
			if err != nil || a.State != store.AttemptTaken {
				t.Fatalf("attempt = %+v, %v; want taken", a, err)
			}
			return a
		}
		return attemptIn(t, st, d.ID, state)
	}
	states := []string{store.AttemptBooked, store.AttemptDeclined, store.AttemptMismatch, store.AttemptTaken, store.AttemptRequested}
	periods := []string{"2026-08-01", "2026-09-01", "2026-10-01", "2026-11-01", "2026-12-01"}
	const nobody = "00000000-0000-0000-0000-000000000000"
	setup := func(t *testing.T) (*store.Store, store.Customer, map[string]store.WalletAttempt) {
		st := testdb.Open(t)
		st.SetWalletOwnedByCommerce(true)
		org := walletOrganization(t, st, "acme")
		in := map[string]store.WalletAttempt{}
		for i, s := range states {
			in[s] = inState(t, st, org, periods[i], s)
		}
		return st, org, in
	}
	t.Run("answer_only_on_an_asked_attempt", func(t *testing.T) {
		st, org, in := setup(t)
		before := paymentsOf(t, st, org.ID)
		for _, s := range []string{store.AttemptBooked, store.AttemptDeclined, store.AttemptMismatch} {
			for _, e := range walletAnswerEvents {
				if _, err := st.RecordWalletAnswer(ctx, in[s].ID, "gateway:wallet", walletAnswer(e)); !errors.Is(err, store.ErrConflict) {
					t.Errorf("answer %s on a %s attempt = %v; want ErrConflict", e, s, err)
				}
				if a, err := st.GetWalletAttempt(ctx, in[s].ID); err != nil || a.State != s {
					t.Errorf("after answer %s the attempt is %s, %v; want %s", e, a.State, err, s)
				}
			}
		}
		for _, e := range walletAnswerEvents {
			if _, err := st.RecordWalletAnswer(ctx, nobody, "gateway:wallet", walletAnswer(e)); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("answer %s with no attempt = %v; want ErrNotFound", e, err)
			}
		}
		asked := false
		a, err := st.AskWallet(ctx, in[store.AttemptTaken].ID, "gateway:wallet", func(store.WalletAttempt) (store.WalletAnswer, error) {
			asked = true
			return walletAnswer("settled"), nil
		})
		if err != nil || asked || a.State != store.AttemptTaken {
			t.Errorf("AskWallet on a taken attempt = %s, %v, asked %v; want taken and billing not asked", a.State, err, asked)
		}
		if n := paymentsOf(t, st, org.ID); n != before {
			t.Errorf("payments = %d, want %d", n, before)
		}
	})
	t.Run("only_a_taken_attempt_is_booked", func(t *testing.T) {
		st, org, in := setup(t)
		before := paymentsOf(t, st, org.ID)
		for _, s := range []string{store.AttemptRequested, store.AttemptDeclined, store.AttemptMismatch} {
			if _, err := st.BookWalletAttempt(ctx, in[s].ID, store.WalletTriggerIssue, "system", "gateway:wallet"); !errors.Is(err, store.ErrConflict) {
				t.Errorf("booking a %s attempt = %v; want ErrConflict", s, err)
			}
		}
		b, err := st.BookWalletAttempt(ctx, in[store.AttemptBooked].ID, store.WalletTriggerIssue, "system", "gateway:wallet")
		if err != nil || b.Booked || b.Payment.ID != in[store.AttemptBooked].PaymentID {
			t.Errorf("booking a booked attempt = %+v, %v; want its payment %d and nothing booked", b, err, in[store.AttemptBooked].PaymentID)
		}
		if _, err := st.BookWalletAttempt(ctx, nobody, store.WalletTriggerIssue, "system", "gateway:wallet"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("booking no attempt = %v; want ErrNotFound", err)
		}
		if n := paymentsOf(t, st, org.ID); n != before {
			t.Errorf("payments = %d, want %d", n, before)
		}
	})
}
