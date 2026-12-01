package projects_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/domain/projects"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/testutil"
	"github.com/crueber/weave/internal/web"
)

func TestHomeTemplateBoardsSection(t *testing.T) {
	e, _, owner, outsider := setup(t)
	editor := addUser(t, e, "editor1", "boardUser")

	p := call[projects.Project](t, e, "project.create", projects.CreateIn{Name: "Alpha Project"})
	normal := call[boards.Board](t, e, "board.create", boards.BoardCreateIn{ProjectID: p.ID, Name: "Active Sprint"})
	tpl := call[boards.Board](t, e, "board.create", boards.BoardCreateIn{ProjectID: p.ID, Name: "Release Checklist"})
	col := call[boards.List](t, e, "list.create", boards.ListCreateIn{BoardID: tpl.ID, Name: "Prep"})
	_ = call[boards.List](t, e, "list.create", boards.ListCreateIn{BoardID: tpl.ID, Name: "Ship"})
	if _, err := e.DB.Exec(`INSERT INTO cards(id,board_id,list_id,position,name,list_changed_at,created_at) VALUES(?,?,?,1,'Sample task',?,?)`,
		db.NewID(), tpl.ID, col.ID, db.Now(), db.Now()); err != nil {
		t.Fatal(err)
	}
	// Add editor as non-manager board member; set a validated board color; publish as public template AND mark board public
	// to prove outsiders still never see it in their "/" Template boards section.
	call[boards.Member](t, e, "board.member.add", boards.MemberAddIn{BoardID: tpl.ID, UserID: editor.UserID, Role: "editor"})
	colVal := "#2563eb"
	call[boards.Board](t, e, "board.update", boards.BoardUpdateIn{ID: tpl.ID, Color: &colVal})
	call[boards.Board](t, e, "board.setPublic", boards.BoardPublicIn{ID: tpl.ID, IsPublic: true})
	call[boards.Board](t, e, "board.template.publish", boards.TemplatePublishIn{ID: tpl.ID, IsTemplate: true, Visibility: "public"})

	// A second hidden project with a private template board.
	pHid := call[projects.Project](t, e, "project.create", projects.CreateIn{Name: "Secret Vault"})
	hid := true
	call[projects.Project](t, e, "project.update", projects.UpdateIn{ID: pHid.ID, IsHidden: &hid})
	tplHid := call[boards.Board](t, e, "board.create", boards.BoardCreateIn{ProjectID: pHid.ID, Name: "Vault Template"})
	call[boards.Board](t, e, "board.template.publish", boards.TemplatePublishIn{ID: tplHid.ID, IsTemplate: true, Visibility: "private"})

	req := func(u *ops.Principal, method, path string, form url.Values) *httptest.ResponseRecorder {
		mux := http.NewServeMux()
		web.Mount(mux, func(r *http.Request) *ops.Env { c := *testutil.As(e, u); c.Req = r; c.Ctx = r.Context(); return &c })
		var r *http.Request
		if form != nil {
			r = httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}

	// 1. Owner sees Template boards section with Release Checklist (and NOT Active Sprint or Vault Template when hidden=false).
	w := req(owner, "GET", "/", nil)
	if w.Code != 200 {
		t.Fatalf("GET / -> %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{
		"Template boards",
		`href="/boards/` + tpl.ID + `"`,
		"Release Checklist",
		"Everyone",
		"Alpha Project &middot; 2 columns &middot; 1 card",
		"--board-color:#2563eb",
		`href="/boards/` + tpl.ID + `/settings?section=templates"`,
		`data-cap="home-template-unpublish"`,
		"Return to normal",
		"1 board", // Alpha Project only counts Active Sprint (normal)
	} {
		if !strings.Contains(body, want) {
			t.Errorf("owner GET / missing %q in:\n%s", want, body)
		}
	}
	if strings.Contains(body, normal.Name) {
		t.Errorf("non-template board %q must not appear in Template boards", normal.Name)
	}
	if strings.Contains(body, "Vault Template") {
		t.Errorf("template in hidden project should be hidden by default")
	}

	// 2. Opening the template board itself displays the Template pill in the topbar breadcrumb.
	bw := req(owner, "GET", "/boards/"+tpl.ID, nil)
	if bw.Code != 200 || !strings.Contains(bw.Body.String(), `class="crumb-tpl"`) {
		t.Fatalf("GET /boards/<tpl> missing crumb-tpl badge (code %d)", bw.Code)
	}

	// 3. Show hidden=true reveals Vault Template (dimmed is-hidden, Only me).
	hw := req(owner, "GET", "/ui/projects/list?hidden=true", nil)
	if hw.Code != 200 {
		t.Fatalf("GET /ui/projects/list?hidden=true -> %d", hw.Code)
	}
	for _, want := range []string{"Vault Template", "Only me", "hidden project"} {
		if !strings.Contains(hw.Body.String(), want) {
			t.Errorf("hidden=true missing %q", want)
		}
	}

	// 4. Search matches template board name even when no project matches (and does not show empty state).
	sw := req(owner, "GET", "/ui/projects/list?search=Checklist", nil)
	if sw.Code != 200 {
		t.Fatalf("search -> %d", sw.Code)
	}
	if !strings.Contains(sw.Body.String(), "Release Checklist") || strings.Contains(sw.Body.String(), "Nothing matches that") {
		t.Errorf("search by template board name failed:\n%s", sw.Body.String())
	}

	// 5. Grid view still renders Template boards as a dedicated section.
	gw := req(owner, "GET", "/ui/projects/list?view=gridProjects", nil)
	if gw.Code != 200 || !strings.Contains(gw.Body.String(), "Template boards") || !strings.Contains(gw.Body.String(), "Release Checklist") {
		t.Errorf("grid view missing Template boards section")
	}

	// 6. Editor (board member, not manager) sees the template board link so they can edit it,
	//    but does NOT see manager actions and cannot unpublish.
	ew := req(editor, "GET", "/", nil)
	if ew.Code != 200 {
		t.Fatalf("editor GET / -> %d", ew.Code)
	}
	ebody := ew.Body.String()
	if !strings.Contains(ebody, "Release Checklist") || !strings.Contains(ebody, `href="/boards/`+tpl.ID+`"`) {
		t.Errorf("editor should see template board tile:\n%s", ebody)
	}
	if strings.Contains(ebody, "home-template-unpublish") || strings.Contains(ebody, "Return to normal") {
		t.Errorf("editor must not see unpublish button")
	}
	efw := req(editor, "POST", "/ui/projects/templates/"+tpl.ID+"/unpublish", url.Values{})
	if efw.Code != http.StatusForbidden {
		t.Fatalf("editor POST unpublish -> %d (want 403)", efw.Code)
	}

	// 7. Outsider sees NOTHING in Template boards (even though tpl is both template_visibility=public and is_public=1)
	//    and gets 404 on unpublish.
	ow := req(outsider, "GET", "/", nil)
	if ow.Code != 200 {
		t.Fatalf("outsider GET / -> %d", ow.Code)
	}
	if strings.Contains(ow.Body.String(), "Release Checklist") || strings.Contains(ow.Body.String(), "Template boards") {
		t.Errorf("outsider must not see another user's template board on /:\n%s", ow.Body.String())
	}
	ofw := req(outsider, "POST", "/ui/projects/templates/"+tpl.ID+"/unpublish", url.Values{})
	if ofw.Code != http.StatusForbidden {
		t.Fatalf("outsider POST unpublish on public-link board -> %d (want 403)", ofw.Code)
	}
	ofwHid := req(outsider, "POST", "/ui/projects/templates/"+tplHid.ID+"/unpublish", url.Values{})
	if ofwHid.Code != http.StatusNotFound {
		t.Fatalf("outsider POST unpublish on private board -> %d (want 404)", ofwHid.Code)
	}

	// 8. Owner unpublishes via POST /ui/projects/templates/{id}/unpublish: board returns to normal,
	//    Template boards section disappears, project board count becomes 2, and toast header is set.
	uw := req(owner, "POST", "/ui/projects/templates/"+tpl.ID+"/unpublish", url.Values{"view": {"groupedProjects"}})
	if uw.Code != 200 {
		t.Fatalf("owner unpublish -> %d: %s", uw.Code, uw.Body.String())
	}
	ubody := uw.Body.String()
	if strings.Contains(ubody, "Release Checklist") || strings.Contains(ubody, "Template boards") {
		t.Errorf("unpublished board still shown in Template boards:\n%s", ubody)
	}
	if !strings.Contains(ubody, "2 boards") {
		t.Errorf("Alpha Project board count did not update to 2 boards:\n%s", ubody)
	}
	if !strings.Contains(uw.Header().Get("HX-Trigger"), "Returned") {
		t.Errorf("expected toast HX-Trigger, got %q", uw.Header().Get("HX-Trigger"))
	}
	bAfter, err := boards.GetBoard(e.Ctx, e.DB, tpl.ID)
	if err != nil || bAfter.IsTemplate {
		t.Fatalf("expected IsTemplate=false after unpublish, got %+v err=%v", bAfter, err)
	}
}
