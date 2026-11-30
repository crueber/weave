package server_test

import (
	"regexp"
	"testing"
)

var titleTag = regexp.MustCompile(`(?s)<title>(.*?)</title>`)

func pageTitle(t *testing.T, html string) string {
	t.Helper()
	m := titleTag.FindStringSubmatch(html)
	if len(m) != 2 {
		t.Fatalf("no <title> in page: %.160s", html)
	}
	return m[1]
}

// TestPageTitles locks the naming scheme: the title is only what the page shows. No " - Weave",
// no "Settings -", no separators other than " - " between a board and its project.
func TestPageTitles(t *testing.T) {
	e := newEnv(t)
	p := e.must(e.admin, "POST", "/projects", map[string]any{"name": "Public Software Projects"})
	pid := id(p)
	b := e.must(e.admin, "POST", "/projects/"+pid+"/boards", map[string]any{"name": "Metis"})
	bid := id(b)
	l := e.must(e.admin, "POST", "/boards/"+bid+"/lists", map[string]any{"name": "To do"})
	c := e.card(id(l), "Fix the export")

	share := e.must(e.admin, "POST", "/cards/"+c+"/share", nil)
	shareToken := str(share, "token")

	e.must(e.admin, "POST", "/projects/"+pid+"/public", map[string]any{
		"isPublic": true, "publicLevel": "full", "publicSlug": "title-test",
	})

	// A standalone public board: its project must never appear in the title.
	hp := e.must(e.admin, "POST", "/projects", map[string]any{"name": "Hidden Project"})
	hb := e.must(e.admin, "POST", "/projects/"+id(hp)+"/boards", map[string]any{"name": "Support Desk"})
	hbPub := e.must(e.admin, "POST", "/boards/"+id(hb)+"/public", map[string]any{"isPublic": true})

	// Escaping: names are HTML-escaped in the title.
	ep := e.must(e.admin, "POST", "/projects", map[string]any{"name": "A & B"})
	eb := e.must(e.admin, "POST", "/projects/"+id(ep)+"/boards", map[string]any{"name": "C < D"})

	cases := []struct {
		name, path, want string
		code             int
	}{
		{"landing", "/", "Weave", 200},
		{"dashboard", "/dashboard", "Weave", 200},
		{"share link", "/share/" + shareToken, "Weave", 200},
		{"project", "/projects/" + pid, "Public Software Projects", 200},
		{"project settings", "/projects/" + pid + "/settings", "Public Software Projects", 200},
		{"project calendar", "/projects/" + pid + "/calendar", "Public Software Projects", 200},
		{"project day", "/projects/" + pid + "/calendar?view=day", "Public Software Projects", 200},
		{"project agenda", "/projects/" + pid + "/calendar?view=agenda", "Public Software Projects", 200},
		{"board", "/boards/" + bid, "Metis - Public Software Projects", 200},
		{"board list", "/boards/" + bid + "?view=list", "Metis - Public Software Projects", 200},
		{"board grid", "/boards/" + bid + "?view=grid", "Metis - Public Software Projects", 200},
		{"board calendar", "/boards/" + bid + "/calendar", "Metis - Public Software Projects", 200},
		{"board map", "/boards/" + bid + "/map", "Metis - Public Software Projects", 200},
		{"board settings", "/boards/" + bid + "/settings", "Metis - Public Software Projects", 200},
		{"card", "/cards/" + c, "Fix the export", 200},
		{"settings", "/settings", "Settings", 200},
		{"admin", "/admin", "Admin console", 200},
		{"search", "/search?q=export", "Search", 200},
		{"notifications", "/notifications", "Notifications", 200},
		{"public project", "/p/title-test", "Public Software Projects", 200},
		{"public board", "/p/title-test/boards/" + bid, "Metis - Public Software Projects", 200},
		{"public card", "/p/title-test/boards/" + bid + "/cards/" + c, "Fix the export", 200},
		{"standalone public board", "/public/" + str(hbPub, "publicToken"), "Support Desk", 200},
		{"escaped board", "/boards/" + id(eb), "C &lt; D - A &amp; B", 200},
		{"not found", "/projects/no-such-project", "Not found", 404},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, html := e.page(e.admin, "GET", tc.path, nil, false)
			if code != tc.code {
				t.Fatalf("GET %s -> %d (want %d): %.160s", tc.path, code, tc.code, html)
			}
			if got := pageTitle(t, html); got != tc.want {
				t.Fatalf("GET %s title = %q, want %q", tc.path, got, tc.want)
			}
		})
	}
}
