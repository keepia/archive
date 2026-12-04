package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/keepia/archive/internal/attest"
	"github.com/keepia/archive/internal/store"
	"github.com/keepia/archive/internal/store/storetest"
)

// downAttestationPQMigration rolls back 00048_store_per_account,
// 00047_message_stores and 00046_attestation_pq.
func downAttestationPQMigration(t *testing.T, st *store.Store) {
	t.Helper()
	downMessageStoresMigration(t, st)
	if m, err := st.MigrateDown(context.Background()); err != nil || !strings.Contains(m, "00046_attestation_pq") {
		t.Fatalf("down: %q %v", m, err)
	}
}

// insertSigned signs e with s and inserts it.
func insertSigned(t *testing.T, st *store.Store, e *attest.Entry, s *attest.Signer) {
	t.Helper()
	if err := e.Sign(s); err != nil {
		t.Fatal(err)
	}
	if err := st.WithAttestSnapshot(context.Background(), func(snap *store.AttestSnapshot) error {
		return snap.Insert(context.Background(), e)
	}); err != nil {
		t.Fatal(err)
	}
}

// TestAttestationPQColumns (A14): format 1 and format 2 entries round-trip
// through the table; the CHECK keeps format and the post-quantum columns
// consistent; the migration's Down refuses while a format 2 row exists.
// Counter-proof: removing the Down guard of 00046 fails "down with a
// format 2 row".
func TestAttestationPQColumns(t *testing.T) {
	ctx := context.Background()
	st, url := storetest.NewWithURL(t)
	conn := connect(t, url)

	v1 := attest.Next(nil)
	v1.Time, v1.Leaves = time.Now(), shaOf(1)
	old, err := attest.GenerateSigner()
	if err != nil {
		t.Fatal(err)
	}
	insertSigned(t, st, &v1, &attest.Signer{Ed: old.Ed})

	// status reads the newest row while 00046 is pending.
	downAttestationPQMigration(t, st)
	if last, err := st.LastAttestationSummary(ctx); err != nil || last == nil || last.Seq != 1 {
		t.Fatalf("summary before 00046: %+v %v", last, err)
	}
	if _, err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	s, err := attest.GenerateSigner()
	if err != nil {
		t.Fatal(err)
	}
	v2 := attest.Next(&v1)
	v2.Time, v2.Leaves = time.Now(), shaOf(2)
	insertSigned(t, st, &v2, s)

	var chain []attest.Entry
	err = st.EachAttestation(ctx, 0, store.NoUpperSeq, func(e *attest.Entry) error {
		chain = append(chain, *e)
		return nil
	})
	if err != nil || len(chain) != 2 {
		t.Fatalf("chain: %d %v", len(chain), err)
	}
	if !chain[0].Same(&v1) || chain[0].Format != attest.FormatV1 || !chain[1].Same(&v2) || !chain[1].V2() {
		t.Fatalf("round trip: %+v", chain)
	}
	trusted := attest.Keys{}
	_ = trusted.Add(attest.KeySet{Ed: old.Set().Ed})
	_ = trusted.Add(s.Set())
	if err := attest.CheckChain(chain, trusted); err != nil {
		t.Fatal(err)
	}
	var nulls int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM attestations
		WHERE format = 1 AND alg IS NULL AND pq_public_key IS NULL AND pq_signature IS NULL`).Scan(&nulls); err != nil || nulls != 1 {
		t.Errorf("format 1 columns: %d %v", nulls, err)
	}

	for _, sql := range []string{
		`INSERT INTO attestations VALUES (3, now(), 0, 0, 0, 0, 0, 0, 0, $1, $1, 'k', $1, 's', 2, NULL, 'p', 'q')`,
		`INSERT INTO attestations VALUES (3, now(), 0, 0, 0, 0, 0, 0, 0, $1, $1, 'k', $1, 's', 1, 'a', NULL, NULL)`,
		`INSERT INTO attestations VALUES (3, now(), 0, 0, 0, 0, 0, 0, 0, $1, $1, 'k', $1, 's', 3, 'a', 'p', 'q')`,
	} {
		if _, err := conn.Exec(ctx, sql, shaOf(3)); err == nil || !strings.Contains(err.Error(), "attestations_format_check") {
			t.Errorf("%s: %v", sql, err)
		}
	}

	downMessageStoresMigration(t, st)
	if _, err := st.MigrateDown(ctx); err == nil || !strings.Contains(err.Error(), "post-quantum (format 2) attestations exist") {
		t.Errorf("down with a format 2 row: %v", err)
	}
}
