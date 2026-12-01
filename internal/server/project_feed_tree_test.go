package server

import (
	"context"
	"strings"
	"testing"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/ops"
)

// The project page activity feed bubbles up from sub-projects, but only from sub-projects (and boards) the viewer
// can open: a hidden child or hidden middle project contributes no board id and no name.
func TestProjectFeedRollupHidesUnopenableSubProjects(t *testing.T) {
	d := openFeedTestDB(t)
	now := db.Now()
	exec := func(q string, a ...any) {
		t.Helper()
		if _, err := d.Exec(q, a...); err != nil {
			t.Fatal(err)
		}
	}
	for _, u := range []string{"vera", "vera2", "alice"} {
		exec(`INSERT INTO users(id,email,name,role,created_at) VALUES(?,?,?,?,?)`, u, u+"@x.io", u, "boardUser", now)
	}
	exec(`INSERT INTO projects(id,name,created_at) VALUES('A','Parent',?)`, now)
	exec(`INSERT INTO projects(id,name,parent_id,created_at) VALUES('B','Hidden middle','A',?)`, now)
	exec(`INSERT INTO projects(id,name,parent_id,created_at) VALUES('C','Visible grandchild','B',?)`, now)
	exec(`INSERT INTO project_managers(id,project_id,user_id,created_at) VALUES('m1','A','alice',?)`, now)
	exec(`INSERT INTO boards(id,project_id,position,name,created_at) VALUES('bA','A',1,'Board A',?),('bB','B',1,'Secret B board',?),('bC','C',1,'Board C',?)`, now, now, now)
	exec(`INSERT INTO board_memberships(id,board_id,user_id,role,created_at) VALUES('x1','bA','vera','viewer',?),('x2','bA','vera2','viewer',?),('x3','bC','vera2','viewer',?)`, now, now, now)

	s := &Server{DB: d}
	env := func(u string) *ops.Env {
		return &ops.Env{DB: d, Ctx: context.Background(), User: &ops.Principal{UserID: u, Role: "boardUser"}}
	}
	// vera: only A's board; B and C contribute nothing
	ids, meta := s.projectBoards(env("vera"), "A", nil, true)
	if len(ids) != 1 || ids[0] != "bA" {
		t.Fatalf("vera: %v", ids)
	}
	for _, m := range meta {
		if strings.Contains(m.Name, "Secret") || strings.Contains(m.Name, "Hidden") {
			t.Fatalf("leaked a name: %q", m.Name)
		}
	}
	// vera2: A and the grandchild C under the hidden B; B's name and board never appear
	ids, meta = s.projectBoards(env("vera2"), "A", nil, true)
	if len(ids) != 2 {
		t.Fatalf("vera2: %v", ids)
	}
	if got := meta["bC"].Name; got != "Visible grandchild / Board C" {
		t.Fatalf("child boards are labelled with their project: %q", got)
	}
	for _, m := range meta {
		if strings.Contains(m.Name, "Secret") || strings.Contains(m.Name, "Hidden middle") {
			t.Fatalf("leaked a name: %q", m.Name)
		}
	}
	// no roll-up (the raw project= envelope stream for agents): the project's own boards only
	if ids, _ = s.projectBoards(env("vera2"), "A", nil, false); len(ids) != 1 || ids[0] != "bA" {
		t.Fatalf("no roll-up: %v", ids)
	}
	// alice manages A only: B and C are not hers to open
	ids, _ = s.projectBoards(env("alice"), "A", nil, true)
	if len(ids) != 1 || ids[0] != "bA" {
		t.Fatalf("alice: %v", ids)
	}
}
