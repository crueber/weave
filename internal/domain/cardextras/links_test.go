package cardextras_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/cardextras"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/testutil"
)

// linkFixture adds: c3 (closed, same board), c4 (draft), a second project/board b9 that ued cannot see (card c9), and
// a board b2 that ued can see (card c5).
func linkFixture(t *testing.T) *ops.Env {
	e := fixture(t)
	now := db.Now()
	for _, s := range []string{
		`INSERT INTO cards(id,board_id,list_id,position,name,is_closed,list_changed_at,created_at) VALUES('c3','b1','l1',3,'Closed card',1,'` + now + `','` + now + `')`,
		`INSERT INTO cards(id,board_id,list_id,position,name,is_draft,list_changed_at,created_at) VALUES('c4','b1','l1',4,'Draft card',1,'` + now + `','` + now + `')`,
		`INSERT INTO projects(id,name,created_at) VALUES('p9','Secret','` + now + `')`,
		`INSERT INTO boards(id,project_id,position,name,created_at) VALUES('b9','p9',1,'Hidden board','` + now + `')`,
		`INSERT INTO lists(id,board_id,type,position,name,created_at) VALUES('l9','b9','active',1,'Hidden col','` + now + `')`,
		`INSERT INTO cards(id,board_id,list_id,position,name,list_changed_at,created_at) VALUES('c9','b9','l9',1,'Secret plan','` + now + `','` + now + `')`,
		`INSERT INTO boards(id,project_id,position,name,created_at) VALUES('b2','p1',2,'Other board','` + now + `')`,
		`INSERT INTO board_memberships(id,board_id,user_id,role,can_comment,created_at) VALUES('m22','b2','ued','editor',NULL,'` + now + `')`,
		`INSERT INTO lists(id,board_id,type,position,name,created_at) VALUES('l2','b2','active',1,'Doing','` + now + `')`,
		`INSERT INTO cards(id,board_id,list_id,position,name,list_changed_at,created_at) VALUES('c5','b2','l2',1,'Card five','` + now + `','` + now + `')`,
	} {
		if _, err := e.DB.Exec(s); err != nil {
			t.Fatalf("seed: %v\n%s", err, s)
		}
	}
	return e
}

func TestCardLinksCRUD(t *testing.T) {
	e := linkFixture(t)
	l := call[cardextras.LinkItem](t, e, "cardlink.create", cardextras.LinkCreateIn{CardID: "c1", TargetID: "c2", Type: "relates"})
	if l.Label != "relates to" || l.Card.ID != "c2" || l.Card.State != "open" || l.Card.BoardName != "B" || l.Card.ListName != "L" {
		t.Fatalf("%+v", l)
	}
	// symmetric: stored once, listed from both ends, and the reverse relates is a duplicate
	wantErr(t, e, "cardlink.create", cardextras.LinkCreateIn{CardID: "c2", TargetID: "c1", Type: "relates"}, "conflict")
	wantErr(t, e, "cardlink.create", cardextras.LinkCreateIn{CardID: "c1", TargetID: "c2"}, "conflict")
	if got := call[cardextras.LinksOut](t, e, "cardlink.list", cardextras.LinksIn{CardID: "c2"}); len(got.Items) != 1 || got.Items[0].Card.ID != "c1" || !got.CanEdit {
		t.Fatalf("%+v", got)
	}
	// depends_on read from both ends
	call[cardextras.LinkItem](t, e, "cardlink.create", cardextras.LinkCreateIn{CardID: "c1", TargetID: "c3", Type: "depends_on"})
	call[cardextras.LinkItem](t, e, "cardlink.create", cardextras.LinkCreateIn{CardID: "c2", TargetID: "c1", Type: "depends_on"})
	wantErr(t, e, "cardlink.create", cardextras.LinkCreateIn{CardID: "c1", TargetID: "c2", Type: "depends_on"}, "conflict") // direct reverse
	out := call[cardextras.LinksOut](t, e, "cardlink.list", cardextras.LinksIn{CardID: "c1"})
	labels := []string{}
	for _, it := range out.Items {
		labels = append(labels, it.Label+":"+it.Card.ID+":"+it.Card.State)
	}
	if got := strings.Join(labels, ","); got != "depends on:c3:closed,is depended on by:c2:open,relates to:c2:open" {
		t.Fatalf("labels %s", got)
	}
	if out.Blocked {
		t.Fatal("the only dependency of c1 is closed: not blocked")
	}
	if !call[cardextras.LinksOut](t, e, "cardlink.list", cardextras.LinksIn{CardID: "c2"}).Blocked {
		t.Fatal("c2 depends on the open c1: blocked")
	}
	if b := cardextras.BlockedBy(e, []string{"c1", "c2"}); b["c1"] || !b["c2"] {
		t.Fatalf("BlockedBy %v", b)
	}
	// validation
	wantErr(t, e, "cardlink.create", cardextras.LinkCreateIn{CardID: "c1", TargetID: "c1"}, "validation")
	wantErr(t, e, "cardlink.create", cardextras.LinkCreateIn{CardID: "c1", TargetID: "c2", Type: "duplicates"}, "validation")
	wantErr(t, e, "cardlink.create", cardextras.LinkCreateIn{CardID: "c1", TargetID: "nope"}, "not_found")
	wantErr(t, e, "cardlink.create", cardextras.LinkCreateIn{CardID: "c1", TargetID: "c4"}, "not_found") // draft
	// delete, from either end; cascade on card delete
	call[cardextras.DeletedOut](t, e, "cardlink.delete", cardextras.LinkDeleteIn{ID: l.ID})
	wantErr(t, e, "cardlink.delete", cardextras.LinkDeleteIn{ID: l.ID}, "not_found")
	if _, err := e.DB.Exec(`DELETE FROM cards WHERE id='c3'`); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = e.DB.QueryRow(`SELECT COUNT(*) FROM card_links WHERE src_card_id='c3' OR dst_card_id='c3'`).Scan(&n)
	if n != 0 {
		t.Fatalf("links of a deleted card must cascade, %d left", n)
	}
	// schema constraints hold even around the ops
	if _, err := e.DB.Exec(`INSERT INTO card_links(id,src_card_id,dst_card_id,type,created_at) VALUES('x','c1','c1','relates','t')`); err == nil {
		t.Fatal("self link must be refused by the schema")
	}
	if _, err := e.DB.Exec(`INSERT INTO card_links(id,src_card_id,dst_card_id,type,created_at) VALUES('x','c1','c2','duplicates','t')`); err == nil {
		t.Fatal("unknown type must be refused by the schema")
	}
}

func TestCardLinksPermissions(t *testing.T) {
	e := linkFixture(t)
	// viewer cannot add; outsider sees nothing
	wantErr(t, testutil.As(e, viewer), "cardlink.create", cardextras.LinkCreateIn{CardID: "c1", TargetID: "c2"}, "forbidden")
	wantErr(t, testutil.As(e, outsider), "cardlink.create", cardextras.LinkCreateIn{CardID: "c1", TargetID: "c2"}, "not_found")
	wantErr(t, testutil.As(e, outsider), "cardlink.list", cardextras.LinksIn{CardID: "c1"}, "not_found")
	wantErr(t, testutil.As(e, viewer), "cardlink.search", cardextras.LinkSearchIn{CardID: "c1", Q: "card"}, "forbidden")
	if l := call[cardextras.LinksOut](t, testutil.As(e, viewer), "cardlink.list", cardextras.LinksIn{CardID: "c1"}); l.CanEdit {
		t.Fatal("viewer must not get CanEdit")
	}
	// a target the editor cannot see answers not_found, like a missing card
	wantErr(t, e, "cardlink.create", cardextras.LinkCreateIn{CardID: "c1", TargetID: "c9"}, "not_found")
	// the secret card links to c1 (set up directly); ued sees no trace of it, not even a count
	if _, err := e.DB.Exec(`INSERT INTO card_links(id,src_card_id,dst_card_id,type,created_at) VALUES('hl','c9','c1','depends_on','t')`); err != nil {
		t.Fatal(err)
	}
	call[cardextras.LinkItem](t, e, "cardlink.create", cardextras.LinkCreateIn{CardID: "c1", TargetID: "c2"})
	out := call[cardextras.LinksOut](t, e, "cardlink.list", cardextras.LinksIn{CardID: "c1"})
	if len(out.Items) != 1 {
		t.Fatalf("hidden link leaked: %+v", out)
	}
	raw, _ := json.Marshal(out)
	if strings.Contains(string(raw), "Secret") || strings.Contains(string(raw), `"c9"`) {
		t.Fatalf("hidden card named: %s", raw)
	}
	// removing needs Edit on either end: the editor of c1 may drop the link from the hidden card
	wantErr(t, testutil.As(e, viewer), "cardlink.delete", cardextras.LinkDeleteIn{ID: "hl"}, "forbidden")
	call[cardextras.DeletedOut](t, e, "cardlink.delete", cardextras.LinkDeleteIn{ID: "hl"})
}

func TestCardLinksDeleteNeedsEditOnAnEnd(t *testing.T) {
	e := linkFixture(t)
	l := call[cardextras.LinkItem](t, e, "cardlink.create", cardextras.LinkCreateIn{CardID: "c1", TargetID: "c5"})
	wantErr(t, testutil.As(e, viewer), "cardlink.delete", cardextras.LinkDeleteIn{ID: l.ID}, "forbidden")
	wantErr(t, testutil.As(e, outsider), "cardlink.delete", cardextras.LinkDeleteIn{ID: l.ID}, "not_found")
	call[cardextras.DeletedOut](t, e, "cardlink.delete", cardextras.LinkDeleteIn{ID: l.ID})
}

func TestCardLinkSearch(t *testing.T) {
	e := linkFixture(t)
	r := call[cardextras.LinkSearchOut](t, e, "cardlink.search", cardextras.LinkSearchIn{CardID: "c1", Q: "card"})
	ids := []string{}
	for _, c := range r.Items {
		ids = append(ids, c.ID)
	}
	// current board first (c2, c3 by name), then the other board (c5); never self, drafts or the hidden board
	if got := strings.Join(ids, ","); got != "c3,c2,c5" && got != "c2,c3,c5" {
		t.Fatalf("order %s", got)
	}
	raw, _ := json.Marshal(r)
	if strings.Contains(string(raw), "Secret") || strings.Contains(string(raw), "Draft") {
		t.Fatalf("%s", raw)
	}
	if r := call[cardextras.LinkSearchOut](t, e, "cardlink.search", cardextras.LinkSearchIn{CardID: "c1", Q: "secret"}); len(r.Items) != 0 {
		t.Fatalf("hidden card found: %+v", r)
	}
	// already linked cards drop out; LIKE wildcards are literal; limit is honoured
	call[cardextras.LinkItem](t, e, "cardlink.create", cardextras.LinkCreateIn{CardID: "c1", TargetID: "c2"})
	r = call[cardextras.LinkSearchOut](t, e, "cardlink.search", cardextras.LinkSearchIn{CardID: "c1", Q: "card two"})
	if len(r.Items) != 0 {
		t.Fatalf("linked card offered: %+v", r)
	}
	if r := call[cardextras.LinkSearchOut](t, e, "cardlink.search", cardextras.LinkSearchIn{CardID: "c1", Q: "%"}); len(r.Items) != 0 {
		t.Fatalf("wildcard matched: %+v", r)
	}
	if r := call[cardextras.LinkSearchOut](t, e, "cardlink.search", cardextras.LinkSearchIn{CardID: "c1", Q: "card", Limit: 1}); len(r.Items) != 1 {
		t.Fatalf("limit: %+v", r)
	}
	// empty query lists the current board
	if r := call[cardextras.LinkSearchOut](t, e, "cardlink.search", cardextras.LinkSearchIn{CardID: "c1"}); len(r.Items) == 0 || r.Items[0].BoardID != "b1" {
		t.Fatalf("empty query: %+v", r)
	}
}

func TestCardLinkEventsNameNoOtherCard(t *testing.T) {
	e := linkFixture(t)
	call[cardextras.LinkItem](t, e, "cardlink.create", cardextras.LinkCreateIn{CardID: "c1", TargetID: "c5"})
	rows, err := e.DB.Query(`SELECT card_id,data FROM actions WHERE type='cardUpdate'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var card, data string
		_ = rows.Scan(&card, &data)
		seen[card] = true
		for _, other := range []string{"c1", "c5"} {
			if other != card && strings.Contains(data, `"`+other+`"`) {
				t.Fatalf("event of %s names %s: %s", card, other, data)
			}
		}
		if !strings.Contains(data, `"links"`) || !strings.Contains(data, `"quiet":true`) {
			t.Fatalf("data %s", data)
		}
	}
	if !seen["c1"] || !seen["c5"] {
		t.Fatalf("events on both ends expected, got %v", seen)
	}
}
