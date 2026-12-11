package boards_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/crueber/weave/internal/domain/boards"
	"github.com/crueber/weave/internal/ops"
)

func TestLabelPatternsIconsAndColorless(t *testing.T) {
	e := fixture(t)
	b := newBoard(t, e, "Visuals")
	gTypes := call[boards.LabelGroup](t, e, "labelgroup.create", boards.GroupCreateIn{BoardID: b.ID, Name: "Types", SingleSelect: true})
	gPrio := call[boards.LabelGroup](t, e, "labelgroup.create", boards.GroupCreateIn{BoardID: b.ID, Name: "Priority", SingleSelect: true})

	// Reject unknown pattern/icon and reserved "fill" board pattern.
	mustFail(t, e, "label.create", boards.LabelCreateIn{BoardID: b.ID, Name: "BadPat", Pattern: "fill"}, "validation")
	mustFail(t, e, "label.create", boards.LabelCreateIn{BoardID: b.ID, Name: "BadPat2", Pattern: "checkerboard"}, "validation")
	mustFail(t, e, "label.create", boards.LabelCreateIn{BoardID: b.ID, Name: "BadIco", Icon: "spaceship"}, "validation")
	mustFail(t, e, "label.create", boards.LabelCreateIn{BoardID: b.ID, Name: "BadCol", Color: "chartreuse"}, "validation")

	// Colourless priority label with diagonal pattern + flame icon ordered before coloured bug label.
	lHigh := call[boards.Label](t, e, "label.create", boards.LabelCreateIn{
		BoardID: b.ID, Name: "High", Color: "", Pattern: "diagonal", Icon: "flame", GroupID: gPrio.ID,
	})
	if lHigh.Color != "" || lHigh.Pattern != "diagonal" || lHigh.Icon != "flame" {
		t.Fatalf("unexpected colourless label: %+v", lHigh)
	}
	lBug := call[boards.Label](t, e, "label.create", boards.LabelCreateIn{
		BoardID: b.ID, Name: "Bug", Color: "berry-red", Icon: "bug", GroupID: gTypes.ID,
	})

	// label.update can set/clear colour, pattern, and icon.
	empty := ""
	dots := "dots"
	star := "star"
	lTmp := call[boards.Label](t, e, "label.create", boards.LabelCreateIn{BoardID: b.ID, Name: "Temp", Color: "blue"})
	upd := call[boards.Label](t, e, "label.update", boards.LabelUpdateIn{ID: lTmp.ID, Color: &empty, Pattern: &dots, Icon: &star})
	if upd.Color != "" || upd.Pattern != "dots" || upd.Icon != "star" {
		t.Fatalf("update failed: %+v", upd)
	}
	if _, err := ops.Typed[boards.Deleted](e, "label.delete", boards.LabelRefIn{ID: lTmp.ID}); err != nil {
		t.Fatal(err)
	}

	// Composition helpers: colourless pattern-only label yields to coloured label for FillColor,
	// provides FillPattern in fill mode, and overlays coloured pills in pill mode.
	tls := []boards.TileLabel{
		{ID: lHigh.ID, Name: "High", Color: "", Pattern: "diagonal", Icon: "flame"},
		{ID: lBug.ID, Name: "Bug", Color: "berry-red", Icon: "bug"},
	}
	if got := boards.FillColor(boards.CardColorFill, tls); got != "#c8324a" {
		t.Fatalf("FillColor should skip colourless label and pick Bug: got %q", got)
	}
	if got := boards.FillPattern(boards.CardColorFill, tls); got != "diagonal" {
		t.Fatalf("FillPattern got %q, want diagonal", got)
	}
	if got := boards.PillPattern(tls[1], tls); got != "diagonal" {
		t.Fatalf("PillPattern for coloured pill should inherit colourless pattern modifier, got %q", got)
	}
	chips := boards.ChipLabels(boards.CardColorFill, tls)
	if len(chips) != 1 || chips[0].Name != "High" {
		t.Fatalf("ChipLabels should keep non-driving label High: %+v", chips)
	}

	// Render tile on board in fill mode & pill mode; icons render inline inside chips and pills (not in .boards-tile-meta).
	list := addList(t, e, b.ID, "Todo")
	addCard(t, e, b.ID, list.ID, "c1", "Layered card", 1, "")
	if _, err := e.DB.Exec(`INSERT INTO card_labels(card_id,label_id) VALUES('c1',?),('c1',?)`, lHigh.ID, lBug.ID); err != nil {
		t.Fatal(err)
	}
	call[boards.Board](t, e, "board.update", boards.BoardUpdateIn{ID: b.ID, CardColorMode: sp("fill")})
	m := mux(e)
	_, fillBody := get(t, m, "/ui/boards/"+b.ID+"/body", true)
	if !strings.Contains(fillBody, `data-card-fill="1"`) || !strings.Contains(fillBody, `data-card-pattern="diagonal"`) {
		t.Fatalf("fill tile missing fill/pattern attrs: %s", fillBody)
	}
	if !strings.Contains(fillBody, `class="boards-lchip"`) || !strings.Contains(fillBody, `boards-lab-ico`) || !strings.Contains(fillBody, `#li-flame`) {
		t.Fatalf("fill tile missing chip label icon: %s", fillBody)
	}
	if strings.Contains(fillBody, `boards-lico`) {
		t.Fatalf("fill tile should not render bottom-left boards-lico: %s", fillBody)
	}

	call[boards.Board](t, e, "board.update", boards.BoardUpdateIn{ID: b.ID, CardColorMode: sp("pill")})
	_, pillBody := get(t, m, "/ui/boards/"+b.ID+"/body", true)
	if !strings.Contains(pillBody, `data-label-neutral="1"`) || !strings.Contains(pillBody, `data-label-pattern="diagonal"`) {
		t.Fatalf("pill tile missing neutral/pattern attrs: %s", pillBody)
	}
	if !strings.Contains(pillBody, `boards-lab-ico`) || !strings.Contains(pillBody, `#li-flame`) || !strings.Contains(pillBody, `#li-bug`) {
		t.Fatalf("pill tile missing inline pill icons: %s", pillBody)
	}
	if strings.Contains(pillBody, `boards-lico`) {
		t.Fatalf("pill tile should not render bottom-left boards-lico: %s", pillBody)
	}

	// board.tree snapshots expose label Color, Pattern, Icon, and GroupID.
	tr := call[boards.TreeOut](t, e, "board.tree", boards.TreeIn{ID: b.ID})
	if len(tr.Lists) == 0 || len(tr.Lists[0].Cards) == 0 {
		t.Fatalf("board.tree missing card: %+v", tr)
	}
	snapLabs := tr.Lists[0].Cards[0].Labels
	if len(snapLabs) != 2 || snapLabs[0].Name != "High" || snapLabs[0].Color != "" || snapLabs[0].Pattern != "diagonal" || snapLabs[0].Icon != "flame" || snapLabs[0].GroupID != gPrio.ID ||
		snapLabs[1].Name != "Bug" || snapLabs[1].Color != "berry-red" || snapLabs[1].Icon != "bug" || snapLabs[1].GroupID != gTypes.ID {
		t.Fatalf("board.tree card label snapshot mismatch: %+v", snapLabs)
	}

	// Export -> Import round-trips colourless label, pattern, and icon.
	st := call[*ops.Stream](t, e, "board.export", boards.ExportIn{ID: b.ID})
	b2 := call[boards.Board](t, e, "board.import", &boards.ImportIn{ProjectID: "p1", Format: "planka", Data: string(st.Data), Name: "Copy"})
	ls2 := call[[]boards.Label](t, e, "label.list", boards.LabelListIn{BoardID: b2.ID})
	foundHigh := false
	for _, l := range ls2 {
		if l.Name != nil && *l.Name == "High" {
			foundHigh = true
			if l.Color != "" || l.Pattern != "diagonal" || l.Icon != "flame" {
				t.Fatalf("imported label lost colourless/pattern/icon: %+v", l)
			}
		}
	}
	if !foundHigh {
		t.Fatalf("imported labels missing High: %+v", ls2)
	}

	// Template apply round-trips pattern & icon as well.
	call[boards.Board](t, e, "board.template.publish", boards.TemplatePublishIn{ID: b.ID, IsTemplate: true})
	b3 := newBoard(t, e, "ApplyTarget")
	res := call[boards.TemplateApplyOut](t, e, "board.template.apply", boards.TemplateApplyIn{ID: b3.ID, TemplateID: b.ID, Confirm: true})
	if len(res.LabelsAdded) < 2 {
		t.Fatalf("template apply did not add labels: %+v", res)
	}
	ls3 := call[[]boards.Label](t, e, "label.list", boards.LabelListIn{BoardID: b3.ID})
	var appliedHigh *boards.Label
	for i := range ls3 {
		if ls3[i].Name != nil && *ls3[i].Name == "High" {
			appliedHigh = &ls3[i]
		}
	}
	if appliedHigh == nil || appliedHigh.Color != "" || appliedHigh.Pattern != "diagonal" || appliedHigh.Icon != "flame" {
		t.Fatalf("template apply lost visual props: %+v", appliedHigh)
	}
}

func TestBoardSettingsGroupedLabelsAndMoves(t *testing.T) {
	e := fixture(t)
	b := newBoard(t, e, "SettingsGroups")
	g1 := call[boards.LabelGroup](t, e, "labelgroup.create", boards.GroupCreateIn{BoardID: b.ID, Name: "Types", SingleSelect: true})
	g2 := call[boards.LabelGroup](t, e, "labelgroup.create", boards.GroupCreateIn{BoardID: b.ID, Name: "Priority", SingleSelect: true})
	l1 := call[boards.Label](t, e, "label.create", boards.LabelCreateIn{BoardID: b.ID, Name: "Feature", Color: "blue", Icon: "sparkle", GroupID: g1.ID})
	l2 := call[boards.Label](t, e, "label.create", boards.LabelCreateIn{BoardID: b.ID, Name: "Loose", Color: ""})
	m := mux(e)

	// Settings renders grouped cards + Ungrouped + data-cap="board-labels-add".
	_, html := get(t, m, "/boards/"+b.ID+"/settings?section=labels", false)
	for _, want := range []string{"bs-lgroup-card", g1.Name, g2.Name, "Ungrouped", `data-cap="board-labels-add"`, "bs-pat-mini", "bs-ico-mini"} {
		if !strings.Contains(html, want) {
			t.Fatalf("board settings missing %q", want)
		}
	}

	// Cross-group drag drop moves ungrouped label l2 into g2.
	r := httptest.NewRequest("POST", "/ui/boards/"+b.ID+"/labels/drop", strings.NewReader(url.Values{
		"id": {l2.ID}, "container": {g2.ID},
	}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("HX-Request", "true")
	w := httptest.NewRecorder()
	m.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("drop status %d: %s", w.Code, w.Body.String())
	}
	ls := call[[]boards.Label](t, e, "label.list", boards.LabelListIn{BoardID: b.ID})
	var movedGroup string
	for _, l := range ls {
		if l.ID == l2.ID && l.GroupID != nil {
			movedGroup = *l.GroupID
		}
	}
	if movedGroup != g2.ID {
		t.Fatalf("expected label %s to move into group %s, got %q (l1=%s)", l2.ID, g2.ID, movedGroup, l1.ID)
	}

	// Group reorder moves g2 before g1.
	w = post(m, "/ui/boards/"+b.ID+"/label-groups/"+g2.ID+"/move", url.Values{"beforeId": {g1.ID}}, true)
	if w.Code != http.StatusOK {
		t.Fatalf("group move status %d: %s", w.Code, w.Body.String())
	}
	gs := call[[]boards.LabelGroup](t, e, "labelgroup.list", boards.LabelListIn{BoardID: b.ID})
	if len(gs) != 2 || gs[0].ID != g2.ID {
		t.Fatalf("expected g2 first after move, got %+v", gs)
	}
}

func TestLabelSymbolCatalogStrictMonochromeAndProjectFiltering(t *testing.T) {
	spriteBytes, err := os.ReadFile(filepath.Join("..", "..", "web", "templates", "_label_icons.html"))
	if err != nil {
		t.Fatalf("read _label_icons.html: %v", err)
	}
	spriteHTML := string(spriteBytes)

	// 1. All 10 categories exist, religious/builtin items are SVGs defined in _label_icons.html, other categories are strict BMP symbols with U+FE0E.
	wantCats := []string{"builtin", "arrows", "geometric", "weather", "card-suits", "music", "religious", "dice", "zodiac", "math"}
	if len(boards.LabelIconCategories) != len(wantCats) {
		t.Fatalf("expected %d categories, got %d", len(wantCats), len(boards.LabelIconCategories))
	}
	for i, wc := range wantCats {
		c := boards.LabelIconCategories[i]
		if c.ID != wc {
			t.Fatalf("category[%d] = %q, want %q", i, c.ID, wc)
		}
		if len(c.Items) == 0 {
			t.Fatalf("category %q has no items", c.ID)
		}
		for _, item := range c.Items {
			if c.ID == "builtin" || c.ID == "religious" {
				if !item.IsSVG {
					t.Fatalf("%s item %q must have IsSVG=true", c.ID, item.Value)
				}
			}
			if item.IsSVG {
				if !boards.IsSVGLabelIcon(item.Value) {
					t.Fatalf("item %q (%s) not recognized as SVG", item.Value, c.ID)
				}
				if !strings.Contains(spriteHTML, `<symbol id="li-`+item.Value+`"`) {
					t.Fatalf("missing SVG <symbol id=\"li-%s\"> in _label_icons.html", item.Value)
				}
				continue
			}
			if utf8.RuneCountInString(item.Value) != 1 {
				t.Fatalf("symbol %q (%s) must be single rune", item.Value, item.Category)
			}
			r, _ := utf8.DecodeRuneInString(item.Value)
			if r > 0xFFFF || strings.ContainsRune(item.Value, '\uFE0F') {
				t.Fatalf("symbol %q (%U) must stay strict BMP monochrome", item.Value, r)
			}
			if !strings.HasSuffix(boards.LabelSymbolGlyph(item.Value), "\uFE0E") {
				t.Fatalf("LabelSymbolGlyph(%q) missing U+FE0E", item.Value)
			}
		}
	}

	// 2. NormalizeLabelIcon accepts built-in/religious slugs + UTF-8 symbols, maps legacy religious symbols to SVG slugs, and rejects colored emojis/unknown slugs.
	for _, good := range []string{"bug", "flame", "rel-cross", "rel-yin-yang", "→", "★", "☀", "☀\uFE0E", "♠", "♪", "⚀", "♈", "∞"} {
		norm, err := boards.NormalizeLabelIcon(good)
		if err != nil || norm == "" {
			t.Fatalf("NormalizeLabelIcon(%q) unexpected error: %v", good, err)
		}
		if strings.ContainsRune(norm, '\uFE0E') {
			t.Fatalf("NormalizeLabelIcon(%q) should store canonical value without U+FE0E, got %q", good, norm)
		}
	}
	legacyCases := map[string]string{
		"✝":      "rel-cross",
		"✝\uFE0E": "rel-cross",
		"✞":      "rel-cross-outline",
		"✟":      "rel-cross-outline",
		"☮":      "rel-peace",
		"☯":      "rel-yin-yang",
		"☪":      "rel-crescent-star",
		"✡":      "rel-star-of-david",
		"ॐ":      "rel-om",
	}
	for legacy, wantSlug := range legacyCases {
		if !boards.ValidLabelIcon(legacy) || !boards.IsSVGLabelIcon(legacy) {
			t.Fatalf("legacy symbol %q should validate as SVG icon", legacy)
		}
		if got := boards.SVGLabelIconSlug(legacy); got != wantSlug {
			t.Fatalf("SVGLabelIconSlug(%q) = %q, want %q", legacy, got, wantSlug)
		}
		norm, err := boards.NormalizeLabelIcon(legacy)
		if err != nil || norm != wantSlug {
			t.Fatalf("NormalizeLabelIcon(%q) = (%q, %v), want (%q, nil)", legacy, norm, err, wantSlug)
		}
	}
	for _, bad := range []string{"spaceship", "😀", "🚀", "🎲", "🔥", "🎵", "🕉", "⚡", "⛄", "ab"} {
		if _, err := boards.NormalizeLabelIcon(bad); err == nil {
			t.Fatalf("NormalizeLabelIcon(%q) must reject emoji/unknown", bad)
		}
	}

	// 3. Labels with UTF-8 symbols save, render with .lab-sym + U+FE0E, export/import, and filter pickers by project settings without dropping existing labels.
	e := fixture(t)
	b := newBoard(t, e, "Symbols")
	l := call[boards.List](t, e, "list.create", boards.ListCreateIn{BoardID: b.ID, Name: "Todo"})
	addCard(t, e, b.ID, l.ID, "csym", "Card with symbol", 1, "")

	lblMath := call[boards.Label](t, e, "label.create", boards.LabelCreateIn{BoardID: b.ID, Name: "Infinity", Color: "blue", Icon: "∞"})
	lblArrow := call[boards.Label](t, e, "label.create", boards.LabelCreateIn{BoardID: b.ID, Name: "Forward", Color: "green", Icon: "→\uFE0E"})
	if lblMath.Icon != "∞" || lblArrow.Icon != "→" {
		t.Fatalf("saved symbol mismatch: math=%q arrow=%q", lblMath.Icon, lblArrow.Icon)
	}
	if _, err := e.DB.Exec(`INSERT INTO card_labels(card_id,label_id) VALUES('csym',?),('csym',?)`, lblMath.ID, lblArrow.ID); err != nil {
		t.Fatal(err)
	}
	call[boards.Board](t, e, "board.update", boards.BoardUpdateIn{ID: b.ID, CardColorMode: sp("pill")})
	m := mux(e)
	_, pillBody := get(t, m, "/ui/boards/"+b.ID+"/body", true)
	if !strings.Contains(pillBody, `class="lab-sym boards-lab-ico"`) || !strings.Contains(pillBody, "∞\uFE0E") || !strings.Contains(pillBody, "→\uFE0E") {
		t.Fatalf("board body missing monochrome symbol rendering: %s", pillBody)
	}

	// Board settings picker shows all 10 categories by default.
	_, setHTML := get(t, m, "/boards/"+b.ID+"/settings?section=labels", false)
	if !strings.Contains(setHTML, `data-ico-cat="math"`) || !strings.Contains(setHTML, `data-ico-cat="zodiac"`) || !strings.Contains(setHTML, `data-ico-cat="builtin"`) {
		t.Fatalf("board settings picker missing expected categories")
	}

	// Disable math & zodiac on project p1 -> picker hides math & zodiac, but existing math label still works, renders, and validates!
	if _, err := e.DB.Exec(`UPDATE projects SET label_icon_categories='["builtin","arrows"]', label_icon_categories_override=1 WHERE id='p1'`); err != nil {
		t.Fatal(err)
	}
	_, setFiltered := get(t, m, "/boards/"+b.ID+"/settings?section=labels", false)
	if strings.Contains(setFiltered, `data-ico-cat="math"`) || strings.Contains(setFiltered, `data-ico-cat="zodiac"`) {
		t.Fatalf("disabled categories must be hidden from board settings picker")
	}
	if !strings.Contains(setFiltered, `data-ico-cat="builtin"`) || !strings.Contains(setFiltered, `data-ico-cat="arrows"`) {
		t.Fatalf("enabled categories must stay present in picker")
	}
	// Existing label in disabled category stays intact and updateable without rejection.
	_, bodyAfter := get(t, m, "/ui/boards/"+b.ID+"/body", true)
	if !strings.Contains(bodyAfter, "∞\uFE0E") {
		t.Fatalf("disabled category must not remove or stop rendering existing symbol label")
	}
	newName := "Still Infinity"
	upd := call[boards.Label](t, e, "label.update", boards.LabelUpdateIn{ID: lblMath.ID, Name: &newName})
	if upd.Icon != "∞" {
		t.Fatalf("updating label in disabled category cleared icon: %+v", upd)
	}

	// Legacy raw "✝" stored directly in SQLite renders as SVG #li-rel-cross and exposes rel-cross in settings hidden input.
	if _, err := e.DB.Exec(`INSERT INTO labels(id,board_id,name,color,pattern,icon,position,created_at) VALUES('l_leg',?,'Christian','muddy-grey','','✝',99999,'2026-01-01T00:00:00Z')`, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.DB.Exec(`INSERT INTO card_labels(card_id,label_id) VALUES('csym','l_leg')`); err != nil {
		t.Fatal(err)
	}
	_, bodyLeg := get(t, m, "/ui/boards/"+b.ID+"/body", true)
	if !strings.Contains(bodyLeg, `<use href="#li-rel-cross"/>`) {
		t.Fatalf("legacy UTF-8 religious label did not render as SVG #li-rel-cross: %s", bodyLeg)
	}
	_, setLeg := get(t, m, "/boards/"+b.ID+"/settings?section=labels", false)
	if !strings.Contains(setLeg, `value="rel-cross"`) {
		t.Fatalf("legacy UTF-8 religious label hidden input missing normalized value rel-cross")
	}

	// Export -> Import preserves UTF-8 symbol icon even when category is disabled on target project.
	st := call[*ops.Stream](t, e, "board.export", boards.ExportIn{ID: b.ID})
	bImp := call[boards.Board](t, e, "board.import", &boards.ImportIn{ProjectID: "p1", Format: "planka", Data: string(st.Data), Name: "ImpSym"})
	lsImp := call[[]boards.Label](t, e, "label.list", boards.LabelListIn{BoardID: bImp.ID})
	var gotSym bool
	for _, it := range lsImp {
		if it.Icon == "∞" {
			gotSym = true
		}
	}
	if !gotSym {
		t.Fatalf("import did not preserve UTF-8 symbol icon: %+v", lsImp)
	}
}
