package notify

import (
	"context"
	"strings"
	"testing"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/testutil"
)

// PlannedForTest is one planned notification (user, type, data).
type PlannedForTest struct {
	UserID, Type, BoardID string
	Data                  map[string]any
}

// PlanForTest runs the notification planner for an event without writing anything.
func PlanForTest(e *ops.Env, ev ops.Event, actor string) []PlannedForTest {
	var out []PlannedForTest
	plans, _, _ := planNotifications(e, ev, actor)
	for _, p := range plans {
		out = append(out, PlannedForTest{p.UserID, p.Type, p.BoardID, p.Data})
	}
	return out
}

// DestinationHostsForTest exposes the hosts a shoutrrr URL can make the server connect to.
func DestinationHostsForTest(raw string) []string {
	var out []string
	targets, _ := destinationTargets(raw)
	for _, t := range targets {
		out = append(out, t.host)
	}
	return out
}

// CheckDestinationForTest exposes checkDestination for unit tests.
func CheckDestinationForTest(ctx context.Context, raw string) error {
	return checkDestination(ctx, raw)
}

// ResetWebhookPoolForTest shuts down any active pool and installs a fresh pool with the given
// worker count, ready queue capacity, and optional retry heap capacity (defaults to queueCap).
func ResetWebhookPoolForTest(workers, queueCap int, retryCap ...int) {
	rc := queueCap
	if len(retryCap) > 0 {
		rc = retryCap[0]
	}
	ShutdownWebhooks()
	poolPtrMu.Lock()
	defaultPool = newWebhookPool(workers, queueCap, rc)
	poolPtrMu.Unlock()
}

func TestExportRedactsPrivateLinkedTasks(t *testing.T) {
	root := testutil.Env(t, nil)
	now := db.Now()
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := root.DB.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	mustExec(`INSERT INTO users(id,email,name,role,created_at) VALUES('u-owner','owner@x.io','Owner','boardUser',?),('u-viewer','viewer@x.io','Viewer','boardUser',?)`, now, now)
	mustExec(`INSERT INTO projects(id,name,created_at) VALUES('p1','Proj',?)`, now)
	mustExec(`INSERT INTO project_managers(id,project_id,user_id,created_at) VALUES('pm1','p1','u-owner',?)`, now)
	mustExec(`INSERT INTO boards(id,project_id,position,name,created_at) VALUES('bA','p1',1,'Board A',?),('bB','p1',2,'Private Board B',?)`, now, now)
	mustExec(`INSERT INTO lists(id,board_id,type,position,name,created_at) VALUES('lA','bA','active',1,'Todo',?),('lB','bB','active',1,'Secret',?)`, now, now)
	mustExec(`INSERT INTO board_memberships(id,board_id,user_id,role,created_at) VALUES('bm1','bA','u-viewer','viewer',?)`, now)

	mustExec(`INSERT INTO cards(id,board_id,list_id,position,name,list_changed_at,created_at) VALUES
		('cHost','bA','lA',1,'Host Card',?,?),
		('cVis','bA','lA',2,'Visible Board A Sibling',?,?),
		('cPriv','bB','lB',1,'PRIVATE_BOARD_B_RENAMED',?,?)`, now, now, now, now, now, now)
	mustExec(`INSERT INTO task_lists(id,card_id,position,name,created_at) VALUES('tl1','cHost',1,'Checklist',?)`, now)
	mustExec(`INSERT INTO tasks(id,task_list_id,linked_card_id,position,name,is_completed,created_at) VALUES
		('t1','tl1',NULL,1,'Plain task item',0,?),
		('t2','tl1','cVis',2,'Visible Board A Sibling',0,?),
		('t3','tl1','cPriv',3,'PRIVATE_BOARD_B_OLD_SNAPSHOT',0,?)`, now, now, now)

	viewer := testutil.As(root, &ops.Principal{UserID: "u-viewer", Role: "boardUser", Name: "Viewer"})
	owner := testutil.As(root, &ops.Principal{UserID: "u-owner", Role: "boardUser", Name: "Owner"})

	for _, tc := range []struct {
		name string
		op   string
		in   any
	}{
		{"export.board html", "export.board", ExportBoardIn{ID: "bA"}},
		{"export.board pdf-html", "export.board", ExportBoardIn{ID: "bA", Format: "pdf"}},
		{"export.card html", "export.card", ExportCardIn{ID: "cHost"}},
	} {
		st, err := ops.Typed[*ops.Stream](viewer, tc.op, tc.in)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		html := string(st.Data)
		for _, want := range []string{"Plain task item", "Visible Board A Sibling", "Linked card"} {
			if !strings.Contains(html, want) {
				t.Fatalf("%s missing %q", tc.name, want)
			}
		}
		for _, secret := range []string{"PRIVATE_BOARD_B_OLD_SNAPSHOT", "PRIVATE_BOARD_B_RENAMED"} {
			if strings.Contains(html, secret) {
				t.Fatalf("%s leaked private linked card title %q", tc.name, secret)
			}
		}
	}

	// Owner who has access to Board B still sees the linked task title.
	stOwner, err := ops.Typed[*ops.Stream](owner, "export.board", ExportBoardIn{ID: "bA"})
	if err != nil {
		t.Fatalf("owner export.board: %v", err)
	}
	if !strings.Contains(string(stOwner.Data), "PRIVATE_BOARD_B_OLD_SNAPSHOT") {
		t.Fatalf("authorized owner export unexpectedly redacted linked task title")
	}
}
