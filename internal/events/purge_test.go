package events_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/events"
)

func TestPurgeChunked(t *testing.T) {
	d, err := db.Open(filepath.Join(t.TempDir(), "e.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	oldAt := time.Now().UTC().Add(-48 * time.Hour).Format(time.RFC3339)
	recentAt := time.Now().UTC().Add(-1 * time.Hour).Format(time.RFC3339)

	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	const oldRows = 2300
	for i := 0; i < oldRows; i++ {
		if _, err := tx.Exec(`INSERT INTO actions(id,board_id,type,data,created_at,envelope) VALUES(?,?,?,?,?,?)`,
			fmt.Sprintf("old-%04d", i), "b1", "cardCreate", "{}", oldAt, `{"id":"x"}`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO actions(id,board_id,type,data,created_at,envelope) VALUES(?,?,?,?,?,?)`,
		"keep-1", "b1", "cardCreate", "{}", recentAt, `{"id":"k"}`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	purged, err := events.Purge(context.Background(), d, 24*time.Hour)
	if err != nil {
		t.Fatalf("Purge: %v", err)
	}
	if purged != oldRows {
		t.Fatalf("purged = %d, want %d", purged, oldRows)
	}

	var remOld, remNew int
	if err := d.QueryRow(`SELECT COUNT(*) FROM actions WHERE envelope IS NOT NULL AND created_at < ?`, recentAt).Scan(&remOld); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT COUNT(*) FROM actions WHERE id='keep-1' AND envelope IS NOT NULL`).Scan(&remNew); err != nil {
		t.Fatal(err)
	}
	if remOld != 0 || remNew != 1 {
		t.Fatalf("remaining envelopes: old=%d new=%d, want old=0 new=1", remOld, remNew)
	}
}
