package authz_test

import (
	"testing"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/testutil"
)

func TestIsBoardMembersMatchesIsBoardMember(t *testing.T) {
	e := testutil.Env(t, nil)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.DB.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	now := "2026-01-01T00:00:00Z"
	for _, u := range []struct{ id, role string }{
		{"mgr", "boardUser"}, {"member", "boardUser"}, {"grp", "boardUser"}, {"outsider", "boardUser"}, {"admin", "admin"},
	} {
		exec(`INSERT INTO users(id,email,name,role,created_at) VALUES(?,?,?,?,?)`, u.id, u.id+"@x.io", u.id, u.role, now)
	}
	exec(`INSERT INTO projects(id,name,created_at) VALUES('p1','P1',?),('p2','P2',?)`, now, now)
	exec(`INSERT INTO project_managers(id,project_id,user_id,created_at) VALUES('pm1','p1','mgr',?)`, now)
	exec(`INSERT INTO boards(id,project_id,position,name,created_at) VALUES('b1','p1',1,'B1',?),('b2','p2',1,'B2',?),('bpub','p2',2,'BPub',?)`, now, now, now)
	exec(`UPDATE boards SET is_public=1 WHERE id='bpub'`)
	exec(`INSERT INTO user_groups(id,name,created_at) VALUES('g1','Team',?)`, now)
	exec(`INSERT INTO user_group_members(group_id,user_id) VALUES('g1','grp')`)
	exec(`INSERT INTO board_memberships(id,board_id,user_id,group_id,role,created_at) VALUES('m1','b2','member',NULL,'viewer',?),('m2','b2',NULL,'g1','editor',?)`, now, now)

	boardIDs := []string{"b1", "b2", "bpub", "missing"}
	if len(authz.IsBoardMembers(e, boardIDs)) != 0 {
		t.Fatal("nil user must not be a member of any board")
	}
	for _, u := range []struct{ id, role string }{
		{"mgr", "boardUser"}, {"member", "boardUser"}, {"grp", "boardUser"}, {"outsider", "boardUser"}, {"admin", "admin"},
	} {
		ue := testutil.As(e, &ops.Principal{UserID: u.id, Role: u.role})
		got := authz.IsBoardMembers(ue, boardIDs)
		for _, bid := range boardIDs {
			want := authz.IsBoardMember(ue, bid)
			if got[bid] != want {
				t.Fatalf("user %s board %s: IsBoardMembers=%v, IsBoardMember=%v", u.id, bid, got[bid], want)
			}
		}
	}
}
