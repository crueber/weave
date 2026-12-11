package projects_test

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/config"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/domain/projects"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/testutil"
	"github.com/crueber/weave/internal/web"
)

// treeWorld: A (alice) > B (alice + bob) > C (bob). Every project has one board with one card; vera (boardUser) is a
// member of a board in A only (hidden child), vera2 only of a board in C (hidden middle), admin owns nothing.
type treeWorld struct {
	e                *ops.Env
	A, B, C          projects.Project
	alice, bob, vera *ops.Env
	vera2, admin     *ops.Env
	boardA, boardB   boards.Board
	boardC           boards.Board
}

func newTreeWorld(t *testing.T) *treeWorld {
	t.Helper()
	e := testutil.Env(t, nil)
	e.Svc["config"] = config.Config{DataDir: t.TempDir()}
	w := &treeWorld{e: e}
	pa := addUser(t, e, "alice", "boardUser")
	pb := addUser(t, e, "bob", "boardUser")
	pv := addUser(t, e, "vera", "boardUser")
	pv2 := addUser(t, e, "vera2", "boardUser")
	pad := addUser(t, e, "admin", "admin")
	w.alice, w.bob, w.vera, w.vera2, w.admin = testutil.As(e, pa), testutil.As(e, pb), testutil.As(e, pv), testutil.As(e, pv2), testutil.As(e, pad)
	w.A = call[projects.Project](t, w.alice, "project.create", projects.CreateIn{Name: "Alpha Parent"})
	w.B = call[projects.Project](t, w.alice, "project.create", projects.CreateIn{Name: "Bravo Secret Middle", ParentID: w.A.ID})
	call[projects.Manager](t, w.alice, "project.manager.add", projects.ManagerAddIn{ID: w.B.ID, UserID: "bob"})
	w.C = call[projects.Project](t, w.bob, "project.create", projects.CreateIn{Name: "Charlie Leaf", ParentID: w.B.ID})
	mk := func(env *ops.Env, p projects.Project, name string) boards.Board {
		b := call[boards.Board](t, env, "board.create", boards.BoardCreateIn{ProjectID: p.ID, Name: name})
		l := call[boards.List](t, env, "list.create", boards.ListCreateIn{BoardID: b.ID, Name: "Todo"})
		if _, err := e.DB.Exec(`INSERT INTO cards(id,board_id,list_id,position,name,list_changed_at,created_at) VALUES(?,?,?,1,?,?,?)`,
			db.NewID(), b.ID, l.ID, "Card on "+name, db.Now(), db.Now()); err != nil {
			t.Fatal(err)
		}
		return b
	}
	w.boardA = mk(w.alice, w.A, "BoardAlpha")
	w.boardB = mk(w.alice, w.B, "BoardBravoSecret")
	w.boardC = mk(w.bob, w.C, "BoardCharlie")
	call[boards.Member](t, w.alice, "board.member.add", boards.MemberAddIn{BoardID: w.boardA.ID, UserID: "vera", Role: "editor"})
	call[boards.Member](t, w.alice, "board.member.add", boards.MemberAddIn{BoardID: w.boardA.ID, UserID: "vera2", Role: "editor"})
	call[boards.Member](t, w.bob, "board.member.add", boards.MemberAddIn{BoardID: w.boardC.ID, UserID: "vera2", Role: "viewer"})
	return w
}

func (w *treeWorld) get(t *testing.T, env *ops.Env, path string) (int, string) {
	t.Helper()
	mux := http.NewServeMux()
	web.Mount(mux, func(r *http.Request) *ops.Env { c := *env; c.Req = r; c.Ctx = r.Context(); return &c })
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec.Code, rec.Body.String()
}

func jsonOf(t *testing.T, v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestProjectTreeCyclesAndDepth(t *testing.T) {
	w := newTreeWorld(t)
	move := func(env *ops.Env, id, parent string) error {
		_, err := ops.Typed[projects.Project](env, "project.move", projects.MoveIn{ID: id, ParentID: parent})
		return err
	}
	status := func(err error) int {
		if oe, ok := err.(*ops.Error); ok {
			return oe.Status
		}
		return 0
	}
	if s := status(move(w.alice, w.A.ID, w.A.ID)); s != 422 && s != 400 {
		t.Fatalf("self parent: %v", s)
	}
	if s := status(move(w.alice, w.A.ID, w.B.ID)); s != 409 {
		t.Fatalf("direct cycle: %d", s)
	}
	if s := status(move(w.bob, w.B.ID, w.C.ID)); s != 409 {
		t.Fatalf("indirect cycle: %d", s)
	}
	if s := status(move(w.alice, w.A.ID, w.C.ID)); s != 404 {
		t.Fatalf("alice cannot open C: not_found, got %d", s)
	}
	// depth: A > B > C is 3 levels, a 4th is refused (create and move)
	_, err := ops.Typed[projects.Project](w.bob, "project.create", projects.CreateIn{Name: "Too deep", ParentID: w.C.ID})
	if status(err) != 409 {
		t.Fatalf("create at depth 4: %v", err)
	}
	x := call[projects.Project](t, w.alice, "project.create", projects.CreateIn{Name: "X"})
	call[projects.Project](t, w.alice, "project.create", projects.CreateIn{Name: "Y", ParentID: x.ID})
	// X has height 2; under B (depth 2) it would reach depth 4
	if s := status(move(w.alice, x.ID, w.B.ID)); s != 409 {
		t.Fatalf("subtree height over the limit: %d", s)
	}
	// under A (depth 1) a height-2 subtree fits
	if err := move(w.alice, x.ID, w.A.ID); err != nil {
		t.Fatalf("fits: %v", err)
	}
	// the limit is tunable
	t.Setenv("WEAVE_MAX_PROJECT_DEPTH", "4")
	if _, err := ops.Typed[projects.Project](w.bob, "project.create", projects.CreateIn{Name: "Now fine", ParentID: w.C.ID}); err != nil {
		t.Fatalf("depth 4 with limit 4: %v", err)
	}
	t.Setenv("WEAVE_MAX_PROJECT_DEPTH", "0")
	if authz.MaxProjectDepth() != authz.HardMaxProjectDepth {
		t.Fatal("0 keeps the hard ceiling")
	}
	t.Setenv("WEAVE_MAX_PROJECT_DEPTH", "999")
	if authz.MaxProjectDepth() != authz.HardMaxProjectDepth {
		t.Fatal("capped at the ceiling")
	}
	t.Setenv("WEAVE_MAX_PROJECT_DEPTH", "")
	// permissions: moving needs Manage on both ends
	if s := status(move(w.bob, w.C.ID, w.A.ID)); s != 404 {
		t.Fatalf("bob cannot see A: want not_found, got %d", s)
	}
	if s := status(move(w.vera, w.A.ID, "")); s != 403 {
		t.Fatalf("vera views A but does not manage it: %d", s)
	}
	// to the top level needs only the project itself
	if err := move(w.bob, w.C.ID, ""); err != nil {
		t.Fatalf("bob moves C to the top level: %v", err)
	}
}

func TestProjectTreeConcurrentMovesNoCycle(t *testing.T) {
	w := newTreeWorld(t)
	p := call[projects.Project](t, w.alice, "project.create", projects.CreateIn{Name: "P"})
	q := call[projects.Project](t, w.alice, "project.create", projects.CreateIn{Name: "Q"})
	var wg sync.WaitGroup
	var okN int
	var mu sync.Mutex
	for _, pair := range [][2]string{{p.ID, q.ID}, {q.ID, p.ID}} {
		wg.Add(1)
		go func(id, parent string) {
			defer wg.Done()
			if _, err := ops.Typed[projects.Project](w.alice, "project.move", projects.MoveIn{ID: id, ParentID: parent}); err == nil {
				mu.Lock()
				okN++
				mu.Unlock()
			}
		}(pair[0], pair[1])
	}
	wg.Wait()
	if okN != 1 {
		t.Fatalf("exactly one of two opposite moves may succeed, got %d", okN)
	}
}

func TestProjectTreeDelete(t *testing.T) {
	w := newTreeWorld(t)
	// default: C moves up to B's parent (A); alice cannot manage C but manages B
	call[projects.DeleteOut](t, w.alice, "project.delete", projects.DeleteIn{ID: w.B.ID})
	c := call[projects.Project](t, w.bob, "project.get", projects.IDIn{ID: w.C.ID})
	if c.ParentID != w.A.ID { // bob sees A as a redacted container ancestor
		t.Fatalf("expected parent container %q for bob, got %q", w.A.ID, c.ParentID)
	}
	parentA := call[projects.Project](t, w.bob, "project.get", projects.IDIn{ID: w.A.ID})
	if !parentA.IsContainer || parentA.Description != "" || parentA.BoardCount != 0 || parentA.CanManage {
		t.Fatalf("expected redacted container for A, got %+v", parentA)
	}
	wantErr(t, w.bob, "project.favorite", projects.IDIn{ID: w.A.ID}, 404)
	if code, _ := w.get(t, w.bob, "/projects/"+w.A.ID+"/settings"); code != 404 {
		t.Fatalf("container settings must return 404, got %d", code)
	}
	var parent string
	_ = w.e.DB.QueryRow(`SELECT COALESCE(parent_id,'') FROM projects WHERE id=?`, w.C.ID).Scan(&parent)
	if parent != w.A.ID {
		t.Fatalf("C re-parented to the grandparent, got %q", parent)
	}
	// withChildren: only what the caller manages goes, and only while every step down is managed
	b2 := call[projects.Project](t, w.alice, "project.create", projects.CreateIn{Name: "B2", ParentID: w.A.ID})
	b2a := call[projects.Project](t, w.alice, "project.create", projects.CreateIn{Name: "B2a", ParentID: b2.ID})
	call[projects.DeleteOut](t, w.alice, "project.delete", projects.DeleteIn{ID: b2.ID, WithChildren: true})
	for _, id := range []string{b2.ID, b2a.ID} {
		wantErr(t, w.alice, "project.get", projects.IDIn{ID: id}, 404)
	}
	// a child alice does not manage survives a withChildren delete and moves up
	d := call[projects.Project](t, w.alice, "project.create", projects.CreateIn{Name: "D", ParentID: w.A.ID})
	call[projects.Manager](t, w.alice, "project.manager.add", projects.ManagerAddIn{ID: d.ID, UserID: "bob"})
	e1 := call[projects.Project](t, w.bob, "project.create", projects.CreateIn{Name: "E1", ParentID: d.ID})
	call[projects.DeleteOut](t, w.alice, "project.delete", projects.DeleteIn{ID: d.ID, WithChildren: true})
	_ = e1
	// alice is a manager of d only; e1 is bob's: alice cannot even see it, so it must be re-parented, not deleted
	var n int
	_ = w.e.DB.QueryRow(`SELECT COUNT(*) FROM projects WHERE id=? AND parent_id=?`, e1.ID, w.A.ID).Scan(&n)
	if n != 1 {
		t.Fatal("an unmanaged child must survive and move up")
	}
}

// The privacy rule: nothing of a project the viewer cannot open appears anywhere.
func TestProjectTreeHiddenChildLeaks(t *testing.T) {
	w := newTreeWorld(t)
	secrets := []string{"Bravo Secret Middle", "BoardBravoSecret", "Card on BoardBravoSecret", w.B.ID, w.boardB.ID}
	assertClean := func(label, s string, forbidden ...string) {
		t.Helper()
		for _, f := range forbidden {
			if strings.Contains(s, f) {
				t.Errorf("%s leaks %q:\n%s", label, f, s)
			}
		}
	}
	// vera: member of a board in A only. B and C are invisible.
	wantErr(t, w.vera, "project.get", projects.IDIn{ID: w.B.ID}, 404)
	wantErr(t, w.vera, "project.children", projects.ChildrenIn{ID: w.B.ID}, 404)
	kids := call[[]projects.Project](t, w.vera, "project.children", projects.ChildrenIn{ID: w.A.ID})
	if len(kids) != 0 {
		t.Fatalf("vera sees no sub-projects of A: %s", jsonOf(t, kids))
	}
	assertClean("vera project.get A", jsonOf(t, call[projects.Project](t, w.vera, "project.get", projects.IDIn{ID: w.A.ID})), secrets...)
	assertClean("vera project.list", jsonOf(t, call[[]projects.Project](t, w.vera, "project.list", projects.ListIn{Hidden: true})), append(secrets, w.C.ID, "Charlie Leaf")...)
	pulse := call[boards.ProjectPulse](t, w.vera, "project.stats", boards.ProjectStatsIn{ProjectID: w.A.ID})
	if pulse.Boards != 1 || pulse.Open != 1 || pulse.Projects != 0 || pulse.IncludesChildren {
		t.Fatalf("vera's pulse counts only A's board: %s", jsonOf(t, pulse))
	}
	_, page := w.get(t, w.vera, "/projects/"+w.A.ID)
	_, kidsFrag := w.get(t, w.vera, "/ui/projects/"+w.A.ID+"/children")
	_, home := w.get(t, w.vera, "/")
	for label, s := range map[string]string{"project page": page, "children fragment": kidsFrag, "home": home} {
		assertClean("vera "+label, s, append(secrets, "Charlie Leaf", w.C.ID)...)
	}
	if code, _ := w.get(t, w.vera, "/projects/"+w.B.ID); code != 404 {
		t.Fatalf("hidden child page: %d", code)
	}
	// alice (manages A and B, not C... she is a manager of B, which is not C's parent-manager rule): sees B, rolls it up
	// admin who owns neither sees neither
	wantErr(t, w.admin, "project.children", projects.ChildrenIn{ID: w.A.ID}, 404)
	wantErr(t, w.admin, "project.stats", boards.ProjectStatsIn{ProjectID: w.A.ID}, 404)
	if l := call[[]projects.Project](t, w.admin, "project.list", projects.ListIn{Hidden: true}); len(l) != 0 {
		t.Fatalf("admin owning neither lists nothing: %s", jsonOf(t, l))
	}
	_, adminHome := w.get(t, w.admin, "/")
	assertClean("admin home", adminHome, append(secrets, "Alpha Parent", "Charlie Leaf")...)

	// the manager of A sees B (alice manages it) and a roll-up of A + B (+ C only if alice could open C: she cannot)
	apulse := call[boards.ProjectPulse](t, w.alice, "project.stats", boards.ProjectStatsIn{ProjectID: w.A.ID})
	if apulse.Boards != 2 || apulse.Open != 2 || apulse.Projects != 2 || !apulse.IncludesChildren {
		t.Fatalf("alice rolls up A and B only: %s", jsonOf(t, apulse))
	}
	own := call[boards.ProjectPulse](t, w.alice, "project.stats", boards.ProjectStatsIn{ProjectID: w.A.ID, Own: true})
	if own.Boards != 1 || own.IncludesChildren {
		t.Fatalf("own=1: %s", jsonOf(t, own))
	}
	kidsA := call[[]projects.Project](t, w.alice, "project.children", projects.ChildrenIn{ID: w.A.ID})
	if len(kidsA) != 1 || kidsA[0].ID != w.B.ID {
		t.Fatalf("alice sees B only: %s", jsonOf(t, kidsA))
	}
	assertClean("alice children", jsonOf(t, kidsA), "Charlie Leaf", w.C.ID)
}

func TestProjectTreeHiddenMiddle(t *testing.T) {
	w := newTreeWorld(t)
	// vera2: member of a board in A and a board in C; B sits between them, so vera2 sees B only as a redacted container
	b := call[projects.Project](t, w.vera2, "project.get", projects.IDIn{ID: w.B.ID})
	if !b.IsContainer || b.Name != "Bravo Secret Middle" || b.Description != "" || b.BoardCount != 0 || b.CanManage || len(b.ManagerUserIDs) != 0 {
		t.Fatalf("expected redacted container for B, got %s", jsonOf(t, b))
	}
	wantErr(t, w.vera2, "project.favorite", projects.IDIn{ID: w.B.ID}, 404)
	if code, _ := w.get(t, w.vera2, "/projects/"+w.B.ID+"/settings"); code != 404 {
		t.Fatalf("container settings must be 404, got %d", code)
	}
	c := call[projects.Project](t, w.vera2, "project.get", projects.IDIn{ID: w.C.ID})
	if c.ParentID != w.B.ID {
		t.Fatalf("parent container id: want %q, got %q", w.B.ID, c.ParentID)
	}
	if len(c.Ancestors) != 2 || c.Ancestors[0].ID != w.A.ID || c.Ancestors[1].ID != w.B.ID {
		t.Fatalf("breadcrumb: [A, B], got %s", jsonOf(t, c.Ancestors))
	}
	// the grandchild rolls into A as counts only; B's own secret board and cards never leak
	pulse := call[boards.ProjectPulse](t, w.vera2, "project.stats", boards.ProjectStatsIn{ProjectID: w.A.ID})
	if pulse.Boards != 2 || pulse.Open != 2 || pulse.Projects != 2 {
		t.Fatalf("A + visible grandchild: %s", jsonOf(t, pulse))
	}
	if strings.Contains(jsonOf(t, pulse), "BoardBravoSecret") || strings.Contains(jsonOf(t, c), "BoardBravoSecret") {
		t.Fatalf("secret board in B leaked")
	}
	// A lists B as a container child, and TopOnly lists A at the top level
	kids := call[[]projects.Project](t, w.vera2, "project.children", projects.ChildrenIn{ID: w.A.ID})
	if len(kids) != 1 || kids[0].ID != w.B.ID || !kids[0].IsContainer || kids[0].BoardCount != 0 {
		t.Fatalf("expected redacted container child B under A: %s", jsonOf(t, kids))
	}
	top, err := projects.List(w.vera2, projects.ListOpts{TopOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(top) != 1 || top[0].ID != w.A.ID {
		t.Fatalf("only top-level A expected on home: %s", jsonOf(t, top))
	}
	for _, path := range []string{"/projects/" + w.C.ID, "/projects/" + w.B.ID, "/projects/" + w.A.ID, "/", "/boards/" + w.boardC.ID} {
		code, body := w.get(t, w.vera2, path)
		if code != 200 {
			t.Fatalf("%s: %d", path, code)
		}
		if strings.Contains(body, "BoardBravoSecret") || strings.Contains(body, w.boardB.ID) {
			t.Errorf("%s leaks B's own board", path)
		}
	}
	_, bpage := w.get(t, w.vera2, "/projects/"+w.B.ID)
	if strings.Contains(bpage, "projects-boards") && !strings.Contains(bpage, "projects-children") {
		t.Fatal("container page must not render own Boards section")
	}
	if strings.Contains(bpage, "Project settings") || strings.Contains(bpage, "Connect an agent") {
		t.Fatal("container page must not render settings or connect-agent buttons")
	}
	_, cpage := w.get(t, w.vera2, "/projects/"+w.C.ID)
	if !strings.Contains(cpage, "Alpha Parent") || !strings.Contains(cpage, "Bravo Secret Middle") {
		t.Fatal("visible and container ancestors appear in the breadcrumb")
	}
}

func TestProjectTreeListingRuleAndPage(t *testing.T) {
	w := newTreeWorld(t)
	top, _ := projects.List(w.alice, projects.ListOpts{TopOnly: true})
	if len(top) != 1 || top[0].ID != w.A.ID {
		t.Fatalf("home lists the top level only: %s", jsonOf(t, top))
	}
	flat, _ := projects.List(w.alice, projects.ListOpts{})
	if len(flat) != 2 { // alice manages A and B, never opens C
		t.Fatalf("flat list is complete for what alice can open: %d", len(flat))
	}
	_, page := w.get(t, w.alice, "/ui/projects/"+w.A.ID+"/children")
	if !strings.Contains(page, "Bravo Secret Middle") || !strings.Contains(page, "New sub-project") {
		t.Fatalf("manager sees the sub-project and the New button:\n%s", page)
	}
	_, spage := w.get(t, w.alice, "/projects/"+w.B.ID+"/settings")
	if !strings.Contains(spage, `data-cap="project-move"`) || !strings.Contains(spage, "Alpha Parent") {
		t.Fatal("settings shows Move and the parent")
	}
	_, mv := w.get(t, w.alice, "/ui/projects/"+w.B.ID+"/move")
	if strings.Contains(mv, "Charlie Leaf") {
		t.Fatal("alice cannot open C")
	}
}

func TestProjectTreePublicParentPrivateChild(t *testing.T) {
	w := newTreeWorld(t)
	yes := true
	p := call[projects.Project](t, w.alice, "project.setPublic", projects.SetPublicIn{ID: w.A.ID, IsPublic: &yes})
	token := p.PublicToken
	if token == "" {
		got, _ := projects.Get(w.alice, w.A.ID)
		token = got.PublicToken
	}
	code, body := w.get(t, testutil.As(w.e, nil), "/public/projects/"+token)
	if code != 200 {
		t.Fatalf("public page: %d", code)
	}
	for _, f := range []string{"Bravo Secret Middle", "BoardBravoSecret", w.B.ID, "Charlie Leaf"} {
		if strings.Contains(body, f) {
			t.Errorf("public parent leaks the private child %q", f)
		}
	}
	if !strings.Contains(body, "BoardAlpha") {
		t.Fatal("public page still lists its own board")
	}
}

type countingDriver struct {
	inner driver.Driver
	n     *atomic.Int64
}
type countingConn struct {
	driver.Conn
	n *atomic.Int64
}

func (d countingDriver) Open(name string) (driver.Conn, error) {
	c, err := d.inner.Open(name)
	return countingConn{c, d.n}, err
}
func (c countingConn) Prepare(q string) (driver.Stmt, error) { c.n.Add(1); return c.Conn.Prepare(q) }

var treeQueries atomic.Int64

func init() {
	raw, _ := sql.Open("sqlite", ":memory:")
	sql.Register("sqlite-counting-tree", countingDriver{raw.Driver(), &treeQueries})
	raw.Close()
}

// The roll-up must stay a constant number of queries however many sub-projects there are.
func TestProjectTreeRollupQueryCount(t *testing.T) {
	w := newTreeWorld(t)
	t.Setenv("WEAVE_MAX_PROJECT_DEPTH", "0")
	var file string
	var seq, name string
	if err := w.e.DB.QueryRow(`SELECT seq,name,file FROM pragma_database_list WHERE name='main'`).Scan(&seq, &name, &file); err != nil || file == "" {
		t.Fatalf("db file: %v %q", err, file)
	}
	cdb, err := sql.Open("sqlite-counting-tree", "file:"+file+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer cdb.Close()
	cdb.SetMaxOpenConns(1)
	ce := *w.alice
	ce.DB = &db.DB{DB: cdb}
	count := func() int64 {
		treeQueries.Store(0)
		if _, err := boards.ProjectStatsRolled(&ce, w.A.ID); err != nil {
			t.Fatal(err)
		}
		return treeQueries.Load()
	}
	before := count()
	for i := 0; i < 12; i++ {
		c := call[projects.Project](t, w.alice, "project.create", projects.CreateIn{Name: "More", ParentID: w.A.ID})
		call[boards.Board](t, w.alice, "board.create", boards.BoardCreateIn{ProjectID: c.ID, Name: "b"})
	}
	if after := count(); after != before {
		t.Fatalf("roll-up query count grew with the number of sub-projects: %d -> %d", before, after)
	}
}

// Realtime payloads go to everyone in the project room: they must never carry the actor's view of the parents.
func TestProjectTreeEventsCarryNoParents(t *testing.T) {
	w := newTreeWorld(t)
	ch, cancel := w.e.Hub.Subscribe(func(room string) bool { return strings.HasPrefix(room, "project:") })
	defer cancel()
	name := "Charlie renamed"
	call[projects.Project](t, w.alice, "project.update", projects.UpdateIn{ID: w.B.ID, Name: &name})
	call[projects.Project](t, w.bob, "project.update", projects.UpdateIn{ID: w.C.ID, Name: &name})
	call[projects.Project](t, w.bob, "project.move", projects.MoveIn{ID: w.C.ID, ParentID: ""})
	call[projects.Project](t, w.alice, "project.move", projects.MoveIn{ID: w.B.ID, ParentID: ""})
	n := 0
	for {
		select {
		case ev := <-ch:
			n++
			s := jsonOf(t, ev.Data)
			for _, f := range []string{w.A.ID, "Alpha Parent", "ancestors", "parentId"} {
				if strings.Contains(s, f) {
					t.Errorf("%s on %s carries %q: %s", ev.Name, ev.Room, f, s)
				}
			}
			continue
		default:
		}
		break
	}
	if n < 4 {
		t.Fatalf("expected the update and move events, got %d", n)
	}
}

// "New sub-project" is offered only where project.create would accept it: not at the depth limit.
func TestProjectTreeNoSubProjectAtDepthLimit(t *testing.T) {
	w := newTreeWorld(t)
	if !authz.Project(w.bob, w.B.ID).CanCreateSubProject {
		t.Fatal("depth 2 has room for a third level")
	}
	if authz.Project(w.bob, w.C.ID).CanCreateSubProject {
		t.Fatal("depth 3 (the default limit) is full")
	}
	_, frag := w.get(t, w.bob, "/ui/projects/"+w.C.ID+"/children")
	if strings.Contains(frag, "New sub-project") {
		t.Fatal("the button must be hidden at the limit")
	}
}
