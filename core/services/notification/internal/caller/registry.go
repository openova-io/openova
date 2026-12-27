package caller

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/lib/pq"
)

// ErrInvalid is a registration that cannot be stored: 422. Its text names the
// field, never its value.
var ErrInvalid = errors.New("invalid registration")

const (
	// overlap is how long a replaced key stays valid after a rotation. A
	// token lives ten minutes, so every token signed before it runs out first.
	overlap = time.Hour
	// maxKeys is the largest key set of one caller, retired keys included.
	maxKeys = 32
)

var (
	idForm      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	subjectForm = regexp.MustCompile(`^system:serviceaccount:[a-z0-9]([a-z0-9-]*[a-z0-9])?:[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)
)

func validID(id string) bool { return idForm.MatchString(id) }

// Get reads the registration with the keys that are valid now.
func (p *Postgres) Get(ctx context.Context, id string) (Registration, error) {
	rows, err := p.db.QueryContext(ctx, `
		SELECT c.display_name, c.subject, c.state = 'suspended', k.cluster, k.jwk
		FROM callers c
		LEFT JOIN caller_keys k ON k.caller_id = c.id AND (k.valid_until IS NULL OR k.valid_until > $2)
		WHERE c.id = $1
		ORDER BY k.cluster, k.thumbprint`, id, p.clock.Now())
	if err != nil {
		return Registration{}, fmt.Errorf("read caller: %w", err)
	}
	defer func() { _ = rows.Close() }()
	r, found := Registration{}, false
	for rows.Next() {
		var cluster sql.NullString
		var jwk []byte
		if err := rows.Scan(&r.DisplayName, &r.Subject, &r.Suspended, &cluster, &jwk); err != nil {
			return Registration{}, fmt.Errorf("read caller: %w", err)
		}
		found = true
		if cluster.Valid {
			r.Keys = append(r.Keys, Key{Cluster: cluster.String, JWK: jwk})
		}
	}
	if err := rows.Err(); err != nil {
		return Registration{}, fmt.Errorf("read caller: %w", err)
	}
	if !found {
		return Registration{}, ErrNotFound
	}
	return r, nil
}

// Put replaces the registration. A key it does not name is gone at once; a
// suspension it does not name stays as it is.
func (p *Postgres) Put(ctx context.Context, id string, r Registration) error {
	if !validID(id) {
		return fmt.Errorf("%w: id", ErrInvalid)
	}
	if name := strings.TrimSpace(r.DisplayName); name == "" || len(name) > 200 || strings.ContainsAny(name, "\r\n") {
		return fmt.Errorf("%w: displayName", ErrInvalid)
	}
	if !subjectForm.MatchString(r.Subject) {
		return fmt.Errorf("%w: subject", ErrInvalid)
	}
	keys, prints, err := parseKeys(r.Keys)
	if err != nil {
		return err
	}
	var state sql.NullString // not valid: a new caller is active, a known one keeps its state
	if r.Suspended != nil {
		state = sql.NullString{String: "active", Valid: true}
		if *r.Suspended {
			state.String = "suspended"
		}
	}
	now := p.clock.Now()
	return p.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO callers (id, display_name, subject, state, created_at, updated_at)
			VALUES ($1, $2, $3, coalesce($4, 'active'), $5, $5)
			ON CONFLICT (id) DO UPDATE SET display_name = excluded.display_name,
				subject = excluded.subject, state = coalesce($4, callers.state), updated_at = excluded.updated_at`,
			id, strings.TrimSpace(r.DisplayName), r.Subject, state, now); err != nil {
			return fmt.Errorf("write caller: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM caller_keys WHERE caller_id = $1 AND thumbprint <> ALL ($2)`,
			id, prints); err != nil {
			return fmt.Errorf("drop keys: %w", err)
		}
		return writeKeys(ctx, tx, id, keys, now)
	})
}

// RotateKeys replaces the keys of the clusters it names. The replaced keys
// stay valid for the overlap; the keys of another cluster are not touched. A
// replaced key is not taken back: whoever still holds it could otherwise make it
// valid for ever and push its successor out.
func (p *Postgres) RotateKeys(ctx context.Context, id string, set []Key) error {
	keys, prints, err := parseKeys(set)
	if err != nil {
		return err
	}
	clusters := make([]string, len(keys))
	for i, k := range keys {
		clusters[i] = k.cluster
	}
	now := p.clock.Now()
	return p.inTx(ctx, func(tx *sql.Tx) error {
		// The row lock puts two rotations of one caller one after the other.
		res, err := tx.ExecContext(ctx, `UPDATE callers SET updated_at = $2 WHERE id = $1`, id, now)
		if err != nil {
			return fmt.Errorf("lock caller: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return errors.Join(err, ErrNotFound)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM caller_keys WHERE caller_id = $1 AND valid_until <= $2`,
			id, now); err != nil {
			return fmt.Errorf("drop expired keys: %w", err)
		}
		var retired bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM caller_keys
			WHERE caller_id = $1 AND thumbprint = ANY ($2) AND valid_until IS NOT NULL)`, id, prints).Scan(&retired); err != nil {
			return fmt.Errorf("read retired keys: %w", err)
		}
		if retired {
			return fmt.Errorf("%w: keys: a replaced key", ErrInvalid)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE caller_keys SET valid_until = $2
			WHERE caller_id = $1 AND cluster = ANY ($3) AND thumbprint <> ALL ($4) AND valid_until IS NULL`,
			id, now.Add(overlap), pq.Array(clusters), prints); err != nil {
			return fmt.Errorf("retire keys: %w", err)
		}
		if err := writeKeys(ctx, tx, id, keys, now); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM caller_keys WHERE caller_id = $1`, id).Scan(&count); err != nil {
			return fmt.Errorf("count keys: %w", err)
		}
		if count > maxKeys {
			return fmt.Errorf("%w: too many keys", ErrInvalid)
		}
		return nil
	})
}

// Remove deletes the registration and, through the foreign key, its keys.
func (p *Postgres) Remove(ctx context.Context, id string) error {
	res, err := p.db.ExecContext(ctx, `DELETE FROM callers WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("delete caller: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, ErrNotFound)
	}
	return nil
}

func (p *Postgres) inTx(ctx context.Context, do func(*sql.Tx) error) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // after a commit it does nothing
	if err := do(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// writeKeys stores the keys without an end. A thumbprint that stands for
// another caller is not changed, and the whole call is refused.
func writeKeys(ctx context.Context, tx *sql.Tx, id string, keys []parsedKey, now time.Time) error {
	for _, k := range keys {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO caller_keys (thumbprint, caller_id, cluster, kid, jwk, registered_at)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (thumbprint) DO UPDATE SET cluster = excluded.cluster, kid = excluded.kid,
				jwk = excluded.jwk, valid_until = NULL
			WHERE caller_keys.caller_id = excluded.caller_id`,
			k.thumbprint, id, k.cluster, k.kid, string(k.jwk), now)
		if err != nil {
			return fmt.Errorf("write key: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return errors.Join(err, ErrKeyTaken)
		}
	}
	return nil
}

// parsedKey is a checked public key and what is stored of it.
type parsedKey struct {
	cluster    string
	kid        string
	public     crypto.PublicKey
	thumbprint []byte // RFC 7638, SHA-256
	jwk        []byte // the public members only
}

// parseKeys checks a key set and returns it in the order of the thumbprints,
// so that two writers take the rows in the same order.
func parseKeys(set []Key) ([]parsedKey, pq.ByteaArray, error) {
	if len(set) == 0 || len(set) > maxKeys {
		return nil, nil, fmt.Errorf("%w: keys: 1 to %d", ErrInvalid, maxKeys)
	}
	keys := make([]parsedKey, 0, len(set))
	for i, k := range set {
		if !validID(k.Cluster) {
			return nil, nil, fmt.Errorf("%w: keys[%d].cluster", ErrInvalid, i)
		}
		parsed, err := parseJWK(k.JWK)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: keys[%d].jwk: %w", ErrInvalid, i, err)
		}
		parsed.cluster = k.Cluster
		keys = append(keys, parsed)
	}
	sort.Slice(keys, func(a, b int) bool { return bytes.Compare(keys[a].thumbprint, keys[b].thumbprint) < 0 })
	prints := make(pq.ByteaArray, len(keys))
	for i, k := range keys {
		if i > 0 && bytes.Equal(k.thumbprint, keys[i-1].thumbprint) {
			return nil, nil, fmt.Errorf("%w: keys: one key twice", ErrInvalid)
		}
		prints[i] = k.thumbprint
	}
	return keys, prints, nil
}

// parseJWK reads a public RSA key (2048 to 8192 bits) or a P-256 key. A key
// with its private part is refused, so that a mistake never stores one.
func parseJWK(raw json.RawMessage) (parsedKey, error) {
	var j struct {
		Kty, Kid, Use, N, E, Crv, X, Y string
		D                              json.RawMessage
	}
	if json.Unmarshal(raw, &j) != nil {
		return parsedKey{}, errors.New("not a JSON web key")
	}
	if j.D != nil {
		return parsedKey{}, errors.New("private key")
	}
	if j.Kid == "" || len(j.Kid) > 200 {
		return parsedKey{}, errors.New("kid")
	}
	if j.Use != "" && j.Use != "sig" {
		return parsedKey{}, errors.New("use")
	}
	key := parsedKey{kid: j.Kid}
	var canonical, stored string // the members in the order of RFC 7638
	switch j.Kty {
	case "RSA":
		n, okN := member(j.N)
		e, okE := member(j.E)
		if !okN || !okE || n.BitLen() < 2048 || n.BitLen() > 8192 || n.Bit(0) == 0 ||
			e.BitLen() < 2 || e.BitLen() > 31 || e.Bit(0) == 0 {
			return parsedKey{}, errors.New("RSA key")
		}
		key.public = &rsa.PublicKey{N: n, E: int(e.Int64())}
		canonical = fmt.Sprintf(`{"e":%q,"kty":"RSA","n":%q}`, encode(e.Bytes()), encode(n.Bytes()))
		stored = "RS256"
	case "EC":
		x, okX := member(j.X)
		y, okY := member(j.Y)
		if j.Crv != "P-256" || !okX || !okY || x.BitLen() > 256 || y.BitLen() > 256 {
			return parsedKey{}, errors.New("EC key")
		}
		public := &ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}
		if _, err := public.ECDH(); err != nil { // not a point of the curve
			return parsedKey{}, errors.New("EC key")
		}
		key.public = public
		canonical = fmt.Sprintf(`{"crv":"P-256","kty":"EC","x":%q,"y":%q}`,
			encode(x.FillBytes(make([]byte, 32))), encode(y.FillBytes(make([]byte, 32))))
		stored = "ES256"
	default:
		return parsedKey{}, errors.New("kty")
	}
	sum := sha256.Sum256([]byte(canonical))
	key.thumbprint = sum[:]
	kid, err := json.Marshal(j.Kid)
	if err != nil {
		return parsedKey{}, errors.New("kid")
	}
	key.jwk = []byte(fmt.Sprintf(`{"alg":%q,"kid":%s,"use":"sig",%s`, stored, kid, canonical[1:]))
	return key, nil
}

func member(s string) (*big.Int, bool) {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
	if err != nil || len(b) == 0 || len(b) > 1025 {
		return nil, false
	}
	return new(big.Int).SetBytes(b), true
}

func encode(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
