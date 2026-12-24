package store

import (
	"database/sql"
	"testing"
)

func TestMessageMigrationInterrupted(t *testing.T) {
	path := legacyMessageDB(t)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Duplicate trigger name after the mapping INSERT forces a real DDL rollback.
	if _, err = db.Exec(`CREATE TRIGGER message_birth AFTER INSERT ON turns BEGIN SELECT 1; END`); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(path); err == nil {
		s.Close()
		t.Fatal("migration ignored interrupted DDL")
	}
	var partial int
	if err = db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name LIKE 'message_%'`).Scan(&partial); err != nil || partial != 0 {
		t.Fatal(partial, err)
	}
	if _, err = db.Exec("DROP TRIGGER message_birth"); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	pages := msgPages(t, s, "legacy", 20)
	if len(pages) != 2 || pages[0].Revision != 0 || pages[1].Revision != 0 {
		t.Fatal(pages)
	}
}

func TestMessageMigrationRejectsBrokenMapping(t *testing.T) {
	for _, c := range []struct{ name, mutate string }{
		{"missing", `DELETE FROM message_candidates WHERE turn_id=20 AND slot=1`},
		{"hole", `UPDATE message_candidates SET slot=2 WHERE turn_id=20 AND slot=1`},
		{"epoch", `UPDATE message_candidates SET selection_epoch=2 WHERE turn_id=20 AND slot=1`},
		{"dangling", `INSERT INTO message_candidates(session_id,turn_id,slot) VALUES('legacy',9999,0)`},
		{"version", `INSERT INTO message_format VALUES(0)`},
		{"trigger", `DROP TRIGGER message_birth`},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := legacyMessageDB(t)
			s, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.db.Exec(c.mutate); err != nil {
				t.Fatal(err)
			}
			s.Close()
			if s, err = Open(path); err == nil {
				s.Close()
				t.Fatal("accepted inconsistent mapping")
			}
		})
	}
}
