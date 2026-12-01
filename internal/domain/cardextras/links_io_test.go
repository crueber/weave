package cardextras_test

import (
	"encoding/json"
	"testing"

	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/domain/cardextras"
	"github.com/crueber/weave/internal/domain/cards"
	"github.com/crueber/weave/internal/ops"
)

const linkDoc = `{"format":"weave-board","version":1,"board":{"name":"Linked"},
 "lists":[{"id":"l","name":"L","type":"active","position":1}],
 "cards":[{"id":"a","listId":"l","name":"A","position":1},{"id":"b","listId":"l","name":"B","position":2},{"id":"c","listId":"l","name":"C","position":3}],
 "cardLinks":[{"type":"relates","from":"b","to":"a"},{"type":"depends_on","from":"a","to":"c"},
   {"type":"depends_on","from":"c","to":"a"},{"type":"duplicates","from":"a","to":"b"},{"type":"relates","from":"a","to":"zzz"},{"type":"relates","from":"a","to":"a"}]}`

// An imported file keeps links between its own cards only: unknown ends, unknown types, self links and a reverse
// dependency are dropped; a new export carries them again and the next import reproduces them.
func TestImportExportCardLinks(t *testing.T) {
	e := fixture(t)
	adm := &ops.Principal{UserID: "uadmin", Name: "Admin", Role: "admin"}
	ae := *e
	ae.User = adm
	b1 := call[boards.Board](t, &ae, "board.import", &boards.ImportIn{ProjectID: "p1", Format: "planka", Data: linkDoc})
	count := func(boardID string) int {
		var n int
		_ = e.DB.QueryRow(`SELECT COUNT(*) FROM card_links WHERE src_card_id IN (SELECT card_id FROM card_placements WHERE board_id=?)`, boardID).Scan(&n)
		return n
	}
	if n := count(b1.ID); n != 2 {
		t.Fatalf("want 2 valid links (relates, depends_on), got %d", n)
	}
	st := call[*ops.Stream](t, &ae, "board.export", boards.ExportIn{ID: b1.ID})
	var doc struct {
		CardLinks []boards.CardLinkDoc `json:"cardLinks"`
	}
	if err := json.Unmarshal(st.Data, &doc); err != nil || len(doc.CardLinks) != 2 {
		t.Fatalf("export links: %v %s", err, st.Data)
	}
	b2 := call[boards.Board](t, &ae, "board.import", &boards.ImportIn{ProjectID: "p1", Format: "planka", Data: string(st.Data), Name: "Again"})
	if n := count(b2.ID); n != 2 {
		t.Fatalf("round trip: %d links", n)
	}
}

// Duplicating a card does not copy its links.
func TestDuplicateDoesNotCopyLinks(t *testing.T) {
	e := fixture(t)
	call[cardextras.LinkItem](t, e, "cardlink.create", cardextras.LinkCreateIn{CardID: "c1", TargetID: "c2"})
	dup := call[any](t, e, "card.duplicate", cards.DuplicateIn{ID: "c1"})
	var n int
	_ = e.DB.QueryRow(`SELECT COUNT(*) FROM card_links`).Scan(&n)
	if n != 1 {
		t.Fatalf("duplicate copied links (%d rows): %v", n, dup)
	}
}
