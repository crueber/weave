package cardextras_test

import (
	"testing"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/domain/cardextras"
	"github.com/crueber/weave/internal/domain/cards"
	"github.com/crueber/weave/internal/domain/projects"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/testutil"
)

func TestAncestorBaseCustomFieldGroupsAndInheritedLabels(t *testing.T) {
	e := testutil.Env(t, nil)
	now := db.Now()
	for _, u := range []struct{ id, name string }{{"uroot", "RootMgr"}, {"usub", "SubMgr"}} {
		if _, err := e.DB.Exec(`INSERT INTO users(id,email,name,role,created_at) VALUES(?,?,?,?,?)`, u.id, u.id+"@x.io", u.name, "boardUser", now); err != nil {
			t.Fatal(err)
		}
	}
	rootEnv := testutil.As(e, &ops.Principal{UserID: "uroot", Role: "boardUser", Name: "RootMgr"})
	subEnv := testutil.As(e, &ops.Principal{UserID: "usub", Role: "boardUser", Name: "SubMgr"})

	// Root -> Child -> Grandchild
	root := call[projects.Project](t, rootEnv, "project.create", projects.CreateIn{Name: "Root"})
	child := call[projects.Project](t, rootEnv, "project.create", projects.CreateIn{Name: "Child", ParentID: root.ID})
	call[projects.Manager](t, rootEnv, "project.manager.add", projects.ManagerAddIn{ID: child.ID, UserID: "usub"})
	grand := call[projects.Project](t, subEnv, "project.create", projects.CreateIn{Name: "Grandchild", ParentID: child.ID})
	other := call[projects.Project](t, subEnv, "project.create", projects.CreateIn{Name: "OtherTop"})

	// Root creates a base custom field group with one field.
	bg := call[projects.BaseGroup](t, rootEnv, "project.fieldgroup.create", projects.GroupCreateIn{ID: root.ID, Name: "Shared Specs"})
	bf := call[projects.BaseField](t, rootEnv, "project.field.create", projects.FieldCreateIn{ID: bg.ID, Name: "Env", Type: "text"})

	// Grandchild lists Root's base group as Inherited, and sub-project manager cannot mutate Root's base group.
	groups := call[[]projects.BaseGroup](t, subEnv, "project.fieldgroup.list", projects.IDIn{ID: grand.ID})
	if len(groups) != 1 || groups[0].ID != bg.ID || !groups[0].Inherited || groups[0].SourceProjectName != "Root" {
		t.Fatalf("grandchild base groups mismatch: %+v", groups)
	}
	if _, err := ops.Call(subEnv, "project.fieldgroup.update", &projects.GroupUpdateIn{ID: bg.ID, Name: "Hacked"}); err == nil {
		t.Fatal("sub-project manager must not modify ancestor base group")
	}

	// Board in Grandchild attaches Root's base group and stores card field values.
	bG := call[boards.Board](t, subEnv, "board.create", boards.BoardCreateIn{ProjectID: grand.ID, Name: "Grand Board"})
	lG := call[boards.List](t, subEnv, "list.create", boards.ListCreateIn{BoardID: bG.ID, Name: "Todo"})
	cG := call[cards.Card](t, subEnv, "card.create", cards.CreateIn{ListID: lG.ID, Name: "Card 1"})

	attached := call[cardextras.GroupItem](t, subEnv, "customfieldgroup.create", cardextras.GroupCreateIn{BoardID: bG.ID, BaseGroupID: bg.ID})
	if attached.BaseGroupID == nil || *attached.BaseGroupID != bg.ID {
		t.Fatalf("expected BaseGroupID=%s, got %+v", bg.ID, attached.BaseGroupID)
	}
	call[cardextras.ValueItem](t, subEnv, "customfieldvalue.set", cardextras.ValueSetIn{
		CardID:  cG.ID,
		GroupID: attached.ID,
		FieldID: bf.ID,
		Content: "prod",
	})

	// Moving Grandchild under OtherTop detaches and preserves fields/values.
	call[projects.Project](t, subEnv, "project.move", projects.MoveIn{ID: grand.ID, ParentID: other.ID})
	afterMove := call[cardextras.BoardFieldsOut](t, subEnv, "customfield.list", cardextras.BoardFieldsIn{BoardID: bG.ID})
	if len(afterMove.Groups) != 1 || afterMove.Groups[0].BaseGroupID != nil || len(afterMove.Groups[0].Fields) != 1 || afterMove.Groups[0].Fields[0].Name != "Env" {
		t.Fatalf("expected detached copy with preserved field after project.move, got %+v", afterMove.Groups)
	}
	cardGroups := call[[]cardextras.GroupItem](t, subEnv, "customfieldgroup.list", cardextras.GroupListIn{CardID: cG.ID, BoardID: bG.ID})
	if len(cardGroups) != 1 || len(cardGroups[0].Rows) == 0 || cardGroups[0].Rows[0].Values[afterMove.Groups[0].Fields[0].ID] != "prod" {
		t.Fatalf("expected custom field value 'prod' preserved after detach, got %+v", cardGroups)
	}

	// Verify use_project_labels inheritance on card label writes (sub-project toggle inherited, only own project labels allowed).
	yes := true
	call[projects.Project](t, rootEnv, "project.update", projects.UpdateIn{ID: root.ID, UseProjectLabels: &yes})
	lRoot := call[boards.Label](t, rootEnv, "label.project.create", boards.ProjectLabelCreateIn{ProjectID: root.ID, Name: "RootLbl", Color: "#1d6fa5"})
	bChild := call[boards.Board](t, subEnv, "board.create", boards.BoardCreateIn{ProjectID: child.ID, Name: "Child Board"})
	lChildCol := call[boards.List](t, subEnv, "list.create", boards.ListCreateIn{BoardID: bChild.ID, Name: "Todo"})
	cChild := call[cards.Card](t, subEnv, "card.create", cards.CreateIn{ListID: lChildCol.ID, Name: "Child Card"})
	lChild := call[boards.Label](t, subEnv, "label.project.create", boards.ProjectLabelCreateIn{ProjectID: child.ID, Name: "ChildLbl", Color: "#2b9a66"})

	if _, err := ops.Call(subEnv, "card.label.add", &cards.LabelIn{ID: cChild.ID, LabelID: lChild.ID}); err != nil {
		t.Fatalf("adding child project label via inherited UseProjectLabels failed: %v", err)
	}
	if _, err := ops.Call(subEnv, "card.label.add", &cards.LabelIn{ID: cChild.ID, LabelID: lRoot.ID}); err == nil {
		t.Fatal("sub-project card must not accept ancestor project label")
	}
}
