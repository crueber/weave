package cards

import (
	"net/http"
	"strings"
	"testing"

	"github.com/crueber/weave/internal/ops"
)

func TestModalSidebarPerGroupRowsAndLabelVisuals(t *testing.T) {
	f := seed(t)
	now := "2026-01-01T00:00:00Z"
	// Enrich seeded labels with pattern, icon, and colourless label, plus a card.
	mustExec(t, f.e, `INSERT INTO labels(id,board_id,group_id,name,color,pattern,icon,position,created_at) VALUES('lab-mod','b1','g1','Critical','','diagonal','flame',0.5,?)`, now)
	c := f.card(t, f.todo, "Grouped modal card")
	_, _ = ops.Typed[Card](f.e, "card.label.add", LabelIn{ID: c.ID, LabelID: "lab-a"})

	// card.options reports pattern, icon, and labelGroups.
	opts := call[Options](t, f.e, "card.options", OptionsIn{ID: c.ID})
	if len(opts.LabelGroups) != 1 || opts.LabelGroups[0].Name != "Priority" || !opts.LabelGroups[0].SingleSelect {
		t.Fatalf("options missing labelGroups: %+v", opts.LabelGroups)
	}
	var sawMod bool
	for _, l := range opts.Labels {
		if l.ID == "lab-mod" && l.Color == "" && l.Pattern == "diagonal" && l.Icon == "flame" {
			sawMod = true
		}
	}
	if !sawMod {
		t.Fatalf("options missing pattern/icon/colourless fields: %+v", opts.Labels)
	}

	// GET /ui/cards/{id} renders Option 1: dedicated Priority group row (with quick-clear & collapsed popover) + ungrouped Labels row.
	m := mount(f, f.e)
	w := do(m, "GET", "/ui/cards/"+c.ID, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("modal GET %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, want := range []string{`data-prop="lg-g1"`, `data-pop="lg-g1" data-single="1"`, `class="cm-lg-clear"`, `Deselect to pick another option.`, `data-prop="labels"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("modal sidebar missing %q:\n%s", want, body)
		}
	}
}
