package boards_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/domain/cardextras"
	"github.com/crueber/weave/internal/domain/cards"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/testutil"
	"github.com/crueber/weave/internal/web"
)

func TestBoardMoveBetweenProjectsAndAuthz(t *testing.T) {
	e := fixture(t)
	// Add a third project managed only by editor, and a fourth secret project managed by nobody.
	mustExec(t, e, `INSERT INTO projects(id,name,board_creation,created_at) VALUES
		('p3','Ed Project','owners','2024-01-01T00:00:00Z'),
		('p4','Secret','owners','2024-01-01T00:00:00Z'),
		('p5','Open Members','members','2024-01-01T00:00:00Z')`)
	mustExec(t, e, `INSERT INTO project_managers(id,project_id,user_id,created_at) VALUES
		('pm-ed-p3','p3','u-ed','2024-01-01T00:00:00Z'),
		('pm-no-p4','p4','u-none','2024-01-01T00:00:00Z'),
		('pm-no-p5','p5','u-none','2024-01-01T00:00:00Z')`)
	// Make admin a member of a board in p5 (not a manager) so admin can create boards in p5 via board_creation='members'.
	b5 := call[boards.Board](t, testutil.As(e, nobody), "board.create", boards.BoardCreateIn{ProjectID: "p5", Name: "B5"})
	call[boards.Member](t, testutil.As(e, nobody), "board.member.add", boards.MemberAddIn{BoardID: b5.ID, UserID: admin.UserID, Role: "viewer"})

	b1 := call[boards.Board](t, e, "board.create", boards.BoardCreateIn{ProjectID: "p1", Name: "Alpha"})
	b2 := call[boards.Board](t, e, "board.create", boards.BoardCreateIn{ProjectID: "p2", Name: "Existing"})
	// Add editor and viewer to b1.
	call[boards.Member](t, e, "board.member.add", boards.MemberAddIn{BoardID: b1.ID, UserID: editor.UserID, Role: "editor"})
	call[boards.Member](t, e, "board.member.add", boards.MemberAddIn{BoardID: b1.ID, UserID: viewer.UserID, Role: "viewer"})

	// Outsider / editor / viewer cannot move b1 or list move targets.
	mustFail(t, testutil.As(e, nobody), "board.move", boards.BoardMoveIn{ID: b1.ID, ProjectID: "p4"}, "not_found")
	mustFail(t, testutil.As(e, nobody), "board.move.targets", boards.MoveTargetsIn{ID: b1.ID}, "not_found")
	mustFail(t, testutil.As(e, editor), "board.move", boards.BoardMoveIn{ID: b1.ID, ProjectID: "p3"}, "forbidden")
	mustFail(t, testutil.As(e, editor), "board.move.targets", boards.MoveTargetsIn{ID: b1.ID}, "forbidden")
	mustFail(t, testutil.As(e, viewer), "board.move", boards.BoardMoveIn{ID: b1.ID, ProjectID: "p2"}, "forbidden")

	// Moving to the same project without reorder args is a validation error.
	mustFail(t, e, "board.move", boards.BoardMoveIn{ID: b1.ID, ProjectID: "p1"}, "validation")
	// Moving to an unseen project is not_found (does not leak existence).
	mustFail(t, e, "board.move", boards.BoardMoveIn{ID: b1.ID, ProjectID: "p4"}, "not_found")
	// Moving to a visible project where caller cannot create boards (owners policy, non-manager) is forbidden.
	b3 := call[boards.Board](t, testutil.As(e, editor), "board.create", boards.BoardCreateIn{ProjectID: "p3", Name: "B3"})
	call[boards.Member](t, testutil.As(e, editor), "board.member.add", boards.MemberAddIn{BoardID: b3.ID, UserID: admin.UserID, Role: "viewer"})
	mustFail(t, e, "board.move", boards.BoardMoveIn{ID: b1.ID, ProjectID: "p3"}, "forbidden")

	// PM of p1 and p2 moves b1 -> p2; appended after b2.
	moved := call[boards.Board](t, e, "board.move", boards.BoardMoveIn{ID: b1.ID, ProjectID: "p2"})
	if moved.ProjectID != "p2" {
		t.Fatalf("projectId = %q, want p2", moved.ProjectID)
	}
	if moved.Position <= b2.Position {
		t.Fatalf("position = %v, want > %v", moved.Position, b2.Position)
	}
	// Board memberships travel with the board.
	if authz.BoardLevel(testutil.As(e, editor), b1.ID) != authz.Edit {
		t.Fatalf("editor lost Edit after move")
	}

	// Board owner (not PM of p2) can move their board to p3 (which they manage), while same-project reorder stays PM-only.
	mustExec(t, e, `UPDATE board_memberships SET role='owner' WHERE board_id=? AND user_id=?`, b1.ID, editor.UserID)
	mustFail(t, testutil.As(e, editor), "board.move", boards.BoardMoveIn{ID: b1.ID, BeforeID: b2.ID}, "forbidden")
	moved2 := call[boards.Board](t, testutil.As(e, editor), "board.move", boards.BoardMoveIn{ID: b1.ID, ProjectID: "p3"})
	if moved2.ProjectID != "p3" {
		t.Fatalf("owner move projectId = %q, want p3", moved2.ProjectID)
	}

	// Moving to a members-policy project (p5) where mover is NOT a PM promotes mover to direct owner so they don't lose Manage.
	bOwn := call[boards.Board](t, e, "board.create", boards.BoardCreateIn{ProjectID: "p1", Name: "SelfKeep"})
	// Admin has editor membership on bOwn (from insertBoard since admin manages p1); moving to p5 must promote to owner.
	moved3 := call[boards.Board](t, e, "board.move", boards.BoardMoveIn{ID: bOwn.ID, ProjectID: "p5"})
	if moved3.ProjectID != "p5" {
		t.Fatalf("p5 move projectId = %q, want p5", moved3.ProjectID)
	}
	if authz.BoardLevel(e, bOwn.ID) != authz.Manage {
		t.Fatalf("mover lost Manage after moving to members-policy project p5: level=%v", authz.BoardLevel(e, bOwn.ID))
	}
	// p5's PM (nobody) automatically gains Manage on the moved board.
	if authz.BoardLevel(testutil.As(e, nobody), bOwn.ID) != authz.Manage {
		t.Fatalf("destination project manager did not gain Manage on moved board")
	}
}

func TestBoardMoveTargetsSearchAndNesting(t *testing.T) {
	e := fixture(t)
	// Hierarchy: secretParent -> midParent -> childProj (admin manages midParent and childProj, NOT secretParent).
	// Also publicProj (is_public=1) and wildcardProj ("100%_Match") and a hidden project.
	mustExec(t, e, `INSERT INTO projects(id,name,parent_id,is_public,is_hidden,created_at) VALUES
		('p-sec','SecretParent',NULL,0,0,'2024-01-01T00:00:00Z'),
		('p-mid','MidParent','p-sec',0,0,'2024-01-01T00:00:00Z'),
		('p-ch','ChildAlpha','p-mid',0,0,'2024-01-01T00:00:00Z'),
		('p-pub','Alpha Public',NULL,1,0,'2024-01-01T00:00:00Z'),
		('p-wild','100%_Match',NULL,0,0,'2024-01-01T00:00:00Z'),
		('p-hid','Alpha Hidden',NULL,0,1,'2024-01-01T00:00:00Z'),
		('p-other','Alpha Unseen',NULL,0,0,'2024-01-01T00:00:00Z')`)
	mustExec(t, e, `INSERT INTO project_managers(id,project_id,user_id,created_at) VALUES
		('pm-sec','p-sec','u-none','2024-01-01T00:00:00Z'),
		('pm-mid','p-mid','u-admin','2024-01-01T00:00:00Z'),
		('pm-ch','p-ch','u-admin','2024-01-01T00:00:00Z'),
		('pm-pub','p-pub','u-admin','2024-01-01T00:00:00Z'),
		('pm-wild','p-wild','u-admin','2024-01-01T00:00:00Z'),
		('pm-hid','p-hid','u-admin','2024-01-01T00:00:00Z'),
		('pm-other','p-other','u-none','2024-01-01T00:00:00Z')`)

	b := call[boards.Board](t, e, "board.create", boards.BoardCreateIn{ProjectID: "p1", Name: "Mover"})

	// Empty query excludes current project (p1) and unseen projects (p-sec, p-other), puts non-hidden before hidden.
	all := call[boards.MoveTargetsOut](t, e, "board.move.targets", boards.MoveTargetsIn{ID: b.ID})
	ids := map[string]boards.MoveTarget{}
	for _, it := range all.Items {
		ids[it.ID] = it
	}
	if _, ok := ids["p1"]; ok {
		t.Fatal("current project must not appear in move targets")
	}
	if _, ok := ids["p-sec"]; ok {
		t.Fatal("unseen project p-sec leaked into move targets")
	}
	if _, ok := ids["p-other"]; ok {
		t.Fatal("unseen project p-other leaked into move targets")
	}
	// Nested child shows ancestor container SecretParent / MidParent; SecretParent itself stays excluded as a move target.
	ch, ok := ids["p-ch"]
	if !ok {
		t.Fatalf("missing nested child p-ch in %+v", all.Items)
	}
	if ch.Path != "SecretParent / MidParent" {
		t.Fatalf("nested path = %q, want %q", ch.Path, "SecretParent / MidParent")
	}
	if !ids["p-pub"].IsPublic {
		t.Fatalf("expected p-pub IsPublic=true: %+v", ids["p-pub"])
	}

	// Prefix match sorts ahead of substring match ("Alpha Public" before "ChildAlpha"), and hidden last.
	qAlpha := call[boards.MoveTargetsOut](t, e, "board.move.targets", boards.MoveTargetsIn{ID: b.ID, Q: "Alpha"})
	if len(qAlpha.Items) != 3 || qAlpha.Items[0].ID != "p-pub" || qAlpha.Items[1].ID != "p-ch" || qAlpha.Items[2].ID != "p-hid" {
		t.Fatalf("Alpha search order = %+v", qAlpha.Items)
	}

	// LIKE wildcards are escaped.
	qWild := call[boards.MoveTargetsOut](t, e, "board.move.targets", boards.MoveTargetsIn{ID: b.ID, Q: "%_"})
	if len(qWild.Items) != 1 || qWild.Items[0].ID != "p-wild" {
		t.Fatalf("wildcard search = %+v, want only p-wild", qWild.Items)
	}

	// Limit is respected.
	qLim := call[boards.MoveTargetsOut](t, e, "board.move.targets", boards.MoveTargetsIn{ID: b.ID, Limit: 2})
	if len(qLim.Items) != 2 {
		t.Fatalf("limit=2 returned %d items", len(qLim.Items))
	}
}

func TestBoardMovePreservesProjectLabelsBaseFieldsAndCardTemplates(t *testing.T) {
	e := fixture(t)
	// Enable project-wide labels on p1 and p2; give p1 two project labels (one in a group) and p2 one matching label.
	mustExec(t, e, `UPDATE projects SET use_project_labels=1 WHERE id IN ('p1','p2')`)
	mustExec(t, e, `INSERT INTO label_groups(id,project_id,name,single_select,position) VALUES('pg1','p1','Priority',1,1)`)
	mustExec(t, e, `INSERT INTO labels(id,project_id,group_id,name,color,position,created_at) VALUES
		('pl-bug','p1',NULL,'Bug','berry-red',1,'2024-01-01T00:00:00Z'),
		('pl-p0','p1','pg1','P0','orange',2,'2024-01-01T00:00:00Z'),
		('pl-bug-p2','p2',NULL,'Bug','berry-red',1,'2024-01-01T00:00:00Z')`)

	bMove := call[boards.Board](t, e, "board.create", boards.BoardCreateIn{ProjectID: "p1", Name: "Moving"})
	bStay := call[boards.Board](t, e, "board.create", boards.BoardCreateIn{ProjectID: "p1", Name: "Staying"})
	lMove := call[boards.List](t, e, "list.create", boards.ListCreateIn{BoardID: bMove.ID, Name: "Todo"})
	lStay := call[boards.List](t, e, "list.create", boards.ListCreateIn{BoardID: bStay.ID, Name: "Todo"})

	// Card only on bMove (has both Bug and P0).
	cOnly := call[cards.Card](t, e, "card.create", cards.CreateIn{ListID: lMove.ID, Name: "Only", LabelIDs: []string{"pl-bug", "pl-p0"}})
	// Card placed on BOTH bMove and bStay (has Bug): moving bMove must keep pl-bug for bStay AND give bMove's project label.
	cShared := call[cards.Card](t, e, "card.create", cards.CreateIn{ListID: lMove.ID, Name: "Shared", LabelIDs: []string{"pl-bug"}})
	call[cards.Card](t, e, "card.place", cards.PlaceIn{ID: cShared.ID, BoardID: bStay.ID, ListID: lStay.ID})

	// Card template on bMove (template_project_id = 'p1').
	cTpl := call[cards.Card](t, e, "card.template.save", cards.TemplateSaveIn{ID: cOnly.ID, Name: "Tpl"})

	// Base custom field group on p1 attached to bMove with a field value on cOnly.
	mustExec(t, e, `INSERT INTO base_custom_field_groups(id,project_id,name,created_at) VALUES('bg1','p1','Specs','2024-01-01T00:00:00Z')`)
	mustExec(t, e, `INSERT INTO custom_fields(id,base_group_id,name,type,position) VALUES('bf1','bg1','Owner','text',1)`)
	mustExec(t, e, `INSERT INTO custom_field_groups(id,board_id,base_group_id,name,repeatable,position,created_at) VALUES('cfg1',?,'bg1',NULL,0,1,'2024-01-01T00:00:00Z')`, bMove.ID)
	mustExec(t, e, `INSERT INTO custom_field_values(id,card_id,group_id,field_id,row_id,content) VALUES('cfv1',?,'cfg1','bf1','','Alice')`, cOnly.ID)

	// Move bMove from p1 to p2.
	call[boards.Board](t, e, "board.move", boards.BoardMoveIn{ID: bMove.ID, ProjectID: "p2"})

	// 1. Labels on cOnly: 'Bug' reused p2's project label 'pl-bug-p2'; 'P0' materialized as a board label on bMove (with group 'Priority').
	gotOnly := call[cards.Card](t, e, "card.get", cards.GetIn{ID: cOnly.ID, BoardID: bMove.ID})
	if len(gotOnly.LabelIDs) != 2 {
		t.Fatalf("cOnly labels after move = %v, want 2", gotOnly.LabelIDs)
	}
	hasP2Bug := false
	for _, lid := range gotOnly.LabelIDs {
		if lid == "pl-bug-p2" {
			hasP2Bug = true
		}
		if lid == "pl-bug" || lid == "pl-p0" {
			t.Fatalf("cOnly still references old p1 label %s", lid)
		}
	}
	if !hasP2Bug {
		t.Fatalf("expected cOnly to reuse p2's matching project label pl-bug-p2, got %v", gotOnly.LabelIDs)
	}
	if n := count(t, e, `SELECT COUNT(*) FROM label_groups WHERE board_id=? AND name='Priority' AND single_select=1`, bMove.ID); n != 1 {
		t.Fatalf("expected board-scoped Priority group on moved board, count=%d", n)
	}

	// 2. cShared keeps pl-bug on bStay (still in p1) AND gets pl-bug-p2 on bMove (now in p2).
	gotSharedStay := call[cards.Card](t, e, "card.get", cards.GetIn{ID: cShared.ID, BoardID: bStay.ID})
	if len(gotSharedStay.LabelIDs) != 1 || gotSharedStay.LabelIDs[0] != "pl-bug" {
		t.Fatalf("cShared on bStay labels = %v, want [pl-bug]", gotSharedStay.LabelIDs)
	}
	gotSharedMove := call[cards.Card](t, e, "card.get", cards.GetIn{ID: cShared.ID, BoardID: bMove.ID})
	if len(gotSharedMove.LabelIDs) != 1 || gotSharedMove.LabelIDs[0] != "pl-bug-p2" {
		t.Fatalf("cShared on bMove labels = %v, want [pl-bug-p2]", gotSharedMove.LabelIDs)
	}

	// 3. Card template moved to p2.
	var tplProj string
	_ = e.DB.QueryRow(`SELECT COALESCE(template_project_id,'') FROM cards WHERE id=?`, cTpl.ID).Scan(&tplProj)
	if tplProj != "p2" {
		t.Fatalf("card template project = %q, want p2", tplProj)
	}

	// 4. Base custom field group detached cleanly: deleting p1's base group does not lose the group name, field, or value!
	if n := count(t, e, `SELECT COUNT(*) FROM custom_field_groups WHERE id='cfg1' AND base_group_id IS NULL AND name='Specs'`); n != 1 {
		t.Fatalf("custom field group not detached with base name: count=%d", n)
	}
	mustExec(t, e, `DELETE FROM base_custom_field_groups WHERE id='bg1'`)
	groups := call[[]cardextras.GroupItem](t, e, "customfieldgroup.list", cardextras.GroupListIn{CardID: cOnly.ID, BoardID: bMove.ID})
	if len(groups) != 1 || groups[0].Name != "Specs" || len(groups[0].Fields) != 1 || groups[0].Fields[0].Name != "Owner" || len(groups[0].Rows) != 1 || groups[0].Rows[0].Values[groups[0].Fields[0].ID] != "Alice" {
		t.Fatalf("custom fields after deleting old base group = %+v", groups)
	}
}

func TestBoardSettingsMoveUIAndAutocomplete(t *testing.T) {
	e := fixture(t)
	mustExec(t, e, `UPDATE projects SET is_public=1 WHERE id='p2'`)
	b := call[boards.Board](t, e, "board.create", boards.BoardCreateIn{ProjectID: "p1", Name: "UI Board"})
	call[boards.Member](t, e, "board.member.add", boards.MemberAddIn{BoardID: b.ID, UserID: editor.UserID, Role: "editor"})

	mux := http.NewServeMux()
	web.Mount(mux, func(r *http.Request) *ops.Env { return e })

	// 1. Settings page shows Move board section + autocomplete combobox for manager.
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/boards/"+b.ID+"/settings?section=move", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `data-cap="board-move"`) || !strings.Contains(w.Body.String(), `data-proj-pick`) {
		t.Fatalf("settings page missing move section: %d", w.Code)
	}

	// 2. Editor does NOT see the Move board section.
	edMux := http.NewServeMux()
	web.Mount(edMux, func(r *http.Request) *ops.Env { return testutil.As(e, editor) })
	w = httptest.NewRecorder()
	edMux.ServeHTTP(w, httptest.NewRequest("GET", "/boards/"+b.ID+"/settings", nil))
	if w.Code != 200 || strings.Contains(w.Body.String(), `data-cap="board-move"`) {
		t.Fatalf("editor should not see move section: %d", w.Code)
	}

	// 3. Autocomplete endpoint returns matching option with Public badge, and empty state on miss.
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/ui/boards/"+b.ID+"/move-targets?q=Proj2", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `data-project="p2"`) || !strings.Contains(w.Body.String(), `data-public="1"`) {
		t.Fatalf("move-targets?q=Proj2 = %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/ui/boards/"+b.ID+"/move-targets?q=NoSuchProject", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "No matching projects") {
		t.Fatalf("move-targets miss = %d %s", w.Code, w.Body.String())
	}

	// 4. Posting empty projectId from settings returns 422 instead of reordering.
	w = post(mux, "/ui/boards/"+b.ID+"/move", url.Values{"_from": {"settings"}, "projectId": {""}}, true)
	if w.Code != 422 {
		t.Fatalf("empty projectId from settings: %d %s", w.Code, w.Body.String())
	}

	// 5. Posting destination projectId moves the board, redirects to ?section=move, and sends toastNext.
	w = post(mux, "/ui/boards/"+b.ID+"/move", url.Values{"_from": {"settings"}, "projectId": {"p2"}}, true)
	if w.Code != 200 || w.Header().Get("HX-Redirect") != "/boards/"+b.ID+"/settings?section=move" || !strings.Contains(w.Header().Get("HX-Trigger"), "Moved board to Proj2") {
		t.Fatalf("move UI response = %d headers=%v body=%s", w.Code, w.Header(), w.Body.String())
	}
	got := call[boards.BoardDetail](t, e, "board.get", boards.BoardGetIn{ID: b.ID})
	if got.Board.ProjectID != "p2" {
		t.Fatalf("board projectId = %q, want p2", got.Board.ProjectID)
	}

	// 6. Posting from project page drag-and-drop (_from=project) returns JSON ok and moves the board back to p1.
	w = post(mux, "/ui/boards/"+b.ID+"/move", url.Values{"_from": {"project"}, "projectId": {"p1"}}, true)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ok":true`) || !strings.Contains(w.Body.String(), `"projectName":"Proj"`) {
		t.Fatalf("project drag move response = %d %s", w.Code, w.Body.String())
	}
	got = call[boards.BoardDetail](t, e, "board.get", boards.BoardGetIn{ID: b.ID})
	if got.Board.ProjectID != "p1" {
		t.Fatalf("board projectId after project drop = %q, want p1", got.Board.ProjectID)
	}
}
