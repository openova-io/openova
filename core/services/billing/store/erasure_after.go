package store

import (
	"errors"

	"github.com/lib/pq"
)

// How the address of an erased person is recognised in a text, and what keeps
// it out of billing afterwards (BSS-641). Both stand in the database: a late
// event, a repeated delivery, a session that is still open and a replica of an
// older release all write through it, and none of them has to know the rule.
//
// Billing keeps no list of erased addresses. erased_addresses holds the digest
// of each (ErasureAddressDigest), which the report names: a text that is
// written is searched for addresses, and the digest of each says whether it is
// one that was erased. The table is billing's own: the requests in the outbox
// carry the same digest, but a sent event may be deleted. It refers to no other
// table, so the end of a kept record takes no digest with it.
//
// The digest is salted with the erasure's random id and has no secret key: the
// database itself compares, also for a replica of an older release, and a key
// would have to lie beside the digests. Who can read the table can test an
// address he already knows.

// erasedCustomerCode is the SQLSTATE with which the database refuses a purchase
// of an erased customer.
const erasedCustomerCode = "BE001"

// IsCustomerErased says whether err is the refusal of a purchase because the
// customer was erased. Nothing was written.
func IsCustomerErased(err error) bool {
	var refused *pq.Error
	return errors.As(err, &refused) && refused.Code == erasedCustomerCode
}

// erasureGate is the lock between an erasure and the writers of a text that
// may name a person. A writer holds it shared until its transaction ends, the
// erasure alone: no text is written between the search and the commit.
const erasureGate = `hashtext('billing erasure ' || current_schema())`

// erasureTakesTheGate is the erasure's side. The gate is taken after the
// customer's row, and a writer may hold a row the erasure wants while it waits
// for the gate. The erasure gives way before the database looks for a deadlock
// (1 s): it rolls back whole and the bus delivers its request again.
const erasureTakesTheGate = `SELECT set_config('lock_timeout', '500ms', true), pg_advisory_xact_lock(` + erasureGate + `)::text`

// erasureFunction makes the replacement of a function safe where two replicas
// start at once.
func erasureFunction(definition string) string {
	return `SELECT pg_advisory_xact_lock(hashtext('billing erasure functions')); CREATE OR REPLACE FUNCTION ` + definition
}

// erasureLetters is what a letter or a digit is beside an address, for a
// bracket expression: also outside ASCII, whatever the collation, but not the
// signs there, such as a typographic quote or an Arabic comma.
const erasureLetters = `A-Za-z0-9\u00AA\u00B5\u00BA\u00C0-\u00D6\u00D8-\u00F6\u00F8-\u060B\u060D-\u061A\u0620-\u06D3\u06D5-\u1FFF` +
	`\u2C00-\u2DFF\u3040-\uFDFF\uFE70-\uFEFE\uFF10-\uFF19\uFF21-\uFF3A\uFF41-\uFF5A\uFF66-\uFFDC\U00010000-\U0001EFFF\U00020000-\U0003FFFF`

// erasureEscapedSigns are the two hexadecimal digits of an ASCII character that
// is no letter, no digit and none of % + - . _
const erasureEscapedSigns = `(?:[01][0-9A-Fa-f]|2[0-46-9AaCcFf]|3[A-Fa-f]|40|5[B-Eb-e]|60|7[B-Fb-f])`

// erasureRemembers fills the table from the erasures that billing has done,
// at each start: from the requests that are still there, and from the record
// of an erasure whose last answer is missing.
const erasureRemembers = `INSERT INTO erased_addresses (erasure_id, address_digest)
	SELECT e.id, o.payload->>'addressDigest' FROM customer_erasures e JOIN event_outbox o ON o.payload->>'erasureId' = e.id
	 WHERE o.subject = '` + ErasureRequestedSubject + `' AND e.billing_answer IS NOT NULL AND o.payload->>'addressDigest' <> ''
	UNION
	SELECT id, address_digest FROM customer_erasures WHERE billing_answer IS NOT NULL AND address_digest <> ''
	ON CONFLICT DO NOTHING`

// erasureGuards are the migrations of this file, one statement each, so that
// no start holds the locks of two tables at once.
var erasureGuards = []string{
	`CREATE TABLE IF NOT EXISTS erased_addresses (
		erasure_id TEXT NOT NULL,
		address_digest TEXT NOT NULL,
		PRIMARY KEY (erasure_id, address_digest)
	)`,

	// Billing's answer and the digest are written together, whichever release
	// erases.
	erasureFunction(`billing_remember_erased() RETURNS trigger AS $$
BEGIN
	INSERT INTO erased_addresses (erasure_id, address_digest) VALUES (NEW.id, NEW.address_digest) ON CONFLICT DO NOTHING;
	RETURN NULL;
END
$$ LANGUAGE plpgsql`),
	`CREATE OR REPLACE TRIGGER customer_erasures_remember AFTER INSERT OR UPDATE OF billing_answer ON customer_erasures
		FOR EACH ROW WHEN (NEW.billing_answer IS NOT NULL AND NEW.address_digest <> '') EXECUTE FUNCTION billing_remember_erased()`,
	erasureRemembers,

	// billing_address_pattern matches an address in a text or in the text of a
	// JSON document, in upper and lower case, percent-encoded, and with a plus
	// part of its own (p1+news@ is the mailbox p1@).
	//
	// before: a letter, a digit, or one of . _ % + - ' that follows one, makes
	// it the end of a longer address (o'p1@, a.p1@). An apostrophe, a full stop
	// or a dash that follows none is punctuation. The escape of a sign (\n,
	// %3C) is that sign; the escape of anything else counts as a letter.
	//
	// after: a full stop and a letter go on with a longer domain
	// (example.com.om), but a capital and a small letter begin a sentence, and
	// one letter or a number alone is no domain. A dash goes on only where
	// another full stop follows.
	erasureFunction(`billing_address_pattern(address TEXT, json BOOLEAN) RETURNS TEXT AS $$
	SELECT CASE WHEN json AND left(address, 1) ~ '[bfnrtuBFNRTU]' THEN '(?<!(?:^|[^\\])(?:\\\\)*\\)' ELSE '' END
	    || '(?:(?<![` + erasureLetters + `](?:\.?[_%+''\-])*\.?)'
	    || '|(?<=(?:^|[^\\])(?:\\\\)*\\(?:[bfnrt]|u00` + erasureEscapedSigns + `)(?:\.?[_%+''\-])*\.?)'
	    || '|(?<=%` + erasureEscapedSigns + `(?:\.?[_+''\-])*\.?))'
	    || string_agg(CASE
	           WHEN c = '@' THEN '(?:(?:\+|%2[Bb])[A-Za-z0-9._%+''=\-]*)?(?:@|%40|\\u0040)'
	           WHEN c = '+' THEN '(?:\+|%2[Bb])'
	           WHEN lower(c) <> upper(c) AND length(upper(c)) = 1 THEN '[' || lower(c) || upper(c) || ']'
	           WHEN c ~ '[A-Za-z0-9]' OR ascii(c) > 126 THEN c
	           ELSE '\' || c END, '' ORDER BY i)
	    || '(?![` + erasureLetters + `]|-[` + erasureLetters + `\-]*\.[` + erasureLetters + `])'
	    || '(?:(?!\.[` + erasureLetters + `])|(?=\.(?:[A-Z][a-z]|(?:[A-Za-z]|[0-9]+)\.?(?:$|[^` + erasureLetters + `.\-]))))'
	  FROM regexp_split_to_table(address, '') WITH ORDINALITY AS x(c, i)
$$ LANGUAGE sql STABLE`),

	// billing_erase_address puts alias where the pattern finds the address. It
	// leaves what an account has now: that address itself, and a longer one
	// around the place found (ann+shop@example.com, ann@example.com.au), which
	// is another person's however the pattern reads it.
	erasureFunction(`billing_erase_address(t TEXT, address TEXT, json BOOLEAN, alias TEXT) RETURNS TEXT AS $$
DECLARE
	pattern TEXT := billing_address_pattern(address, json);
	at INT := 1;
	first INT;
	after INT;
	head TEXT;
	hit TEXT;
	tail TEXT;
BEGIN
	LOOP
		first := regexp_instr(t, pattern, at);
		IF first IS NULL OR first = 0 THEN
			RETURN t;
		END IF;
		after := regexp_instr(t, pattern, at, 1, 1);
		hit := lower(regexp_replace(regexp_replace(substr(t, first, after - first), '%40|\\u0040', '@', 'gi'), '%2b', '+', 'gi'));
		head := regexp_replace(regexp_replace(right(left(t, first - 1), 400), '%2b', '+', 'gi'), '%27|\\u0027', '''', 'gi');
		head := lower(regexp_replace(head, '%` + erasureEscapedSigns + `|\\(?:u[0-9A-Fa-f]{4}|.)', ' ', 'g'));
		tail := lower(substr(t, after, 256));
		IF EXISTS (
			SELECT 1 FROM (SELECT lower(btrim(email)) AS email FROM customers WHERE email <> '') c, LATERAL (SELECT strpos(c.email, hit) AS p) x
			 WHERE p > 0
			   AND right(head, p - 1) = left(c.email, p - 1)
			   AND starts_with(tail, substr(c.email, p + length(hit)))
			   AND substr(tail, length(c.email) - length(hit) - p + 2, 1) !~ '[` + erasureLetters + `]'
		) THEN
			at := after;
		ELSE
			t := left(t, first - 1) || alias || substr(t, after);
			at := first + length(alias);
		END IF;
	END LOOP;
END
$$ LANGUAGE plpgsql`),

	// billing_without_erased returns a text without the addresses of erased
	// persons. addresses is every reading of what stands beside an @; which of
	// them is one, the digest decides, and what goes, billing_erase_address. The
	// longest goes first: it may be an erased address with a plus part.
	erasureFunction(`billing_without_erased(t TEXT, json BOOLEAN) RETURNS TEXT AS $$
DECLARE
	erased RECORD;
BEGIN
	IF t IS NULL OR t !~* '@|%40|\\u0040' THEN
		RETURN t;
	END IF;
	FOR erased IN
		WITH parts AS MATERIALIZED (
			SELECT p, i FROM regexp_split_to_table(
				regexp_replace(regexp_replace(t, '%40|\\u0040', '@', 'gi'), '%2b', '+', 'gi'), '@') WITH ORDINALITY AS x(p, i)
		), sides AS MATERIALIZED (
			SELECT DISTINCT lower(substring(right(a.p, 64) from '[^[:space:]<>"(),:;\\]+$')) AS person,
			       lower(substring(left(b.p, 255) from '^[^[:space:]<>"(),:;\\/?&=%'']+')) AS domain
			  FROM parts a JOIN parts b ON b.i = a.i + 1
		), addresses AS MATERIALIZED (
			SELECT DISTINCT substr(person, f, u - f + 1) || '@' || left(domain, d) AS address
			  FROM sides, generate_series(1, length(person)) f, generate_series(f, length(person)) u, generate_series(1, length(domain)) d
			 WHERE (u = length(person) OR substr(person, u + 1, 1) = '+')
			   AND (d = length(domain) OR substr(domain, d + 1, 1) !~ '[a-z0-9]')
		)
		SELECT a.address, e.erasure_id
		  FROM erased_addresses e
		  JOIN addresses a ON e.address_digest = encode(sha256(convert_to(e.erasure_id || ':' || a.address, 'UTF8')), 'hex')
		 ORDER BY length(a.address) DESC, a.address, e.erasure_id
	LOOP
		t := billing_erase_address(t, erased.address, json, 'erased:' || erased.erasure_id);
	END LOOP;
	RETURN t;
END
$$ LANGUAGE plpgsql`),

	// billing_erased_person returns the pseudonym where a user id is written
	// as the person who did something and that customer is erased. A user id that
	// is the address of an account now means that account.
	erasureFunction(`billing_erased_person(person TEXT) RETURNS TEXT AS $$
	SELECT COALESCE((SELECT 'erased:' || e.id FROM customer_erasures e JOIN customers c ON c.user_id = e.user_id
		WHERE e.user_id = person AND e.billing_answer IS NOT NULL AND c.email = ''
		  AND NOT EXISTS (SELECT 1 FROM customers a WHERE lower(btrim(a.email)) = lower(btrim(person)))
		ORDER BY e.requested_at DESC LIMIT 1), billing_without_erased(person, false))
$$ LANGUAGE sql VOLATILE`),

	// The columns are those of erasureMentions. The request of an erasure must
	// reach the other services with the user id it names, also where that is an
	// address: its payload is judged when it has been published.
	erasureFunction(`billing_write_no_erased() RETURNS trigger AS $$
BEGIN
	CASE TG_TABLE_NAME
	WHEN 'promo_codes' THEN
		NEW.description := billing_without_erased(NEW.description, false);
		NEW.revoked_by := billing_erased_person(NEW.revoked_by);
	WHEN 'credit_ledger' THEN
		NEW.reason := billing_without_erased(NEW.reason, false);
		NEW.metadata := billing_without_erased(NEW.metadata::text, true)::jsonb;
	WHEN 'customer_erasures' THEN
		NEW.requested_by := billing_erased_person(NEW.requested_by);
	WHEN 'order_pay_backs' THEN
		NEW.requested_by := billing_erased_person(NEW.requested_by);
		NEW.reason := billing_without_erased(NEW.reason, false);
	WHEN 'event_outbox' THEN
		NEW.ce_subject := billing_without_erased(NEW.ce_subject, false);
		NEW.last_error := billing_without_erased(NEW.last_error, false);
		IF NEW.subject <> '` + ErasureRequestedSubject + `' OR NEW.published_at IS NOT NULL THEN
			NEW.payload := billing_without_erased(NEW.payload::text, true)::jsonb;
		END IF;
	END CASE;
	RETURN NEW;
END
$$ LANGUAGE plpgsql`),

	erasureFunction(`billing_wait_for_erasure() RETURNS trigger AS $$
BEGIN
	PERFORM pg_advisory_xact_lock_shared(` + erasureGate + `);
	RETURN NULL;
END
$$ LANGUAGE plpgsql`),

	writesNoErased("promo_codes", "description, revoked_by"),
	writesNoErased("credit_ledger", "reason, metadata"),
	writesNoErased("customer_erasures", "requested_by"),
	writesNoErased("order_pay_backs", "requested_by, reason"),
	writesNoErased("event_outbox", "ce_subject, payload, last_error, published_at"),
	waitsForErasure("promo_codes", "description, revoked_by"),
	waitsForErasure("credit_ledger", "reason, metadata"),
	waitsForErasure("customer_erasures", "requested_by"),
	waitsForErasure("order_pay_backs", "requested_by, reason"),
	waitsForErasure("event_outbox", "ce_subject, payload, last_error, published_at"),

	// An erased customer buys nothing: a checkout that comes late rolls back
	// whole, with its voucher, order, debit and stored key. Every checkout holds
	// the customer's row, so it sees the erasure or the erasure sees it. A later
	// debit for an order that was paid before is no purchase and goes through.
	erasureFunction(`billing_refuse_erased_customer() RETURNS trigger AS $$
BEGIN
	IF EXISTS (SELECT 1 FROM customers c JOIN customer_erasures e ON e.user_id = c.user_id
	            WHERE c.id = NEW.customer_id AND c.email = '' AND e.billing_answer IS NOT NULL) THEN
		RAISE EXCEPTION 'the customer is erased' USING ERRCODE = '` + erasedCustomerCode + `';
	END IF;
	RETURN NEW;
END
$$ LANGUAGE plpgsql`),
	refusesErasedCustomer("orders"),
	refusesErasedCustomer("checkout_keys"),
}

// writesNoErased judges the row of each write to one of the columns.
func writesNoErased(table, columns string) string {
	return `CREATE OR REPLACE TRIGGER ` + table + `_no_erased BEFORE INSERT OR UPDATE OF ` + columns + ` ON ` + table + `
		FOR EACH ROW EXECUTE FUNCTION billing_write_no_erased()`
}

// waitsForErasure takes the gate once per statement, before it locks a row.
func waitsForErasure(table, columns string) string {
	return `CREATE OR REPLACE TRIGGER ` + table + `_erasure_gate BEFORE INSERT OR UPDATE OF ` + columns + ` ON ` + table + `
		FOR EACH STATEMENT EXECUTE FUNCTION billing_wait_for_erasure()`
}

func refusesErasedCustomer(table string) string {
	return `CREATE OR REPLACE TRIGGER ` + table + `_no_erased_customer BEFORE INSERT ON ` + table + `
		FOR EACH ROW EXECUTE FUNCTION billing_refuse_erased_customer()`
}
