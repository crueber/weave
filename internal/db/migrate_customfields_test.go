package db

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// TestMigration0502BoardCustomFields verifies that migration 0502 upgrades cleanly under foreign_keys=1:
// promotes card-scoped groups to their card's home board, backfills custom_fields.board_id (leaving project
// base fields NULL), preserves custom_field_values, switches group_id FK to ON DELETE SET NULL, and enforces
// both partial unique indexes (cfv_grouped and cfv_ungrouped).
func TestMigration0502BoardCustomFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre0502.db")
	sdb, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	d := &DB{DB: sdb}
	defer d.Close()
	if _, err := d.Exec(`CREATE TABLE schema_migrations (name TEXT PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	ents, _ := migFS.ReadDir("migrations")
	for _, e := range ents {
		if e.Name() == "0502_board_custom_fields.sql" {
			continue
		}
		b, _ := migFS.ReadFile("migrations/" + e.Name())
		if _, err := d.Exec(string(b)); err != nil {
			t.Fatalf("%s: %v", e.Name(), err)
		}
		if _, err := d.Exec(`INSERT INTO schema_migrations VALUES(?,?)`, e.Name(), Now()); err != nil {
			t.Fatal(err)
		}
	}
	if cols(t, d, "custom_fields")["board_id"] {
		t.Fatal("pre-0502 schema should not have custom_fields.board_id")
	}
	now := Now()
	for _, q := range []string{
		`INSERT INTO projects(id,name,created_at) VALUES('p1','Proj','` + now + `')`,
		`INSERT INTO boards(id,project_id,position,name,created_at) VALUES('b1','p1',1,'B1','` + now + `')`,
		`INSERT INTO lists(id,board_id,type,position,name,created_at) VALUES('l1','b1','active',1,'L1','` + now + `')`,
		`INSERT INTO cards(id,board_id,list_id,position,name,list_changed_at,created_at) VALUES('c1','b1','l1',1,'Card','` + now + `','` + now + `')`,
		`INSERT INTO base_custom_field_groups(id,project_id,name,created_at) VALUES('bg1','p1','Base','` + now + `')`,
		`INSERT INTO custom_fields(id,base_group_id,name,type,position) VALUES('bf1','bg1','Region','text',1)`,
		`INSERT INTO custom_field_groups(id,board_id,name,position,created_at) VALUES('g-board','b1','BoardGrp',1,'` + now + `')`,
		`INSERT INTO custom_fields(id,group_id,name,type,position) VALUES('f-board','g-board','Priority','text',1)`,
		`INSERT INTO custom_field_groups(id,card_id,name,position,created_at) VALUES('g-card','c1','CardGrp',2,'` + now + `')`,
		`INSERT INTO custom_fields(id,group_id,name,type,position) VALUES('f-card','g-card','Note','text',1)`,
		`INSERT INTO custom_field_values(id,card_id,group_id,field_id,row_id,content) VALUES
		  ('v1','c1','g-board','f-board','','P1'),
		  ('v2','c1','g-card','f-card','','hello')`,
	} {
		if _, err := d.Exec(q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}

	if err := d.migrate(); err != nil {
		t.Fatalf("upgrade across 0502: %v", err)
	}

	// Card-scoped group promoted to b1
	var gBoard, gCard sql.NullString
	if err := d.QueryRow(`SELECT board_id, card_id FROM custom_field_groups WHERE id='g-card'`).Scan(&gBoard, &gCard); err != nil {
		t.Fatal(err)
	}
	if !gBoard.Valid || gBoard.String != "b1" || gCard.Valid {
		t.Fatalf("g-card not promoted cleanly: board=%v card=%v", gBoard, gCard)
	}

	// custom_fields.board_id backfilled for board and promoted card fields, NULL for base field
	var fb, fc, fbase sql.NullString
	_ = d.QueryRow(`SELECT board_id FROM custom_fields WHERE id='f-board'`).Scan(&fb)
	_ = d.QueryRow(`SELECT board_id FROM custom_fields WHERE id='f-card'`).Scan(&fc)
	_ = d.QueryRow(`SELECT board_id FROM custom_fields WHERE id='bf1'`).Scan(&fbase)
	if !fb.Valid || fb.String != "b1" || !fc.Valid || fc.String != "b1" || fbase.Valid {
		t.Fatalf("board_id backfill mismatch: f-board=%v f-card=%v bf1=%v", fb, fc, fbase)
	}

	// Values preserved
	if n := count(t, d, `SELECT COUNT(*) FROM custom_field_values`); n != 2 {
		t.Fatalf("expected 2 values preserved, got %d", n)
	}

	// ON DELETE SET NULL preserves field & value when group is deleted
	if _, err := d.Exec(`DELETE FROM custom_field_groups WHERE id='g-board'`); err != nil {
		t.Fatalf("delete group: %v", err)
	}
	var fg, vg sql.NullString
	if err := d.QueryRow(`SELECT group_id FROM custom_fields WHERE id='f-board'`).Scan(&fg); err != nil || fg.Valid {
		t.Fatalf("f-board should survive with group_id=NULL, got %v err=%v", fg, err)
	}
	if err := d.QueryRow(`SELECT group_id FROM custom_field_values WHERE id='v1'`).Scan(&vg); err != nil || vg.Valid {
		t.Fatalf("v1 should survive with group_id=NULL, got %v err=%v", vg, err)
	}

	// Partial unique indexes: cfv_ungrouped and cfv_grouped reject duplicates
	if _, err := d.Exec(`INSERT INTO custom_field_values(id,card_id,group_id,field_id,row_id,content) VALUES('dup-u','c1',NULL,'f-board','','P2')`); err == nil {
		t.Fatal("cfv_ungrouped did not enforce uniqueness when group_id IS NULL")
	}
	if _, err := d.Exec(`INSERT INTO custom_field_values(id,card_id,group_id,field_id,row_id,content) VALUES('dup-g','c1','g-card','f-card','','world')`); err == nil {
		t.Fatal("cfv_grouped did not enforce uniqueness when group_id IS NOT NULL")
	}
}
