package migrate

import "testing"

func TestSchema16AuditLinks(t *testing.T) {
	db := fixture(t)
	applyCurrent(t, db)
	exec(t, db, `DROP TABLE request_audit_links; PRAGMA user_version=16`)
	before := scalar(t, db, "SELECT total_changes()")
	tx := transaction(t, db)
	var events []Progress
	if err := applyFixture(t, tx, func(p Progress) { events = append(events, p) }); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	checkProgress(t, events, 16)
	if got := scalar(t, db, "SELECT total_changes()"); got != before {
		t.Fatal("migration wrote historical rows", got, before)
	}
	if got := scalar(t, db, "SELECT count(*) FROM request_audit_links"); got != "0" {
		t.Fatal("unexpected legacy audit links", got)
	}
	const insert = `INSERT INTO request_audit_links(entry_id,audit_tip_id) VALUES `
	exec(t, db, insert+"(12,2),(14,2)")
	for _, values := range []string{"(12,1)", "(10,NULL)", "(10,10)", "(10,12)", "(10,9)", "(99,2)"} {
		if _, err := db.Exec(insert + values); err == nil {
			t.Errorf("accepted invalid audit link %s", values)
		}
	}
}

func TestSchema16RejectsExistingAuditLinks(t *testing.T) {
	db := fixture(t)
	applyCurrent(t, db)
	exec(t, db, "PRAGMA user_version=16")
	tx := transaction(t, db)
	if err := applyFixture(t, tx, nil); err == nil {
		t.Fatal("accepted existing request_audit_links")
	}
}
