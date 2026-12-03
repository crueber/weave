package boards_test

import (
	"strings"
	"testing"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/testutil"
)

func TestBoardExcludeFromOpenRoundTrip(t *testing.T) {
	e := fixture(t)
	b := newBoard(t, e, "Counts export")
	l := addList(t, e, b.ID, "Waiting")
	yes := true
	call[boards.List](t, e, "list.update", boards.ListUpdateIn{ID: l.ID, ExcludeFromOpen: &yes, CollapsedByDefault: &yes})

	stream := call[*ops.Stream](t, e, "board.export", boards.ExportIn{ID: b.ID, Format: "json"})
	if !strings.Contains(string(stream.Data), `"excludeFromOpen": true`) {
		t.Fatalf("export misses excludeFromOpen: %s", stream.Data)
	}
	if !strings.Contains(string(stream.Data), `"collapsedByDefault": true`) {
		t.Fatalf("export misses collapsedByDefault: %s", stream.Data)
	}
	nb := call[boards.Board](t, e, "board.import", boards.ImportIn{ProjectID: b.ProjectID, Format: "planka", Data: string(stream.Data)})
	for _, got := range call[[]boards.List](t, e, "list.list", boards.ListListIn{BoardID: nb.ID}) {
		if got.Name != nil && *got.Name == "Waiting" {
			if !got.ExcludeFromOpen {
				t.Fatal("import lost excludeFromOpen")
			}
			if !got.CollapsedByDefault {
				t.Fatal("import lost collapsedByDefault")
			}
			return
		}
	}
	t.Fatal("imported board has no Waiting column")
}

func TestBoardExportRedactsPrivateLinkedTasks(t *testing.T) {
	e := fixture(t)
	now := db.Now()

	bA := newBoard(t, e, "Board A")
	bB := newBoard(t, e, "Private Board B")
	lA := addList(t, e, bA.ID, "Todo")
	lB := addList(t, e, bB.ID, "Secret")

	// Grant viewer access ONLY to Board A (not Board B).
	call[boards.Member](t, e, "board.member.add", boards.MemberAddIn{BoardID: bA.ID, UserID: viewer.UserID, Role: "viewer"})

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.DB.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO cards(id,board_id,list_id,position,name,list_changed_at,created_at) VALUES
		('c-host',?,?,1,'Host Card',?,?),
		('c-vis',?,?,2,'Visible Sibling Card',?,?),
		('c-priv',?,?,1,'PRIVATE_BOARD_B_RENAMED',?,?)`,
		bA.ID, lA.ID, now, now,
		bA.ID, lA.ID, now, now,
		bB.ID, lB.ID, now, now)
	mustExec(`INSERT INTO task_lists(id,card_id,position,name,created_at) VALUES('tl-1','c-host',1,'Checklist',?)`, now)
	mustExec(`INSERT INTO tasks(id,task_list_id,linked_card_id,position,name,is_completed,created_at) VALUES
		('tk-1','tl-1',NULL,1,'Plain task item',0,?),
		('tk-2','tl-1','c-vis',2,'Visible Sibling Card',0,?),
		('tk-3','tl-1','c-priv',3,'PRIVATE_BOARD_B_OLD_SNAPSHOT',0,?)`, now, now, now)

	viewEnv := testutil.As(e, viewer)

	// JSON export for Board A viewer must redact private linked task to "Linked card".
	jsonStream := call[*ops.Stream](t, viewEnv, "board.export", boards.ExportIn{ID: bA.ID, Format: "json"})
	jsonBody := string(jsonStream.Data)
	for _, want := range []string{"Plain task item", "Visible Sibling Card", "Linked card"} {
		if !strings.Contains(jsonBody, want) {
			t.Fatalf("board.export json missing %q: %s", want, jsonBody)
		}
	}
	for _, secret := range []string{"PRIVATE_BOARD_B_OLD_SNAPSHOT", "PRIVATE_BOARD_B_RENAMED"} {
		if strings.Contains(jsonBody, secret) {
			t.Fatalf("board.export json leaked private linked card title %q: %s", secret, jsonBody)
		}
	}

	// CSV export for Board A viewer must also never leak private linked task titles.
	csvStream := call[*ops.Stream](t, viewEnv, "board.export", boards.ExportIn{ID: bA.ID, Format: "csv"})
	csvBody := string(csvStream.Data)
	for _, secret := range []string{"PRIVATE_BOARD_B_OLD_SNAPSHOT", "PRIVATE_BOARD_B_RENAMED"} {
		if strings.Contains(csvBody, secret) {
			t.Fatalf("board.export csv leaked private linked card title %q: %s", secret, csvBody)
		}
	}

	// Authorized manager of both boards still sees the linked task title in JSON export.
	adminStream := call[*ops.Stream](t, e, "board.export", boards.ExportIn{ID: bA.ID, Format: "json"})
	if !strings.Contains(string(adminStream.Data), "PRIVATE_BOARD_B_OLD_SNAPSHOT") {
		t.Fatalf("authorized board.export json unexpectedly redacted linked task title")
	}
}
