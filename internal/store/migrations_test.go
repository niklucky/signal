package store_test

import (
	"context"
	"os"
	"testing"

	"github.com/niklucky/signal/internal/store"
	"github.com/niklucky/signal/internal/testdb"
)

// TestRegionLabelMigration feeds legacy region labels (as the old CLI and UI
// allowed) through migration 0004 and checks the results are labels the
// form accepts.
func TestRegionLabelMigration(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	legacy := []string{"EU-West!", "EU (Frankfurt)", "  us east  ", "--ap--", "!!!", "",
		"a-very-long-region-label-that-the-old-cli-accepted-without-any-limit", "sa-east-1"}
	for i, r := range legacy {
		testdb.Exec(t, `INSERT INTO agents (name, region, token_hash) VALUES ($1, $2, $3)`,
			"legacy", r, []byte{byte(i), 1, 2, 3})
	}
	sql, err := os.ReadFile("migrations/0004_revision_region_labels.sql")
	if err != nil {
		t.Fatal(err)
	}
	testdb.Exec(t, string(sql)) // idempotent: safe to re-run
	agents, err := st.ListAllAgents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"eu-west": true, "eu-frankfurt": true, "us-east": true, "ap": true, "": true, "sa-east-1": true}
	for _, a := range agents {
		norm, err := store.NormalizeRegion(a.Region)
		if err != nil || norm != a.Region {
			t.Errorf("migrated region %q is not canonical: %v", a.Region, err)
		}
		if len(a.Region) > 50 {
			t.Errorf("migrated region %q longer than 50", a.Region)
		}
		delete(want, a.Region)
	}
	if len(want) != 0 {
		t.Errorf("expected labels missing: %v", want)
	}
}
