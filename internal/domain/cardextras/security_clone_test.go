package cardextras_test

import (
	"bytes"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/cardextras"
	"github.com/crueber/weave/internal/domain/cards"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/testutil"
	"github.com/crueber/weave/internal/web"
)

// Card 1: Linked task must not leak a hidden-board card's title or closed state,
// and an editor cannot link a card they cannot view.
func TestLinkedTaskHidesPrivateBoardCard(t *testing.T) {
	e := fixture(t)
	now := db.Now()
	// Private board b2 in a separate project p2, visible ONLY to uadmin (not ued or uview).
	for _, q := range []string{
		`INSERT INTO projects(id,name,created_at) VALUES('p2','Private Proj','` + now + `')`,
		`INSERT INTO project_managers(id,project_id,user_id,created_at) VALUES('pm-p2','p2','uadmin','` + now + `')`,
		`INSERT INTO boards(id,project_id,position,name,created_at) VALUES('b2','p2',1,'Secret Board','` + now + `')`,
		`INSERT INTO lists(id,board_id,type,position,name,created_at) VALUES('l2','b2','closed',1,'Done','` + now + `')`,
		`INSERT INTO cards(id,board_id,list_id,position,name,is_closed,list_changed_at,created_at) VALUES('c-secret','b2','l2',1,'Top Secret Acquisition',1,'` + now + `','` + now + `')`,
	} {
		if _, err := e.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	adm := testutil.As(e, admin)
	vw := testutil.As(e, viewer)

	tl := call[cardextras.TaskListItem](t, adm, "tasklist.create", cardextras.TaskListCreateIn{CardID: "c1", Name: "Dependencies"})

	// Editor of Board A (ued) CANNOT see Board B -> linking to c-secret must fail with not_found.
	wantErr(t, e, "task.create", cardextras.TaskCreateIn{TaskListID: tl.ID, LinkedCardID: ptr("c-secret")}, "not_found")
	tPlain := call[cardextras.TaskItem](t, e, "task.create", cardextras.TaskCreateIn{TaskListID: tl.ID, Name: "Normal task"})
	wantErr(t, e, "task.update", cardextras.TaskUpdateIn{ID: tPlain.ID, LinkedCardID: ptr("c-secret")}, "not_found")

	// User who CAN see both boards (uadmin) creates two linked tasks on Card A pointing to closed c-secret:
	// one without an explicit name and one with an explicit task name.
	tAuto := call[cardextras.TaskItem](t, adm, "task.create", cardextras.TaskCreateIn{TaskListID: tl.ID, LinkedCardID: ptr("c-secret")})
	tNamed := call[cardextras.TaskItem](t, adm, "task.create", cardextras.TaskCreateIn{TaskListID: tl.ID, Name: "Track upstream", LinkedCardID: ptr("c-secret")})
	// Completing the task must also never leak the linked card's title into actions.
	call[cardextras.TaskItem](t, adm, "task.update", cardextras.TaskUpdateIn{ID: tAuto.ID, IsCompleted: ptr(true)})

	// Viewer of Board A (no access to Board B) reads tasklist.list: must see "Linked card" and LinkedCardClosed=false.
	lists := call[[]cardextras.TaskListItem](t, vw, "tasklist.list", cardextras.TaskListsIn{CardID: "c1"})
	if len(lists) != 1 {
		t.Fatalf("lists=%d", len(lists))
	}
	byID := map[string]cardextras.TaskItem{}
	for _, tk := range lists[0].Tasks {
		byID[tk.ID] = tk
	}
	for _, id := range []string{tAuto.ID, tNamed.ID} {
		tk := byID[id]
		if tk.LinkedCardName == nil || *tk.LinkedCardName != "Linked card" {
			t.Fatalf("task %s leaked LinkedCardName=%v", id, tk.LinkedCardName)
		}
		if tk.LinkedCardClosed {
			t.Fatalf("task %s leaked LinkedCardClosed=true", id)
		}
		if strings.Contains(tk.Name, "Top Secret") {
			t.Fatalf("task %s leaked secret title in Name=%q", id, tk.Name)
		}
	}
	if byID[tAuto.ID].Name != "Linked card" {
		t.Fatalf("auto-named cross-board task name = %q, want Linked card", byID[tAuto.ID].Name)
	}
	if byID[tNamed.ID].Name != "Linked card" {
		t.Fatalf("unviewable linked task name = %q, want Linked card", byID[tNamed.ID].Name)
	}

	// Authorized viewer (uadmin) still sees the real task name, linked card name and closed state.
	admLists := call[[]cardextras.TaskListItem](t, adm, "tasklist.list", cardextras.TaskListsIn{CardID: "c1"})
	admByID := map[string]cardextras.TaskItem{}
	for _, tk := range admLists[0].Tasks {
		admByID[tk.ID] = tk
	}
	if admByID[tNamed.ID].Name != "Track upstream" || admByID[tNamed.ID].LinkedCardName == nil || *admByID[tNamed.ID].LinkedCardName != "Top Secret Acquisition" || !admByID[tNamed.ID].LinkedCardClosed {
		t.Fatalf("authorized viewer lost linked card info: %+v", admByID[tNamed.ID])
	}

	// Regression: link a task while the target card IS shared on b1 (so tasks.name snapshots its title),
	// then move the target card off b1 onto private board b2 and rename it.
	// Redaction must NOT rely on title equality: the old snapshot must stay redacted on read and in task.updated!
	for _, q := range []string{
		`INSERT INTO cards(id,board_id,list_id,position,name,list_changed_at,created_at) VALUES('c-moved','b1','l1',3,'Confidential Merger','` + now + `','` + now + `')`,
	} {
		if _, err := e.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	tSnap := call[cardextras.TaskItem](t, adm, "task.create", cardextras.TaskCreateIn{TaskListID: tl.ID, LinkedCardID: ptr("c-moved")})
	if tSnap.Name != "Confidential Merger" {
		t.Fatalf("expected same-board snapshot name, got %q", tSnap.Name)
	}
	// Move c-moved onto private board b2 and rename it so tasks.name != cards.name.
	if _, err := e.DB.Exec(`UPDATE card_placements SET board_id='b2', list_id='l2' WHERE card_id='c-moved' AND is_home=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DB.Exec(`UPDATE cards SET name='Renamed Private Deal' WHERE id='c-moved'`); err != nil {
		t.Fatal(err)
	}
	// Trigger task.update on the linked task to verify actions never emit the stale title snapshot.
	call[cardextras.TaskItem](t, adm, "task.update", cardextras.TaskUpdateIn{ID: tSnap.ID, IsCompleted: ptr(true)})

	listsAfterMove := call[[]cardextras.TaskListItem](t, vw, "tasklist.list", cardextras.TaskListsIn{CardID: "c1"})
	var snapAfter cardextras.TaskItem
	for _, tk := range listsAfterMove[0].Tasks {
		if tk.ID == tSnap.ID {
			snapAfter = tk
		}
	}
	if snapAfter.Name != "Linked card" || snapAfter.LinkedCardName == nil || *snapAfter.LinkedCardName != "Linked card" {
		t.Fatalf("stale linked task snapshot leaked after unplace+rename: %+v", snapAfter)
	}

	// Card sheet HTML fragment rendered for Board A viewer must not contain secret title or "(closed)".
	mux := http.NewServeMux()
	web.Mount(mux, func(r *http.Request) *ops.Env {
		env := testutil.As(e, viewer)
		env.Ctx, env.Req = r.Context(), r
		return env
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/ui/cards/c1/tasks", nil)
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("GET /ui/cards/c1/tasks: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "Top Secret Acquisition") || strings.Contains(body, "(closed)") {
		t.Fatalf("UI tasks fragment leaked secret linked card info:\n%s", body)
	}
	if !strings.Contains(body, "Linked card") {
		t.Fatalf("UI tasks fragment missing opaque label:\n%s", body)
	}

	// Board A's actions rows must NEVER contain Card B's secret title.
	rows, err := e.DB.Query(`SELECT type, data FROM actions WHERE board_id='b1'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var typ, data string
		if err := rows.Scan(&typ, &data); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(data, "Top Secret") || strings.Contains(data, "Confidential Merger") || strings.Contains(data, "Renamed Private Deal") {
			t.Fatalf("Board A action %s leaked secret card title: %s", typ, data)
		}
	}
}

// Card 2: Duplicate copies tasks, attachments (independent disk files + cover), custom fields, comments, and time;
// recurrence and templates preserve checklists (reset to incomplete), attachments, and custom fields.
func TestDuplicateAndRecurrenceCopyCardExtras(t *testing.T) {
	e := fixture(t)

	// 1. Task lists + tasks (one completed, one open, with assignee)
	tl := call[cardextras.TaskListItem](t, e, "tasklist.create", cardextras.TaskListCreateIn{CardID: "c1", Name: "Launch", ShowOnFrontOfCard: true})
	t1 := call[cardextras.TaskItem](t, e, "task.create", cardextras.TaskCreateIn{TaskListID: tl.ID, Name: "Step 1", AssigneeUserID: ptr("uview"), IsCompleted: true})
	call[cardextras.TaskItem](t, e, "task.create", cardextras.TaskCreateIn{TaskListID: tl.ID, Name: "Step 2"})

	// 2. File attachment (PNG -> auto-cover + thumbnail) + link attachment
	imgBytes := pngBytes(120, 80)
	attFile := call[cardextras.AttachmentItem](t, e, "attachment.create", cardextras.AttachmentCreateIn{
		CardID: "c1",
		File:   &ops.File{Name: "hero.png", ContentType: "image/png", Data: imgBytes},
	})
	call[cardextras.AttachmentItem](t, e, "attachment.create", cardextras.AttachmentCreateIn{
		CardID: "c1",
		URL:    "https://example.org/spec",
		Name:   "Spec",
	})

	// 3. Board-wide custom fields (standalone, single-value group, repeatable group)
	sf := call[cardextras.FieldItem](t, e, "customfield.create", cardextras.FieldCreateIn{BoardID: "b1", Name: "Owner", Type: "text"})
	call[cardextras.ValueItem](t, e, "customfieldvalue.set", cardextras.ValueSetIn{CardID: "c1", FieldID: sf.ID, Content: "Alice"})

	bg := call[cardextras.GroupItem](t, e, "customfieldgroup.create", cardextras.GroupCreateIn{BoardID: "b1", Name: "BoardMeta"})
	bf := call[cardextras.FieldItem](t, e, "customfield.create", cardextras.FieldCreateIn{GroupID: bg.ID, Name: "Priority", Type: "text", ShowOnFrontOfCard: true})
	call[cardextras.ValueItem](t, e, "customfieldvalue.set", cardextras.ValueSetIn{CardID: "c1", GroupID: bg.ID, FieldID: bf.ID, Content: "P1"})

	cg := call[cardextras.GroupItem](t, e, "customfieldgroup.create", cardextras.GroupCreateIn{BoardID: "b1", Name: "Parts", Repeatable: true})
	cf := call[cardextras.FieldItem](t, e, "customfield.create", cardextras.FieldCreateIn{GroupID: cg.ID, Name: "Item", Type: "text"})
	row1 := call[cardextras.RowItem](t, e, "customfieldrow.create", cardextras.RowCreateIn{CardID: "c1", GroupID: cg.ID})
	call[cardextras.ValueItem](t, e, "customfieldvalue.set", cardextras.ValueSetIn{CardID: "c1", GroupID: cg.ID, FieldID: cf.ID, RowID: row1.ID, Content: "Bolt"})

	// 4. Comments + time entries
	call[cardextras.CommentItem](t, e, "comment.create", cardextras.CommentCreateIn{CardID: "c1", Text: "First note"})
	call[cardextras.CommentItem](t, e, "comment.create", cardextras.CommentCreateIn{CardID: "c1", Text: "Second note"})
	call[cardextras.TimeSummary](t, e, "time.add", cardextras.TimeAddIn{CardID: "c1", Minutes: 25, Note: "work"})

	// Duplicate c1
	dup := call[cards.Card](t, e, "card.duplicate", cards.DuplicateIn{ID: "c1"})

	// Verify tasks copied with completion & assignee preserved
	dupLists := call[[]cardextras.TaskListItem](t, e, "tasklist.list", cardextras.TaskListsIn{CardID: dup.ID})
	if len(dupLists) != 1 || dupLists[0].TasksTotal != 2 || dupLists[0].TasksCompleted != 1 || !dupLists[0].ShowOnFrontOfCard {
		t.Fatalf("duplicate task lists = %+v", dupLists)
	}
	if dupLists[0].Tasks[0].ID == t1.ID || dupLists[0].Tasks[0].AssigneeUserID == nil || *dupLists[0].Tasks[0].AssigneeUserID != "uview" {
		t.Fatalf("duplicate task[0] = %+v", dupLists[0].Tasks[0])
	}

	// Verify attachments copied, cover points to the new attachment, and deleting duplicate's file leaves original intact!
	dupAtts := call[[]cardextras.AttachmentItem](t, e, "attachment.list", cardextras.CardIDIn{CardID: dup.ID})
	if len(dupAtts) != 2 {
		t.Fatalf("duplicate attachments = %d, want 2", len(dupAtts))
	}
	var dupFile cardextras.AttachmentItem
	for _, a := range dupAtts {
		if a.Type == "file" {
			dupFile = a
		}
	}
	if dupFile.ID == "" || dupFile.ID == attFile.ID || !dupFile.IsCover {
		t.Fatalf("duplicate file attachment = %+v (orig=%s)", dupFile, attFile.ID)
	}
	stDup := call[*ops.Stream](t, e, "attachment.download", cardextras.AttachmentDownloadIn{ID: dupFile.ID, Name: dupFile.Name})
	dupBytes, _ := io.ReadAll(stDup.Reader)
	stDup.Reader.Close()
	if !bytes.Equal(dupBytes, imgBytes) {
		t.Fatal("duplicated attachment file content mismatch")
	}
	// Delete duplicated attachment and verify original file & thumbnail are still intact!
	call[cardextras.DeletedOut](t, e, "attachment.delete", cardextras.IDIn{ID: dupFile.ID})
	stOrig := call[*ops.Stream](t, e, "attachment.download", cardextras.AttachmentDownloadIn{ID: attFile.ID, Name: attFile.Name})
	origBytes, _ := io.ReadAll(stOrig.Reader)
	stOrig.Reader.Close()
	if !bytes.Equal(origBytes, imgBytes) {
		t.Fatal("deleting duplicated attachment corrupted original file")
	}
	stThumb := call[*ops.Stream](t, e, "attachment.thumbnail", cardextras.ThumbnailIn{ID: attFile.ID})
	thumbBytes, _ := io.ReadAll(stThumb.Reader)
	stThumb.Reader.Close()
	if len(thumbBytes) == 0 {
		t.Fatal("deleting duplicated attachment removed original thumbnail")
	}

	// Verify standalone, board-wide, and repeatable custom fields & rows copied
	dupGroups := call[[]cardextras.GroupItem](t, e, "customfieldgroup.list", cardextras.GroupListIn{CardID: dup.ID})
	if len(dupGroups) != 3 {
		t.Fatalf("duplicate custom field groups = %+v, want 3", dupGroups)
	}
	foundStandalone, foundBoard, foundRep := false, false, false
	for _, g := range dupGroups {
		if g.ID == "" && len(g.Rows) == 1 && g.Rows[0].Values[sf.ID] == "Alice" {
			foundStandalone = true
		}
		if g.ID == bg.ID && len(g.Rows) == 1 && g.Rows[0].Values[bf.ID] == "P1" {
			foundBoard = true
		}
		if g.ID == cg.ID && g.Repeatable && len(g.Rows) == 1 && g.Rows[0].ID != row1.ID && len(g.Fields) == 1 && g.Rows[0].Values[cf.ID] == "Bolt" {
			foundRep = true
		}
	}
	if !foundStandalone || !foundBoard || !foundRep {
		t.Fatalf("duplicate custom fields mismatch: standalone=%v board=%v rep=%v groups=%+v", foundStandalone, foundBoard, foundRep, dupGroups)
	}

	// Verify comments and time entries copied on duplicate
	dupComments := call[cardextras.CommentsOut](t, e, "comment.list", cardextras.CommentsIn{CardID: dup.ID})
	if dupComments.Total != 2 || len(dupComments.Items) != 2 {
		t.Fatalf("duplicate comments = %+v, want 2", dupComments)
	}
	dupTime := call[cardextras.TimeSummary](t, e, "time.list", cardextras.CardIDIn{CardID: dup.ID})
	if dupTime.RecordedSeconds != 25*60 || len(dupTime.Entries) != 1 {
		t.Fatalf("duplicate time = %+v, want 1500s / 1 entry", dupTime)
	}

	// Recurrence: set due date + daily recurrence on c1, run recurrence -> checklist preserved & reset to incomplete,
	// custom fields & attachments preserved, comments & time reset for the new cycle!
	call[cards.Card](t, e, "card.due.set", cards.DueIn{ID: "c1", DueDate: "2026-06-01T10:00:00Z"})
	call[cards.Card](t, e, "card.recurrence.set", cards.RecurrenceIn{ID: "c1", Recurrence: `{"freq":"daily","interval":1}`})
	recOut := call[cards.RecurrenceRunOut](t, e, "card.recurrence.run", cards.IDIn{ID: "c1"})
	if recOut.NextCardID == "" {
		t.Fatal("recurrence did not spawn next card")
	}
	recLists := call[[]cardextras.TaskListItem](t, e, "tasklist.list", cardextras.TaskListsIn{CardID: recOut.NextCardID})
	if len(recLists) != 1 || recLists[0].TasksTotal != 2 || recLists[0].TasksCompleted != 0 {
		t.Fatalf("recurrence task lists = %+v, want 2 tasks with 0 completed", recLists)
	}
	recAtts := call[[]cardextras.AttachmentItem](t, e, "attachment.list", cardextras.CardIDIn{CardID: recOut.NextCardID})
	if len(recAtts) != 2 {
		t.Fatalf("recurrence attachments = %d, want 2", len(recAtts))
	}
	recGroups := call[[]cardextras.GroupItem](t, e, "customfieldgroup.list", cardextras.GroupListIn{CardID: recOut.NextCardID})
	if len(recGroups) != 3 {
		t.Fatalf("recurrence custom field groups = %d, want 3", len(recGroups))
	}
	recComments := call[cardextras.CommentsOut](t, e, "comment.list", cardextras.CommentsIn{CardID: recOut.NextCardID})
	if recComments.Total != 0 || len(recComments.Items) != 0 {
		t.Fatalf("recurrence should not copy old comments: %+v", recComments)
	}
	recTime := call[cardextras.TimeSummary](t, e, "time.list", cardextras.CardIDIn{CardID: recOut.NextCardID})
	if recTime.RecordedSeconds != 0 || len(recTime.Entries) != 0 {
		t.Fatalf("recurrence should not copy old time entries: %+v", recTime)
	}
}

// Item 3a & 3b: CardBadges never leaks a hidden home board's custom fields, CardBadgesOn requires placement on boardID,
// and task assignees must have access to a placement board of the card that the caller can see.
func TestBadgesHiddenHomeAndTaskAssigneeValidation(t *testing.T) {
	e := fixture(t)
	now := db.Now()
	// Second board b2 in p1; u-b2only can view/edit b2 ONLY (no access to home board b1).
	// u-b1only is on b1 ONLY (uview is already b1-only).
	for _, q := range []string{
		`INSERT INTO boards(id,project_id,position,name,created_at) VALUES('b2','p1',2,'B2','` + now + `')`,
		`INSERT INTO lists(id,board_id,type,position,name,created_at) VALUES('l2','b2','active',1,'L2','` + now + `')`,
		`INSERT INTO users(id,email,name,role,created_at) VALUES('u-b2only','b2only@x','B2Only','boardUser','` + now + `')`,
		`INSERT INTO board_memberships(id,board_id,user_id,role,can_comment,created_at) VALUES('mb2-ed','b2','ued','editor',1,'` + now + `'),('mb2-only','b2','u-b2only','editor',1,'` + now + `')`,
		`INSERT INTO card_placements(card_id,board_id,list_id,position,list_changed_at,is_home,placed_by,placed_at) VALUES('c1','b2','l2',65536,'` + now + `',0,'ued','` + now + `')`,
	} {
		if _, err := e.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	g1 := call[cardextras.GroupItem](t, e, "customfieldgroup.create", cardextras.GroupCreateIn{BoardID: "b1", Name: "HomeGrp"})
	f1 := call[cardextras.FieldItem](t, e, "customfield.create", cardextras.FieldCreateIn{GroupID: g1.ID, Name: "HomeSecret", Type: "text", ShowOnFrontOfCard: true})
	call[cardextras.ValueItem](t, e, "customfieldvalue.set", cardextras.ValueSetIn{CardID: "c1", GroupID: g1.ID, FieldID: f1.ID, Content: "secret-home-val"})

	g2 := call[cardextras.GroupItem](t, e, "customfieldgroup.create", cardextras.GroupCreateIn{BoardID: "b2", Name: "B2Grp"})
	f2 := call[cardextras.FieldItem](t, e, "customfield.create", cardextras.FieldCreateIn{GroupID: g2.ID, Name: "B2Field", Type: "text", ShowOnFrontOfCard: true})
	call[cardextras.ValueItem](t, e, "customfieldvalue.set", cardextras.ValueSetIn{CardID: "c1", GroupID: g2.ID, FieldID: f2.ID, Content: "b2-val"})

	b2User := testutil.As(e, &ops.Principal{UserID: "u-b2only", Name: "B2Only", Role: "boardUser"})
	// CardBadges for u-b2only must scope to b2 (viewable context board) and NEVER leak home board b1's field.
	badges, err := cardextras.CardBadges(b2User, []string{"c1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(badges["c1"].Fields) != 1 || badges["c1"].Fields[0].Name != "B2Field" {
		t.Fatalf("CardBadges for b2-only user leaked hidden home field: %+v", badges["c1"].Fields)
	}

	// Unplace c1 from b2: CardBadgesOn(e, "b2", ["c1"]) must NOT return stale b2 board-wide fields.
	if _, err := e.DB.Exec(`DELETE FROM card_placements WHERE card_id='c1' AND board_id='b2'`); err != nil {
		t.Fatal(err)
	}
	staleBadges, err := cardextras.CardBadgesOn(e, "b2", []string{"c1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(staleBadges["c1"].Fields) != 0 {
		t.Fatalf("CardBadgesOn returned stale board-wide fields for unplaced card: %+v", staleBadges["c1"].Fields)
	}

	// Re-place c1 on b2 for assignee checks.
	if _, err := e.DB.Exec(`INSERT INTO card_placements(card_id,board_id,list_id,position,list_changed_at,is_home,placed_by,placed_at) VALUES('c1','b2','l2',65536,?,0,'ued',?)`, now, now); err != nil {
		t.Fatal(err)
	}
	tl := call[cardextras.TaskListItem](t, e, "tasklist.create", cardextras.TaskListCreateIn{CardID: "c1", Name: "Assign"})
	// Outsider (uout) has no access to any board of c1 -> rejected on create and update.
	wantErr(t, e, "task.create", cardextras.TaskCreateIn{TaskListID: tl.ID, Name: "bad", AssigneeUserID: ptr("uout")}, "validation")
	tk := call[cardextras.TaskItem](t, e, "task.create", cardextras.TaskCreateIn{TaskListID: tl.ID, Name: "ok"})
	wantErr(t, e, "task.update", cardextras.TaskUpdateIn{ID: tk.ID, AssigneeUserID: ptr("uout")}, "validation")

	// u-b2only cannot see b1; uview is ONLY on b1 -> u-b2only must not be able to assign uview (no hidden-board oracle).
	wantErr(t, b2User, "task.create", cardextras.TaskCreateIn{TaskListID: tl.ID, Name: "probe", AssigneeUserID: ptr("uview")}, "validation")
	// u-b2only CAN assign ued (shared member on b2).
	ok := call[cardextras.TaskItem](t, b2User, "task.create", cardextras.TaskCreateIn{TaskListID: tl.ID, Name: "valid", AssigneeUserID: ptr("ued")})
	if ok.AssigneeUserID == nil || *ok.AssigneeUserID != "ued" {
		t.Fatalf("expected valid assignee ued, got %+v", ok)
	}
}

// Rollback after cloneCardExtras succeeds (e.g. a later DuplicateHook fails) must remove copied attachment files on disk.
func TestCloneRollbackRemovesOrphanAttachmentFiles(t *testing.T) {
	e := fixture(t)
	imgBytes := pngBytes(80, 60)
	call[cardextras.AttachmentItem](t, e, "attachment.create", cardextras.AttachmentCreateIn{
		CardID: "c1",
		File:   &ops.File{Name: "rollback-check.png", ContentType: "image/png", Data: imgBytes},
	})

	dir, _ := e.Svc["dataDir"].(string)
	if dir == "" {
		t.Fatal("missing dataDir in test env")
	}
	attRoot := filepath.Join(dir, "files", "attachments")
	beforeEntries, err := os.ReadDir(attRoot)
	if err != nil {
		t.Fatalf("readdir before: %v", err)
	}
	if len(beforeEntries) != 1 {
		t.Fatalf("expected 1 attachment dir before duplicate, got %d", len(beforeEntries))
	}

	origHooks := append([]func(*ops.Env, *sql.Tx, string, string) error(nil), cards.DuplicateHooks...)
	t.Cleanup(func() { cards.DuplicateHooks = origHooks })
	cards.DuplicateHooks = append(cards.DuplicateHooks, func(_ *ops.Env, _ *sql.Tx, _, _ string) error {
		return errors.New("simulated later hook failure")
	})

	if _, err := ops.Call(e, "card.duplicate", &cards.DuplicateIn{ID: "c1"}); err == nil {
		t.Fatal("expected card.duplicate to fail when a later DuplicateHook errors")
	}

	afterEntries, err := os.ReadDir(attRoot)
	if err != nil {
		t.Fatalf("readdir after: %v", err)
	}
	if len(afterEntries) != len(beforeEntries) || afterEntries[0].Name() != beforeEntries[0].Name() {
		t.Fatalf("orphan attachment dirs left after clone rollback: before=%d after=%d", len(beforeEntries), len(afterEntries))
	}
}
