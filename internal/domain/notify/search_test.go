package notify_test

import (
	"fmt"
	"testing"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/notify"
	"github.com/crueber/weave/internal/ops"
)

func TestSearchNotTruncatedByInaccessibleMatches(t *testing.T) {
	w := seed(t)
	now := db.Now()

	// Seed 300 inaccessible cards on b2 (only alice/bob/carol can see b1; b2 is secret)
	// whose titles/descriptions match "rocket", plus 5 accessible cards on b1 matching "rocket".
	tx, err := w.alice.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 300; i++ {
		id := fmt.Sprintf("sec-%03d", i)
		pos := float64(i + 10)
		if _, err := tx.Exec(`INSERT INTO cards(id,board_id,list_id,position,name,description,list_changed_at,created_at) VALUES(?,?,?,?,?,?,?,?)`,
			id, "b2", "l3", pos, fmt.Sprintf("Secret rocket booster %03d", i), "rocket launch secret", now, now); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("pub-%03d", i)
		pos := float64(i + 10)
		if _, err := tx.Exec(`INSERT INTO cards(id,board_id,list_id,position,name,description,list_changed_at,created_at) VALUES(?,?,?,?,?,?,?,?)`,
			id, "b1", "l1", pos, fmt.Sprintf("Open rocket stage %03d", i), "rocket telemetry", now, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	out, err := ops.Typed[notify.SearchOut](w.bob, "search.query", &notify.SearchIn{Q: "rocket", Limit: 10})
	if err != nil {
		t.Fatalf("search.query: %v", err)
	}
	if len(out.Items) < 5 {
		t.Fatalf("got %d accessible items, want >= 5 (c1 + 5 pub-*); items=%+v", len(out.Items), out.Items)
	}
	seen := map[string]bool{}
	for _, it := range out.Items {
		seen[it.ID] = true
		if it.BoardID == "b2" {
			t.Fatalf("leaked inaccessible board b2 hit: %+v", it)
		}
	}
	for i := 0; i < 5; i++ {
		want := fmt.Sprintf("pub-%03d", i)
		if !seen[want] {
			t.Fatalf("missing accessible card %s in search output (%d items)", want, len(out.Items))
		}
	}
}
