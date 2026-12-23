package sqlite

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/YegorMy/minerva/migrations"
	"github.com/YegorMy/minerva/model"
)

func TestBeliefScanIndexUpgradePreservesRows(t *testing.T) {
	f := bfx(t)
	for i := 0; i < 5; i++ {
		mustRemember(t, f, bw("", 0, fmt.Sprintf("scan-index-%d", i), model.StatusActive, span("a/e1", 0, 5)))
	}
	lim := model.ScanLimits{MaxItems: 2, MaxBytes: 1 << 20}
	want, wi, ws := scanBatches(t, f, "a", lim)
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	f.s = nil
	// Compare the current schema before the downgrade and after the upgrade,
	// including derived tables introduced after 013.
	before := strings.SplitN(dumpAll(t, f.root), "\n", 2)[1]
	db := openRaw(t, f.root)
	if _, err := db.Exec(withoutEvidenceReuse(t) + "DROP INDEX beliefs_space; CREATE INDEX beliefs_space ON beliefs(space_id); PRAGMA user_version=12"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	f.open()
	// This is the unchanged head query in ScanBeliefs, including the look-ahead row.
	rows, err := f.s.db.Query(`EXPLAIN QUERY PLAN SELECT b.id,b.current_revision,b.quarantined,r.status,length(CAST(r.body AS BLOB))
 FROM beliefs b JOIN belief_revisions r ON r.belief_id=b.id AND r.revision=b.current_revision
 WHERE b.space_id=? AND b.id>? ORDER BY b.id LIMIT ?`, "a", want[0].Ref.ID, 9)
	if err != nil {
		t.Fatal(err)
	}
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err = rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		t.Fatal(err)
	}
	plan := strings.Join(details, "\n")
	if strings.Contains(plan, "TEMP B-TREE") || !strings.Contains(plan, "beliefs_space (space_id=? AND id>?)") {
		t.Fatalf("belief keyset scan must use the space/ID range without sorting:\n%s", plan)
	}
	var version int
	if err = f.s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != migrations.Version {
		t.Fatalf("version=%d %v", version, err)
	}
	after := strings.SplitN(dumpAll(t, f.root), "\n", 2)[1]
	if before != after {
		t.Fatal("index migration changed table contents")
	}
	// Upgrade and ordinary reopen retain the same ordered pages and eligibility counts.
	for round := 0; round < 2; round++ {
		got, gi, gs := scanBatches(t, f, "a", lim)
		if !reflect.DeepEqual(got, want) || gi != wi || gs != ws {
			t.Fatalf("round %d changed scan results", round)
		}
		if round == 0 {
			f.reopen()
		}
	}
}
