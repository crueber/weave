package projects_test

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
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

func testPNG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestProjectInheritanceContainers(t *testing.T) {
	e := testutil.Env(t, nil)
	e.Svc["config"] = config.Config{DataDir: t.TempDir()}

	alice := testutil.As(e, addUser(t, e, "alice", "boardUser"))
	bob := testutil.As(e, addUser(t, e, "bob", "boardUser"))
	charlie := testutil.As(e, addUser(t, e, "charlie", "boardUser"))
	vera := testutil.As(e, addUser(t, e, "vera", "boardUser"))
	outsider := testutil.As(e, addUser(t, e, "outsider", "boardUser"))

	// Hierarchy: A (alice) -> B (bob) & B2 (alice, hidden sibling) ; B -> C (charlie)
	a := call[projects.Project](t, alice, "project.create", projects.CreateIn{Name: "Root Alpha", Description: "Secret Root Desc"})
	b := call[projects.Project](t, alice, "project.create", projects.CreateIn{Name: "Mid Bravo", Description: "Secret Mid Desc", ParentID: a.ID})
	b2 := call[projects.Project](t, alice, "project.create", projects.CreateIn{Name: "Sibling Hidden B2", ParentID: a.ID})
	call[projects.Manager](t, alice, "project.manager.add", projects.ManagerAddIn{ID: b.ID, UserID: "bob"})
	call[projects.DeleteOut](t, alice, "project.manager.remove", projects.ManagerRemoveIn{ID: b.ID, ManagerID: func() string {
		ms := call[[]projects.Manager](t, alice, "project.manager.list", projects.IDIn{ID: b.ID})
		for _, m := range ms {
			if m.UserID == "alice" {
				return m.ID
			}
		}
		return ""
	}()})

	c := call[projects.Project](t, bob, "project.create", projects.CreateIn{Name: "Leaf Charlie", ParentID: b.ID})
	call[projects.Manager](t, bob, "project.manager.add", projects.ManagerAddIn{ID: c.ID, UserID: "charlie"})

	bA := call[boards.Board](t, alice, "board.create", boards.BoardCreateIn{ProjectID: a.ID, Name: "BoardInAlpha"})
	bB := call[boards.Board](t, bob, "board.create", boards.BoardCreateIn{ProjectID: b.ID, Name: "BoardInBravo"})
	bC := call[boards.Board](t, charlie, "board.create", boards.BoardCreateIn{ProjectID: c.ID, Name: "BoardInCharlie"})
	call[boards.Member](t, charlie, "board.member.add", boards.MemberAddIn{BoardID: bC.ID, UserID: "vera", Role: "viewer"})

	// Alice manages A only -> never sees B or C (no downward inheritance).
	wantErr(t, alice, "project.get", projects.IDIn{ID: c.ID}, 404)
	wantErr(t, alice, "project.children", projects.ChildrenIn{ID: b.ID}, 404)
	// Alice manages B2 only (and A): children of A for Alice has only B2, never B.
	aliceKids := call[[]projects.Project](t, alice, "project.children", projects.ChildrenIn{ID: a.ID})
	if len(aliceKids) != 1 || aliceKids[0].ID != b2.ID {
		t.Fatalf("alice children of A: %+v", aliceKids)
	}

	// Outsider sees nothing.
	wantErr(t, outsider, "project.get", projects.IDIn{ID: a.ID}, 404)
	wantErr(t, outsider, "project.get", projects.IDIn{ID: b.ID}, 404)
	wantErr(t, outsider, "project.get", projects.IDIn{ID: c.ID}, 404)

	// Vera views bC in C: sees A and B ONLY as redacted containers.
	top, err := projects.List(vera, projects.ListOpts{TopOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(top) != 1 || top[0].ID != a.ID || !top[0].IsContainer || top[0].Description != "" || top[0].BoardCount != 0 || top[0].CanManage {
		t.Fatalf("vera TopOnly: got %+v", top)
	}
	// Searching for container name finds A container.
	searched, err := projects.List(vera, projects.ListOpts{Search: "Root Alpha"})
	if err != nil {
		t.Fatal(err)
	}
	if len(searched) != 1 || searched[0].ID != a.ID || !searched[0].IsContainer {
		t.Fatalf("vera search container: %+v", searched)
	}

	// Children drilldown A -> B -> C; sibling B2 stays completely invisible.
	kidsA := call[[]projects.Project](t, vera, "project.children", projects.ChildrenIn{ID: a.ID})
	if len(kidsA) != 1 || kidsA[0].ID != b.ID || !kidsA[0].IsContainer || kidsA[0].Description != "" || kidsA[0].BoardCount != 0 {
		t.Fatalf("vera children of A: %+v", kidsA)
	}
	kidsB := call[[]projects.Project](t, vera, "project.children", projects.ChildrenIn{ID: b.ID})
	if len(kidsB) != 1 || kidsB[0].ID != c.ID || kidsB[0].IsContainer {
		t.Fatalf("vera children of B: %+v", kidsB)
	}

	// Container ancestor A reveals no own description, settings, favorite, prompt, backgrounds, or own boards.
	ga := call[projects.Project](t, vera, "project.get", projects.IDIn{ID: a.ID})
	if !ga.IsContainer || ga.Description != "" || len(ga.ManagerUserIDs) != 0 || ga.BoardCount != 0 || ga.UseProjectLabels || ga.AgentPrompt != "" {
		t.Fatalf("redacted container leaked fields: %+v", ga)
	}
	wantErr(t, vera, "project.favorite", projects.IDIn{ID: a.ID}, 404)
	wantErr(t, vera, "project.update", projects.UpdateIn{ID: a.ID}, 404)
	wantErr(t, vera, "board.list", boards.BoardListIn{ProjectID: a.ID}, 404)
	wantErr(t, vera, "board.list", boards.BoardListIn{ProjectID: b.ID}, 404)
	wantErr(t, vera, "agent.prompt", boards.AgentPromptIn{Scope: "project", ID: a.ID}, 404)
	wantErr(t, vera, "project.background.list", projects.IDIn{ID: a.ID}, 404)

	w := &treeWorld{e: e}
	if code, _ := w.get(t, vera, "/projects/"+a.ID+"/settings"); code != 404 {
		t.Fatalf("container settings HTTP want 404, got %d", code)
	}
	code, pageA := w.get(t, vera, "/projects/"+a.ID)
	if code != 200 {
		t.Fatalf("container project page HTTP want 200, got %d", code)
	}
	for _, secret := range []string{"Secret Root Desc", "BoardInAlpha", bA.ID, "Sibling Hidden B2", b2.ID, "BoardInBravo", bB.ID} {
		if strings.Contains(pageA, secret) {
			t.Fatalf("container page A leaked %q", secret)
		}
	}
	if strings.Contains(pageA, "Project settings") || strings.Contains(pageA, "Connect an agent") {
		t.Fatalf("container page A showed restricted buttons")
	}

	// Rolled-up stats on container A include ONLY C's board/cards (never A or B's boards).
	_ = call[boards.List](t, charlie, "list.create", boards.ListCreateIn{BoardID: bC.ID, Name: "Todo"})
	pulse := call[boards.ProjectPulse](t, vera, "project.stats", boards.ProjectStatsIn{ProjectID: a.ID})
	if pulse.Boards != 1 || pulse.Projects != 1 {
		t.Fatalf("container pulse should reflect only C's board: %+v", pulse)
	}
}

func TestProjectInheritanceSettings(t *testing.T) {
	e := testutil.Env(t, nil)
	e.Svc["config"] = config.Config{DataDir: t.TempDir()}

	mgr := testutil.As(e, addUser(t, e, "mgr", "boardUser"))
	vera := testutil.As(e, addUser(t, e, "vera", "boardUser"))

	a := call[projects.Project](t, mgr, "project.create", projects.CreateIn{Name: "Root"})
	b := call[projects.Project](t, mgr, "project.create", projects.CreateIn{Name: "Mid", ParentID: a.ID})
	c := call[projects.Project](t, mgr, "project.create", projects.CreateIn{Name: "Leaf", ParentID: b.ID})

	// Configure settings on Root (A).
	yes := true
	bgType := "color"
	bgColor := "#1d6fa5"
	promptTxt := "Custom root prompt for {project_name}"
	call[projects.Project](t, mgr, "project.update", projects.UpdateIn{
		ID:                 a.ID,
		UseProjectLabels:   &yes,
		BackgroundType:     &bgType,
		BackgroundColor:    &bgColor,
		AgentPrompt:        &promptTxt,
	})

	// C inherits all three from Root by default.
	gc := call[projects.Project](t, mgr, "project.get", projects.IDIn{ID: c.ID})
	if !gc.UseProjectLabels || gc.UseProjectLabelsOverride || !gc.UseProjectLabelsInherited || gc.UseProjectLabelsSource != "Root" {
		t.Fatalf("C labels inheritance mismatch: %+v", gc)
	}
	if gc.BackgroundType != "color" || gc.BackgroundColor != "#1d6fa5" || gc.BackgroundOverride || !gc.BackgroundInherited || gc.BackgroundSource != "Root" {
		t.Fatalf("C background inheritance mismatch: %+v", gc)
	}
	if gc.AgentPrompt != promptTxt || gc.AgentPromptOverride || !gc.AgentPromptInherited || gc.AgentPromptSource != "Root" {
		t.Fatalf("C agentPrompt inheritance mismatch: %+v", gc)
	}

	// Verify effective agent.prompt op uses inherited text for C.
	ap := call[boards.AgentPromptOut](t, mgr, "agent.prompt", boards.AgentPromptIn{Scope: "project", ID: c.ID})
	if strings.TrimSpace(ap.Text) != `Custom root prompt for "Leaf"` {
		t.Fatalf("agent.prompt text = %q, want %q", ap.Text, `Custom root prompt for "Leaf"`)
	}

	// Verify effective use_project_labels propagates to C's boards (toggle only, NOT A's labels).
	bA := call[boards.Board](t, mgr, "board.create", boards.BoardCreateIn{ProjectID: a.ID, Name: "BoardA"})
	bC := call[boards.Board](t, mgr, "board.create", boards.BoardCreateIn{ProjectID: c.ID, Name: "BoardC"})
	lA := call[boards.Label](t, mgr, "label.project.create", boards.ProjectLabelCreateIn{ProjectID: a.ID, Name: "RootLbl", Color: "#1d6fa5"})
	lC := call[boards.Label](t, mgr, "label.project.create", boards.ProjectLabelCreateIn{ProjectID: c.ID, Name: "LeafLbl", Color: "#2b9a66"})
	call[boards.Member](t, mgr, "board.member.add", boards.MemberAddIn{BoardID: bC.ID, UserID: "vera", Role: "editor"})
	// Editor on bC cannot manage project-wide labels on C (inherited true), and bC sees ONLY LeafLbl (not RootLbl).
	if caps := authz.Board(vera, bC.ID); caps.CanEditLabels {
		t.Fatalf("editor caps with inherited UseProjectLabels=true should deny CanEditLabels: %+v", caps)
	}
	lblsC := call[[]boards.Label](t, mgr, "label.list", boards.LabelListIn{BoardID: bC.ID})
	if len(lblsC) != 1 || lblsC[0].ID != lC.ID {
		t.Fatalf("bC labels should contain only C's project label %s, got %+v (not %s)", lC.ID, lblsC, lA.ID)
	}
	lblsA := call[[]boards.Label](t, mgr, "label.list", boards.LabelListIn{BoardID: bA.ID})
	if len(lblsA) != 1 || lblsA[0].ID != lA.ID {
		t.Fatalf("bA labels mismatch: %+v", lblsA)
	}

	// Override explicitly on Mid (B), verify C now inherits from Mid instead of Root.
	no := false
	midCol := "#224466"
	midPrompt := "Mid prompt {project_name}"
	gb := call[projects.Project](t, mgr, "project.update", projects.UpdateIn{
		ID:               b.ID,
		UseProjectLabels: &no,
		BackgroundType:   &bgType,
		BackgroundColor:  &midCol,
		AgentPrompt:      &midPrompt,
	})
	if gb.UseProjectLabels || !gb.UseProjectLabelsOverride || gb.UseProjectLabelsInherited {
		t.Fatalf("B explicit override labels mismatch: %+v", gb)
	}
	gc = call[projects.Project](t, mgr, "project.get", projects.IDIn{ID: c.ID})
	if gc.UseProjectLabels || gc.UseProjectLabelsSource != "Mid" {
		t.Fatalf("C should inherit labels=false from Mid: %+v", gc)
	}
	if gc.BackgroundColor != "#224466" || gc.BackgroundSource != "Mid" {
		t.Fatalf("C should inherit background from Mid: %+v", gc)
	}
	if gc.AgentPrompt != midPrompt || gc.AgentPromptSource != "Mid" {
		t.Fatalf("C should inherit prompt from Mid: %+v", gc)
	}
	if caps := authz.Board(vera, bC.ID); !caps.CanEditLabels {
		t.Fatalf("editor caps after Mid overrides UseProjectLabels=false should allow CanEditLabels: %+v", caps)
	}

	// Reset B back to inherit; A's settings resume cleanly.
	call[projects.Project](t, mgr, "project.update", projects.UpdateIn{
		ID:                      b.ID,
		InheritUseProjectLabels: &yes,
		InheritBackground:       &yes,
		InheritAgentPrompt:      &yes,
	})
	gc = call[projects.Project](t, mgr, "project.get", projects.IDIn{ID: c.ID})
	if !gc.UseProjectLabels || gc.BackgroundColor != "#1d6fa5" || gc.AgentPrompt != promptTxt || gc.BackgroundSource != "Root" {
		t.Fatalf("C after reset on B: %+v", gc)
	}

	// Explicit "no background" override on B clears background for B and C until reset.
	noneType := ""
	call[projects.Project](t, mgr, "project.update", projects.UpdateIn{ID: b.ID, BackgroundType: &noneType})
	gc = call[projects.Project](t, mgr, "project.get", projects.IDIn{ID: c.ID})
	if gc.BackgroundType != "" || gc.BackgroundInherited {
		t.Fatalf("C when B overrides to empty background: %+v", gc)
	}
	call[projects.Project](t, mgr, "project.update", projects.UpdateIn{ID: b.ID, InheritBackground: &yes})

	// Background image uploaded on Root (A) is readable through Leaf (C) when active, and unused images on Root stay 404 from Leaf.
	pngBytes := testPNG(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	applyImg := true
	imgActive := call[projects.BackgroundImage](t, mgr, "project.background.upload", projects.BackgroundUploadIn{
		ID:    a.ID,
		File:  &ops.File{Name: "active.png", Data: pngBytes},
		Apply: applyImg,
	})
	imgUnused := call[projects.BackgroundImage](t, mgr, "project.background.upload", projects.BackgroundUploadIn{
		ID:    a.ID,
		File:  &ops.File{Name: "unused.png", Data: pngBytes},
		Apply: false,
	})
	st, err := ops.Typed[*ops.Stream](vera, "project.background.file", projects.BackgroundFileIn{ID: c.ID, ImageID: imgActive.ID, Variant: "original"})
	if err != nil {
		t.Fatalf("sub-project viewer downloading inherited active background failed: %v", err)
	}
	if st.Reader != nil {
		st.Reader.Close()
	}
	wantErr(t, vera, "project.background.file", projects.BackgroundFileIn{ID: c.ID, ImageID: imgUnused.ID, Variant: "original"}, 404)
	wantErr(t, vera, "project.background.file", projects.BackgroundFileIn{ID: a.ID, ImageID: imgActive.ID, Variant: "original"}, 404)
	_ = db.Now()
}

func TestProjectLabelIconCategoriesInheritanceAndUI(t *testing.T) {
	e := testutil.Env(t, nil)
	e.Svc["config"] = config.Config{DataDir: t.TempDir()}
	mgr := testutil.As(e, addUser(t, e, "mgr", "boardUser"))

	root := call[projects.Project](t, mgr, "project.create", projects.CreateIn{Name: "Root"})
	mid := call[projects.Project](t, mgr, "project.create", projects.CreateIn{Name: "Mid", ParentID: root.ID})
	leaf := call[projects.Project](t, mgr, "project.create", projects.CreateIn{Name: "Leaf", ParentID: mid.ID})

	// All 10 categories enabled by default.
	allCats := boards.AllLabelIconCategoryIDs()
	if !reflect.DeepEqual(root.LabelIconCategories, allCats) {
		t.Fatalf("default root categories = %v, want %v", root.LabelIconCategories, allCats)
	}
	if !reflect.DeepEqual(leaf.LabelIconCategories, allCats) || !leaf.LabelIconCategoriesInherited || leaf.LabelIconCategoriesSource != "Root" {
		t.Fatalf("default leaf inheritance mismatch: %+v", leaf)
	}

	// Narrow Root categories -> Mid & Leaf inherit automatically.
	subset := []string{"arrows", "builtin", "math"}
	call[projects.Project](t, mgr, "project.update", projects.UpdateIn{ID: root.ID, LabelIconCategories: &subset})
	gLeaf := call[projects.Project](t, mgr, "project.get", projects.IDIn{ID: leaf.ID})
	wantSubset := []string{"builtin", "arrows", "math"} // canonical order
	if !reflect.DeepEqual(gLeaf.LabelIconCategories, wantSubset) || gLeaf.LabelIconCategoriesOverride || !gLeaf.LabelIconCategoriesInherited || gLeaf.LabelIconCategoriesSource != "Root" {
		t.Fatalf("leaf after root update: %+v", gLeaf)
	}

	// Invalid category rejected.
	bad := []string{"builtin", "emojis"}
	wantErr(t, mgr, "project.update", projects.UpdateIn{ID: root.ID, LabelIconCategories: &bad}, 422)

	// Explicitly override Mid to empty slice (all disabled) -> Leaf inherits empty from Mid until Mid resets.
	empty := []string{}
	call[projects.Project](t, mgr, "project.update", projects.UpdateIn{ID: mid.ID, LabelIconCategories: &empty})
	gLeaf = call[projects.Project](t, mgr, "project.get", projects.IDIn{ID: leaf.ID})
	if len(gLeaf.LabelIconCategories) != 0 || gLeaf.LabelIconCategoriesSource != "Mid" {
		t.Fatalf("leaf should inherit empty override from Mid: %+v", gLeaf)
	}

	// HTTP UI test: GET ?section=icons & POST /ui/projects/{id} toggling + reset to inherit.
	mux := http.NewServeMux()
	web.Mount(mux, func(r *http.Request) *ops.Env { c := *mgr; c.Req = r; c.Ctx = r.Context(); return &c })

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/projects/"+mid.ID+"/settings?section=icons", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "set-icons") || !strings.Contains(rec.Body.String(), "Inherit from parent") {
		t.Fatalf("GET settings?section=icons failed (%d): missing expected controls", rec.Code)
	}

	// Post subset via UI checkboxes.
	form := url.Values{
		"_section":                    {"icons"},
		"_labelIconCategoriesPresent": {"1"},
		"labelIconCategories":         {"dice", "zodiac"},
	}
	req := httptest.NewRequest("POST", "/ui/projects/"+leaf.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("POST ui icons failed (%d): %s", rec.Code, rec.Body.String())
	}
	gLeaf = call[projects.Project](t, mgr, "project.get", projects.IDIn{ID: leaf.ID})
	if !reflect.DeepEqual(gLeaf.LabelIconCategories, []string{"dice", "zodiac"}) || !gLeaf.LabelIconCategoriesOverride {
		t.Fatalf("leaf after UI POST: %+v", gLeaf)
	}

	// Post empty UI checkboxes (all unchecked).
	formEmpty := url.Values{
		"_section":                    {"icons"},
		"_labelIconCategoriesPresent": {"1"},
	}
	req2 := httptest.NewRequest("POST", "/ui/projects/"+leaf.ID, strings.NewReader(formEmpty.Encode()))
	req2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req2.Header.Set("HX-Request", "true")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req2)
	if rec.Code != 200 {
		t.Fatalf("POST empty ui icons failed (%d): %s", rec.Code, rec.Body.String())
	}
	gLeaf = call[projects.Project](t, mgr, "project.get", projects.IDIn{ID: leaf.ID})
	if len(gLeaf.LabelIconCategories) != 0 || !gLeaf.LabelIconCategoriesOverride {
		t.Fatalf("leaf after empty UI POST should have empty override: %+v", gLeaf)
	}

	// Reset Mid & Leaf back to inherit -> restores Root's subset!
	yes := true
	call[projects.Project](t, mgr, "project.update", projects.UpdateIn{ID: mid.ID, InheritLabelIconCategories: &yes})
	call[projects.Project](t, mgr, "project.update", projects.UpdateIn{ID: leaf.ID, InheritLabelIconCategories: &yes})
	gLeaf = call[projects.Project](t, mgr, "project.get", projects.IDIn{ID: leaf.ID})
	if !reflect.DeepEqual(gLeaf.LabelIconCategories, wantSubset) || gLeaf.LabelIconCategoriesOverride || gLeaf.LabelIconCategoriesSource != "Root" {
		t.Fatalf("leaf after reset back to inherit: %+v", gLeaf)
	}
}

func TestProjectPublicInboxInheritance(t *testing.T) {
	e := testutil.Env(t, nil)
	e.Svc["config"] = config.Config{DataDir: t.TempDir()}
	mgr := testutil.As(e, addUser(t, e, "mgr", "boardUser"))

	root := call[projects.Project](t, mgr, "project.create", projects.CreateIn{Name: "Root"})
	mid := call[projects.Project](t, mgr, "project.create", projects.CreateIn{Name: "Mid", ParentID: root.ID})
	leaf := call[projects.Project](t, mgr, "project.create", projects.CreateIn{Name: "Leaf", ParentID: mid.ID})

	// Defaults when nothing is set.
	gLeaf := call[projects.Project](t, mgr, "project.get", projects.IDIn{ID: leaf.ID})
	if gLeaf.PublicInboxRules != "" || gLeaf.PublicInboxCooldownSec != 30 || gLeaf.PublicInboxHourlyLimit != 5 {
		t.Fatalf("default public inbox settings mismatch: %+v", gLeaf)
	}
	if !gLeaf.PublicInboxCooldownInherited || gLeaf.PublicInboxCooldownSource != "Root" {
		t.Fatalf("expected cooldown inherited from Root: %+v", gLeaf)
	}

	// Set defaults on Root.
	rules := "Include steps to reproduce."
	cd := 90
	hr := 12
	call[projects.Project](t, mgr, "project.update", projects.UpdateIn{
		ID:                     root.ID,
		PublicInboxRules:       &rules,
		PublicInboxCooldownSec: &cd,
		PublicInboxHourlyLimit: &hr,
	})
	gLeaf = call[projects.Project](t, mgr, "project.get", projects.IDIn{ID: leaf.ID})
	if gLeaf.PublicInboxRules != rules || !gLeaf.PublicInboxRulesInherited || gLeaf.PublicInboxRulesSource != "Root" {
		t.Fatalf("leaf rules inheritance mismatch: %+v", gLeaf)
	}
	if gLeaf.PublicInboxCooldownSec != 90 || !gLeaf.PublicInboxCooldownInherited || gLeaf.PublicInboxCooldownSource != "Root" {
		t.Fatalf("leaf cooldown inheritance mismatch: %+v", gLeaf)
	}
	if gLeaf.PublicInboxHourlyLimit != 12 || !gLeaf.PublicInboxHourlyInherited || gLeaf.PublicInboxHourlySource != "Root" {
		t.Fatalf("leaf hourly inheritance mismatch: %+v", gLeaf)
	}

	// Validation bounds.
	badCD := 4
	badHR := 121
	wantErr(t, mgr, "project.update", projects.UpdateIn{ID: root.ID, PublicInboxCooldownSec: &badCD}, 422)
	wantErr(t, mgr, "project.update", projects.UpdateIn{ID: root.ID, PublicInboxHourlyLimit: &badHR}, 422)

	// Override on Mid; Leaf picks up Mid's values.
	midRules := "Mid team instructions."
	midCD := 45
	call[projects.Project](t, mgr, "project.update", projects.UpdateIn{
		ID:                     mid.ID,
		PublicInboxRules:       &midRules,
		PublicInboxCooldownSec: &midCD,
	})
	gLeaf = call[projects.Project](t, mgr, "project.get", projects.IDIn{ID: leaf.ID})
	if gLeaf.PublicInboxRules != midRules || gLeaf.PublicInboxRulesSource != "Mid" {
		t.Fatalf("leaf should inherit rules from Mid: %+v", gLeaf)
	}
	if gLeaf.PublicInboxCooldownSec != 45 || gLeaf.PublicInboxCooldownSource != "Mid" {
		t.Fatalf("leaf should inherit cooldown from Mid: %+v", gLeaf)
	}

	// Reset Mid back to inherit -> Root values resume on Leaf.
	yes := true
	call[projects.Project](t, mgr, "project.update", projects.UpdateIn{
		ID:                         mid.ID,
		InheritPublicInboxRules:    &yes,
		InheritPublicInboxCooldown: &yes,
	})
	gLeaf = call[projects.Project](t, mgr, "project.get", projects.IDIn{ID: leaf.ID})
	if gLeaf.PublicInboxRules != rules || gLeaf.PublicInboxCooldownSec != 90 || gLeaf.PublicInboxRulesSource != "Root" {
		t.Fatalf("leaf after Mid reset: %+v", gLeaf)
	}

	// UI Sharing settings route check (available even when project is not public).
	mux := http.NewServeMux()
	web.Mount(mux, func(r *http.Request) *ops.Env { c := *mgr; c.Req = r; c.Ctx = r.Context(); return &c })
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/projects/"+mid.ID+"/settings?section=sharing", nil))
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "Public inbox defaults") || !strings.Contains(body, "publicInboxCooldownSec") {
		t.Fatalf("GET settings?section=sharing failed (%d)", rec.Code)
	}
}
