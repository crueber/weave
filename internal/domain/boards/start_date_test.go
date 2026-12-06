package boards_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/ops"
)

func TestStartDateBoardTilesSortImportExportAndTemplates(t *testing.T) {
	e := fixture(t)
	b := newBoard(t, e, "Roadmap")
	l := addList(t, e, b.ID, "Todo")

	// Seed cards with varied start_date values (including NULL).
	addCard(t, e, b.ID, l.ID, "c1", "Late Start", 1000, "")
	addCard(t, e, b.ID, l.ID, "c2", "No Start", 2000, "")
	addCard(t, e, b.ID, l.ID, "c3", "Early Start", 3000, "")
	if _, err := e.DB.Exec(`UPDATE cards SET start_date='2026-12-10' WHERE id='c1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DB.Exec(`UPDATE cards SET start_date='2026-11-05' WHERE id='c3'`); err != nil {
		t.Fatal(err)
	}

	// Board view renders .boards-start on tiles, and list view renders Start column.
	m := mux(e)
	code, body := get(t, m, "/boards/"+b.ID, false)
	if code != 200 || !strings.Contains(body, `boards-start`) || !strings.Contains(body, `Starts Nov 5`) || !strings.Contains(body, `Starts Dec 10`) {
		t.Fatalf("board view missing start badge (%d): %s", code, body)
	}
	code, listBody := get(t, m, "/boards/"+b.ID+"?view=list", false)
	if code != 200 || !strings.Contains(listBody, `<th>Start</th><th>Due</th>`) || !strings.Contains(listBody, `<span class="boards-start">Nov 5</span>`) {
		t.Fatalf("list view missing Start column (%d): %s", code, listBody)
	}
	_, sheetBody := get(t, m, "/ui/lists/"+l.ID, false)
	if !strings.Contains(sheetBody, `<option value="startDate">by start date</option>`) {
		t.Errorf("list sheet missing startDate sort option")
	}

	// list.sort by startDate asc and desc keeps NULL start_date at the bottom in both directions.
	call[boards.List](t, e, "list.sort", boards.ListSortIn{ID: l.ID, Field: "startDate", Order: "asc"})
	if got := strings.Join(cardNames(t, e, l.ID), ","); got != "Early Start,Late Start,No Start" {
		t.Fatalf("sort startDate asc = %s", got)
	}
	call[boards.List](t, e, "list.sort", boards.ListSortIn{ID: l.ID, Field: "startDate", Order: "desc"})
	if got := strings.Join(cardNames(t, e, l.ID), ","); got != "Late Start,Early Start,No Start" {
		t.Fatalf("sort startDate desc = %s", got)
	}

	// JSON export + import round-trips startDate.
	st := call[*ops.Stream](t, e, "board.export", boards.ExportIn{ID: b.ID, Format: "json"})
	if !strings.Contains(string(st.Data), `"startDate": "2026-11-05"`) {
		t.Fatalf("JSON export missing startDate: %s", st.Data)
	}
	impJSON := call[boards.Board](t, e, "board.import", &boards.ImportIn{ProjectID: "p2", Format: "planka", Data: string(st.Data), Name: "JSON Copy"})
	var gotStart string
	if err := e.DB.QueryRow(`SELECT COALESCE(start_date,'') FROM cards WHERE board_id=? AND name='Early Start'`, impJSON.ID).Scan(&gotStart); err != nil || gotStart != "2026-11-05" {
		t.Fatalf("JSON import start_date = %q, err=%v", gotStart, err)
	}

	// CSV export + import round-trips start column.
	csvSt := call[*ops.Stream](t, e, "board.export", boards.ExportIn{ID: b.ID, Format: "csv"})
	if !strings.Contains(string(csvSt.Data), "list,name,description,start,due,completed,labels,members") || !strings.Contains(string(csvSt.Data), "Todo,Early Start,,2026-11-05,") {
		t.Fatalf("CSV export missing start: %s", csvSt.Data)
	}
	impCSV := call[boards.Board](t, e, "board.import", &boards.ImportIn{ProjectID: "p2", Format: "csv", Data: string(csvSt.Data), Name: "CSV Copy"})
	if err := e.DB.QueryRow(`SELECT COALESCE(start_date,'') FROM cards WHERE board_id=? AND name='Early Start'`, impCSV.ID).Scan(&gotStart); err != nil || gotStart != "2026-11-05" {
		t.Fatalf("CSV import start_date = %q, err=%v", gotStart, err)
	}

	// Trello import preserves start field.
	trelloJSON, _ := json.Marshal(map[string]any{
		"name":  "Trello",
		"lists": []map[string]any{{"id": "tl1", "name": "Todo", "pos": 1}},
		"cards": []map[string]any{{"id": "tc1", "idList": "tl1", "name": "Trello Card", "start": "2026-10-01T12:00:00Z", "pos": 1}},
	})
	impTrello := call[boards.Board](t, e, "board.import", &boards.ImportIn{ProjectID: "p2", Format: "trello", Data: string(trelloJSON)})
	if err := e.DB.QueryRow(`SELECT COALESCE(start_date,'') FROM cards WHERE board_id=? AND name='Trello Card'`, impTrello.ID).Scan(&gotStart); err != nil || gotStart != "2026-10-01T12:00:00Z" {
		t.Fatalf("Trello import start_date = %q, err=%v", gotStart, err)
	}

	// Published template stores startOffsetDays and instantiates relative floating YYYY-MM-DD start_date.
	tb := newBoard(t, e, "TplStart")
	tl := addList(t, e, tb.ID, "Todo")
	addCard(t, e, tb.ID, tl.ID, "tc", "Kickoff", 65536, time.Now().UTC().Add(10*24*time.Hour).Format(time.RFC3339))
	wantStart := time.Now().UTC().Add(4 * 24 * time.Hour).Format("2006-01-02")
	if _, err := e.DB.Exec(`UPDATE cards SET start_date=? WHERE id='tc'`, wantStart); err != nil {
		t.Fatal(err)
	}
	call[boards.Board](t, e, "board.template.publish", boards.TemplatePublishIn{ID: tb.ID, IsTemplate: true, Visibility: "public"})
	prev := call[boards.TemplatePreview](t, e, "board.template.get", boards.TemplateGetIn{TemplateID: tb.ID})
	if len(prev.Cards) != 1 || prev.Cards[0].StartOffsetDays == nil || *prev.Cards[0].StartOffsetDays != 4 {
		t.Fatalf("template preview startOffsetDays = %+v", prev.Cards)
	}
	inst := call[boards.Board](t, e, "board.instantiate", boards.InstantiateIn{ProjectID: "p2", TemplateID: tb.ID, Name: "Inst"})
	if err := e.DB.QueryRow(`SELECT COALESCE(start_date,'') FROM cards WHERE board_id=?`, inst.ID).Scan(&gotStart); err != nil || len(gotStart) != 10 {
		t.Fatalf("instantiated start_date = %q, err=%v", gotStart, err)
	}
	if g, err := time.Parse("2006-01-02", gotStart); err != nil || time.Until(g) < 2*24*time.Hour || time.Until(g) > 5*24*time.Hour {
		t.Fatalf("instantiated start_date = %q, want ~4 days out", gotStart)
	}
}
