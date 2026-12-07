package store_test

import (
	"context"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// TestIntegrationSourceKindsMigration stands a database at the shape before
// the migration that takes the fixed list of kinds out of cost_sources,
// writes a source of every kind that list held, applies the migration, and
// asserts each clause: every row keeps the layer it had, the layer is a plain
// NOT NULL column, a kind outside the old list can be stored, a layer outside
// cloud and platform is refused, and the store writes the layer of the kind.
func TestIntegrationSourceKindsMigration(t *testing.T) {
	const schema = "sourcekinds_migration"
	db := openPAYGUnmigrated(t, schema)
	ctx := context.Background()
	st := store.New(db)

	if err := st.MigrateUpTo(ctx, store.MigrationSourceKinds-1); err != nil {
		t.Fatalf("migrate to the pre-change shape: %v", err)
	}
	columnShape := func() (generated, nullable string) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `SELECT is_generated, is_nullable FROM information_schema.columns
			WHERE table_schema = $1 AND table_name = 'cost_sources' AND column_name = 'layer'`, schema).Scan(&generated, &nullable); err != nil {
			t.Fatalf("layer column: %v", err)
		}
		return generated, nullable
	}
	if g, _ := columnShape(); g != "ALWAYS" {
		t.Fatalf("before the migration the layer is generated %q, want ALWAYS — the test proves nothing", g)
	}

	var custID string
	if err := db.QueryRowContext(ctx, `INSERT INTO customers (slug, name, admin_email, kind, billing_mode, status)
		VALUES ('acme', 'Acme', 'a@acme.example', 'external', 'chargeback', 'active') RETURNING id`).Scan(&custID); err != nil {
		t.Fatal(err)
	}
	// The old shape refuses a kind outside its list; the new one must not.
	if _, err := db.ExecContext(ctx, `INSERT INTO cost_sources (customer_id, kind, region, project_id) VALUES ($1, 'acme-bill', 'r1', 'p0')`, custID); err == nil {
		t.Fatal("before the migration a kind outside the list was stored — the test proves nothing")
	}
	seeded := map[string]string{ // kind -> the layer the generated column gives it
		store.SourceKindHuaweiProject: store.LayerCloud,
		store.SourceKindFile:          store.LayerCloud,
		store.SourceKindOrg:           store.LayerPlatform,
		store.SourceKindNamespace:     store.LayerPlatform,
	}
	for kind := range seeded {
		if _, err := db.ExecContext(ctx, `INSERT INTO cost_sources (customer_id, kind, region, project_id) VALUES ($1, $2, 'r1', 'p1')`, custID, kind); err != nil {
			t.Fatalf("seed %s: %v", kind, err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO cost_sources (customer_id, kind, region, project_id, internal) VALUES (NULL, $1, '', 'p1', true)`, store.SourceKindPlatform); err != nil {
		t.Fatalf("seed the internal source: %v", err)
	}
	seeded[store.SourceKindPlatform] = store.LayerPlatform
	layers := func() map[string]string {
		t.Helper()
		rows, err := db.QueryContext(ctx, `SELECT kind, layer FROM cost_sources WHERE project_id = 'p1'`)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := rows.Close(); err != nil {
				t.Error(err)
			}
		}()
		out := map[string]string{}
		for rows.Next() {
			var k, l string
			if err := rows.Scan(&k, &l); err != nil {
				t.Fatal(err)
			}
			out[k] = l
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := layers()
	for kind, want := range seeded {
		if before[kind] != want {
			t.Fatalf("before the migration %s has layer %q, want %q", kind, before[kind], want)
		}
	}

	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("apply the migration: %v", err)
	}

	after := layers()
	if len(after) != len(seeded) {
		t.Fatalf("after the migration %d sources, want %d: %v", len(after), len(seeded), after)
	}
	for kind, want := range seeded {
		if after[kind] != want {
			t.Errorf("after the migration %s has layer %q, want %q (kept)", kind, after[kind], want)
		}
	}
	if g, n := columnShape(); g != "NEVER" || n != "NO" {
		t.Errorf("after the migration the layer is generated %q nullable %q, want NEVER NO", g, n)
	}

	// Run twice: with its record removed the migration runs again on the
	// table it already changed; it applies, and no row or column changes.
	if _, err := db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = $1`, store.MigrationSourceKinds); err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("the migration run a second time: %v", err)
	}
	again := layers()
	if len(again) != len(after) {
		t.Fatalf("after the second run %d sources, want %d: %v", len(again), len(after), again)
	}
	for kind, want := range after {
		if again[kind] != want {
			t.Errorf("after the second run %s has layer %q, want %q", kind, again[kind], want)
		}
	}
	if g, n := columnShape(); g != "NEVER" || n != "NO" {
		t.Errorf("after the second run the layer is generated %q nullable %q, want NEVER NO", g, n)
	}

	cases := []struct {
		name, kind, layer string // layer "" = the insert names no layer
		wantStored        bool
	}{
		{"a kind outside the old list, cloud", "acme-bill", store.LayerCloud, true},
		{"a kind outside the old list, platform", "acme-meter", store.LayerPlatform, true},
		{"a layer outside cloud and platform", "acme-edge", "edge", false},
		{"no layer named", "acme-bare", "", false},
	}
	for _, tc := range cases {
		var err error
		if tc.layer == "" {
			_, err = db.ExecContext(ctx, `INSERT INTO cost_sources (customer_id, kind, region, project_id) VALUES ($1, $2, 'r1', 'p2')`, custID, tc.kind)
		} else {
			_, err = db.ExecContext(ctx, `INSERT INTO cost_sources (customer_id, kind, region, project_id, layer) VALUES ($1, $2, 'r1', 'p2', $3)`, custID, tc.kind, tc.layer)
		}
		if stored := err == nil; stored != tc.wantStored {
			t.Errorf("%s: stored %v (error %v), want stored %v", tc.name, stored, err, tc.wantStored)
		}
	}

	// The store writes the layer of the kind: the registered collector's, else
	// the table's.
	for _, tc := range []struct{ kind, want string }{
		{registeredCloudKind, store.LayerCloud},
		{store.SourceKindFile, store.LayerCloud},
		{store.SourceKindOrg, store.LayerPlatform},
		{"acme-unserved", store.LayerPlatform},
	} {
		src, created, err := st.UpsertSource(ctx, custID, tc.kind, "r1", "p3")
		if err != nil || !created {
			t.Fatalf("UpsertSource %s: created %v error %v", tc.kind, created, err)
		}
		if src.Layer != tc.want {
			t.Errorf("UpsertSource %s: layer %q, want %q", tc.kind, src.Layer, tc.want)
		}
	}
	internal, created, err := st.EnsureInternalSource(ctx, "p3")
	if err != nil || !created || internal.Layer != store.LayerPlatform {
		t.Fatalf("EnsureInternalSource: layer %q created %v error %v, want platform true nil", internal.Layer, created, err)
	}
}
