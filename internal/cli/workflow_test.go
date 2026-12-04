package cli

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCardCreateWithLabelsAssignAndBulk(t *testing.T) {
	f := newFake(t)
	f.json("GET /api/v1/boards/{boardId}/labels", map[string]any{"items": []any{
		map[string]any{"id": "lb1", "name": "bug"},
		map[string]any{"id": "lb2", "name": "feature"},
		map[string]any{"id": "01a20faba2a50000000c33cc776e1f", "name": "Needs info"},
	}})
	f.json("GET /api/v1/users", map[string]any{"items": []any{map[string]any{"id": "u7", "name": "Ada Lovelace", "username": "ada", "email": "ada@x.io"}}})
	f.json("POST /api/v1/lists/{listId}/cards", map[string]any{"item": map[string]any{"id": "c1", "name": "T", "labelIds": []any{"lb1"}}})
	f.json("POST /api/v1/cards/{id}/labels", map[string]any{"item": map[string]any{"id": "c1", "name": "T", "labelIds": []any{"lb1"}}})
	f.json("POST /api/v1/cards/{id}/members", map[string]any{"item": map[string]any{"id": "c1", "name": "T", "labelIds": []any{"lb1"}, "memberIds": []any{"u7", "u1"}}})
	code, out, errs := f.run("card", "create", "--board", "Product", "--list", "Ready", "--name", "T", "--desc", "d", "--label", "bug", "--assign", "ada", "--assign", "me")
	if code != 0 {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	createBody := f.body("POST /api/v1/lists/l1/cards")
	if !strings.Contains(createBody, `"labelIds":["lb1"]`) && !strings.Contains(f.body("POST /api/v1/cards/c1/labels"), `"labelId":"lb1"`) {
		t.Fatalf("labels not sent: create=%s calls=%v", createBody, f.calls)
	}
	if !strings.Contains(out, `"lb1"`) || !strings.Contains(out, `"u7"`) {
		t.Fatalf("stdout missing final labelIds/memberIds: %s", out)
	}
	if f.called("POST /api/v1/cards/c1/members") != 2 || !strings.Contains(f.body("POST /api/v1/cards/c1/members"), `"userId":"u1"`) {
		t.Fatalf("members: %v", f.calls)
	}
	// Repeated --label, comma-separated --label, spaces in name, and label ID
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"repeated", []string{"--label", "bug", "--label", "feature"}, []string{`"lb1"`, `"lb2"`}},
		{"comma", []string{"--label", "bug,feature"}, []string{`"lb1"`, `"lb2"`}},
		{"spaces", []string{"--label", "Needs info"}, []string{`"01a20faba2a50000000c33cc776e1f"`}},
		{"id", []string{"--label", "01a20faba2a50000000c33cc776e1f"}, []string{`"01a20faba2a50000000c33cc776e1f"`}},
		{"alias-labels", []string{"--labels", "bug,Needs info"}, []string{`"lb1"`, `"01a20faba2a50000000c33cc776e1f"`}},
	} {
		f.calls = nil
		args := append([]string{"card", "create", "--board", "Product", "--list", "Ready", "--name", tc.name}, tc.args...)
		code, _, errs = f.run(args...)
		if code != 0 {
			t.Fatalf("%s: %d %s", tc.name, code, errs)
		}
		got := f.body("POST /api/v1/lists/l1/cards") + f.body("POST /api/v1/cards/c1/labels")
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Fatalf("%s: expected %s in %s", tc.name, w, got)
			}
		}
	}
	// Unresolvable label fails loudly BEFORE creating the card (zero POSTs to cards)
	f.calls = nil
	code, _, errs = f.run("card", "create", "--board", "Product", "--list", "Ready", "--name", "NoOrphan", "--label", "DoesNotExist")
	if code == 0 || !strings.Contains(errs, "DoesNotExist") {
		t.Fatalf("unknown label should fail naming it: code=%d errs=%s", code, errs)
	}
	if f.called("POST /api/v1/lists/") != 0 {
		t.Fatalf("unknown label must not create an orphan card: %v", f.calls)
	}
	// Empty --label fails loudly instead of silently skipping
	f.calls = nil
	code, _, errs = f.run("card", "create", "--board", "Product", "--list", "Ready", "--name", "BlankLab", "--label", "  ")
	if code != ExitUsage || !strings.Contains(errs, "empty --label") {
		t.Fatalf("empty label should fail usage: code=%d errs=%s", code, errs)
	}
	// bulk from stdin: NDJSON (labels + labelIds) and bare lines, default list/label applied
	stdin := `{"name":"One","labels":["feature"],"labelIds":["01a20faba2a50000000c33cc776e1f"],"description":"x"}` + "\nplain title\n"
	f.calls = nil
	code, out, errs = f.runIn(stdin, "card", "create", "--board", "Product", "--list", "Backlog", "--from-stdin", "--label", "bug")
	if code != 0 {
		t.Fatalf("%d %s", code, errs)
	}
	if n := len(strings.Split(strings.TrimSpace(out), "\n")); n != 2 {
		t.Fatalf("want 2 output lines, got %q", out)
	}
	if f.called("POST /api/v1/lists/l5/cards") != 2 {
		t.Fatalf("calls %v", f.calls)
	}
	// dry run creates nothing beyond reads
	n := f.called("POST /api/v1/lists/")
	f.run("card", "create", "--board", "Product", "--list", "Ready", "--name", "Z", "--label", "bug", "--dry-run")
	if f.called("POST /api/v1/lists/") != n {
		t.Fatal("dry-run sent a POST")
	}
}

func TestCardMoveCommentAttachClaimDone(t *testing.T) {
	f := newFake(t)
	f.json("GET /api/v1/cards/{id}", map[string]any{"item": map[string]any{"id": "c1", "boardId": "b1", "name": "X"}})
	f.json("POST /api/v1/cards/{id}/move", map[string]any{"item": map[string]any{"id": "c1"}})
	f.json("POST /api/v1/cards/{cardId}/comments", map[string]any{"item": map[string]any{"id": "m1"}})
	f.json("POST /api/v1/cards/{cardId}/attachments", map[string]any{"item": map[string]any{"id": "a1"}})
	f.json("POST /api/v1/cards/{id}/release", map[string]any{"item": map[string]any{}})
	// move derives the board from the card
	if code, _, errs := f.run("card", "move", "c1", "--to-list", "Review"); code != 0 || !strings.Contains(f.body("POST /api/v1/cards/c1/move"), `"listId":"l3"`) {
		t.Fatalf("move %d %s %v", code, errs, f.calls)
	}
	// comment: positional, stdin
	f.run("card", "comment", "c1", "hello", "world")
	if !strings.Contains(f.body("POST /api/v1/cards/c1/comments"), `"text":"hello world"`) {
		t.Fatalf("comment body %s", f.body("POST /api/v1/cards/c1/comments"))
	}
	f.runIn("from stdin\nline2\n", "card", "comment", "c1", "--stdin")
	if !strings.Contains(f.body("POST /api/v1/cards/c1/comments"), "from stdin\\nline2") {
		t.Fatalf("stdin comment: %s", f.body("POST /api/v1/cards/c1/comments"))
	}
	if code, _, _ := f.run("card", "comment", "c1"); code != ExitUsage {
		// no text and a non-tty empty stdin
		t.Fatalf("empty comment should be usage error, got %d", code)
	}
	// attach uploads multipart
	file := filepath.Join(t.TempDir(), "report.txt")
	os.WriteFile(file, []byte("data"), 0o644)
	if code, _, errs := f.run("card", "attach", "c1", file); code != 0 || !strings.Contains(f.body("POST /api/v1/cards/c1/attachments"), "report.txt") {
		t.Fatalf("attach %d %s", code, errs)
	}
	// done: comment + move + release
	code, out, errs := f.run("card", "done", "c1", "--note", "all good", "--to-list", "Review")
	if code != 0 || !strings.Contains(out, `"release"`) || !strings.Contains(out, `"move"`) {
		t.Fatalf("done %d %s %s", code, out, errs)
	}
	// claim conflict -> exit 7
	f.status("POST /api/v1/cards/{id}/claim", 409, "conflict", "already claimed")
	if code, _, _ := f.run("card", "claim", "c1", "--ttl", "10m"); code != ExitConflict {
		t.Fatalf("claim conflict: %d", code)
	}
	f.json("POST /api/v1/cards/{id}/claim", map[string]any{"item": map[string]any{"claimedUntil": "x"}})
	if code, _, _ := f.run("card", "claim", "c1", "--ttl", "10m", "--note", "triage"); code != 0 {
		t.Fatal("claim")
	}
	if b := f.body("POST /api/v1/cards/c1/claim"); !strings.Contains(b, `"ttlSeconds":600`) || !strings.Contains(b, "triage") {
		t.Fatalf("claim body %s", b)
	}
}

func TestTaskCommands(t *testing.T) {
	f := newFake(t)
	f.json("GET /api/v1/cards/{cardId}/task-lists", map[string]any{"items": []any{map[string]any{"id": "tl1", "name": "Checklist", "tasks": []any{
		map[string]any{"id": "t1", "name": "write tests"}, map[string]any{"id": "t2", "name": "write docs"}}}}})
	f.json("POST /api/v1/task-lists/{taskListId}/tasks", map[string]any{"item": map[string]any{"id": "t3"}})
	f.json("PATCH /api/v1/tasks/{id}", map[string]any{"item": map[string]any{"id": "t1", "isCompleted": true}})
	if code, _, errs := f.run("task", "add", "c1", "ship it"); code != 0 || !strings.Contains(f.body("POST /api/v1/task-lists/tl1/tasks"), "ship it") {
		t.Fatalf("add %d %s", code, errs)
	}
	if code, _, errs := f.run("task", "check", "--card", "c1", "--n", "2"); code != 0 || !strings.Contains(f.body("PATCH /api/v1/tasks/t2"), `"isCompleted":true`) {
		t.Fatalf("check %d %s", code, errs)
	}
	if code, _, _ := f.run("task", "uncheck", "--card", "c1", "--text", "write t"); code != 0 || !strings.Contains(f.body("PATCH /api/v1/tasks/t1"), `"isCompleted":false`) {
		t.Fatalf("uncheck: %s", f.body("PATCH /api/v1/tasks/t1"))
	}
	if code, _, errs := f.run("task", "check", "--card", "c1", "--text", "write"); code != ExitUsage || !strings.Contains(errs, "ambiguous") {
		t.Fatalf("ambiguous text: %d %s", code, errs)
	}
	if code, _, _ := f.run("task", "check", "--card", "c1", "--n", "9"); code != ExitNotFound {
		t.Fatalf("range: %d", code)
	}
}

func TestInboxStatsAndTreeFallback(t *testing.T) {
	f := newFake(t)
	cards := map[string]any{"items": []any{
		map[string]any{"id": "c1", "name": "mine", "listId": "l1", "members": []any{map[string]any{"id": "u1"}}},
		map[string]any{"id": "c2", "name": "claimed", "listId": "l1", "claimedBy": "u1", "dueDate": "2000-01-01T00:00:00Z"},
		map[string]any{"id": "c3", "name": "other", "listId": "l2", "claimedBy": "u2"},
		map[string]any{"id": "c4", "name": "closed", "listId": "l2", "isClosed": true, "members": []any{"u1"}},
	}}
	f.handleFunc("GET /api/v1/boards/{boardId}/cards", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("memberId") == "u1" { // server-side assignment filter
			json.NewEncoder(w).Encode(map[string]any{"items": []any{cards["items"].([]any)[0], cards["items"].([]any)[3]}})
			return
		}
		json.NewEncoder(w).Encode(cards)
	})
	code, out, errs := f.run("inbox", "--output", "ids")
	if code != 0 || strings.TrimSpace(out) != "c1\nc2" {
		t.Fatalf("inbox %d %q %s", code, out, errs)
	}
	f.json("GET /api/v1/boards/{id}", map[string]any{"item": map[string]any{"id": "b1", "name": "Product"}})
	// list.list includes the archive and trash system lists; the fallback must drop them like board.tree does
	f.json("GET /api/v1/boards/{boardId}/lists", map[string]any{"items": []any{
		map[string]any{"id": "l1", "name": "Ready", "type": "active"},
		map[string]any{"id": "l2", "name": "In progress", "type": "active"},
		map[string]any{"id": "l3", "name": "Review", "type": "closed"},
		map[string]any{"id": "l7", "name": "Archive", "type": "archive"},
		map[string]any{"id": "l8", "name": "Trash", "type": "trash"},
	}})
	// board.tree missing -> assembled from board.get + list.list + card.list
	f.status("GET /api/v1/boards/{id}/tree", 404, "not_found", "no route")
	code, out, errs = f.run("list", "stats", "--board", "Product", "--output", "ndjson")
	if code != 0 {
		t.Fatalf("stats %d %s", code, errs)
	}
	if !strings.Contains(out, `"name":"Ready"`) || !strings.Contains(out, `"claimed":1`) || !strings.Contains(out, `"overdue":1`) {
		t.Fatalf("stats: %s", out)
	}
	code, out, _ = f.run("board", "tree", "--board", "Product", "--output", "json")
	if code != 0 || !strings.Contains(out, `"lists"`) || !strings.Contains(out, `"cards"`) {
		t.Fatalf("tree %s", out)
	}
	if strings.Contains(out, `"name":"Archive"`) || strings.Contains(out, `"name":"Trash"`) {
		t.Fatalf("fallback tree must omit the archive/trash lists: %s", out)
	}
	// server-provided tree wins
	f.json("GET /api/v1/boards/{id}/tree", map[string]any{"item": map[string]any{"id": "b1", "name": "Product", "lists": []any{}}})
	_, out, _ = f.run("board", "tree", "Product", "--output", "json")
	if !strings.Contains(out, `"lists":[]`) {
		t.Fatalf("server tree: %s", out)
	}
}

func TestSkillInstallPrintCheck(t *testing.T) {
	f := newFake(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PATH", t.TempDir()) // no real agent binaries may be detected
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	code, out, _ := f.run("skill", "print")
	if code != 0 || !strings.Contains(out, "name: weave") {
		t.Fatalf("print: %d", code)
	}
	if code, _, _ := f.run("skill", "check"); code != ExitError {
		t.Fatalf("missing skill must fail check: %d", code)
	}
	code, out, errs := f.run("skill", "install", "--target", "claude")
	if code != 0 || !strings.Contains(out, `"created"`) {
		t.Fatalf("install %d %s %s", code, out, errs)
	}
	p := filepath.Join(home, ".claude", "skills", "weave", "SKILL.md")
	if _, err := os.Stat(p); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "skills", "weave", "references", "commands.md")); err != nil {
		t.Fatal("references not installed")
	}
	if code, _, _ := f.run("skill", "check"); code != 0 {
		t.Fatal("check after install")
	}
	_, out, _ = f.run("skill", "install", "--target", "claude")
	if !strings.Contains(out, "unchanged") {
		t.Fatalf("idempotent: %s", out)
	}
	os.WriteFile(p, []byte("local edit"), 0o644)
	if code, _, _ := f.run("skill", "check"); code != ExitError {
		t.Fatal("stale must fail check")
	}
	if code, _, errs := f.run("skill", "install"); code != ExitConflict {
		t.Fatalf("stale install without --force: %d %s", code, errs)
	}
	if code, out, _ := f.run("skill", "install", "--force"); code != 0 || !strings.Contains(out, "updated") {
		t.Fatalf("force: %d %s", code, out)
	}
	// AGENTS.md section is managed and idempotent
	dir := t.TempDir()
	agents := filepath.Join(dir, "AGENTS.md")
	os.WriteFile(agents, []byte("# My rules\n\nbe nice\n"), 0o644)
	if code, _, errs := f.run("skill", "install", "--target", "agents-md", "--dir", dir); code != 0 {
		t.Fatal(errs)
	}
	b, _ := os.ReadFile(agents)
	if !strings.Contains(string(b), "be nice") || !strings.Contains(string(b), blockBeginPrefix) {
		t.Fatalf("agents.md: %s", b)
	}
	f.run("skill", "install", "--target", "agents-md", "--dir", dir)
	b2, _ := os.ReadFile(agents)
	if string(b2) != string(b) || strings.Count(string(b2), blockBeginPrefix) != 1 {
		t.Fatal("agents-md install must be idempotent")
	}
	if code, _, _ := f.run("skill", "check", "--target", "agents-md", "--dir", dir); code != 0 {
		t.Fatal("agents-md check")
	}
	// plain dir target
	d2 := filepath.Join(t.TempDir(), "x")
	if code, _, _ := f.run("skill", "install", "--target", "dir", "--dir", d2); code != 0 {
		t.Fatal("dir install")
	}
	if _, err := os.Stat(filepath.Join(d2, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
}

// Resolving a card by name must see the archive and trash lists: `weave card restore NAME` (and delete/show) is the
// natural follow-up to `card archive NAME`, so resolve.go asks card.list with includeArchived=true.
func TestCardNameResolutionIncludesArchived(t *testing.T) {
	f := newFake(t)
	f.handleFunc("GET /api/v1/boards/{boardId}/cards", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// server semantics: the archived row is only in scope when the caller asks for it
		if r.URL.Query().Get("includeArchived") != "true" {
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{map[string]any{"id": "c9", "name": "Old fix", "listId": "l7"}}})
	})
	f.json("POST /api/v1/cards/{id}/restore", map[string]any{"item": map[string]any{"id": "c9", "name": "Old fix"}})
	code, out, errs := f.run("card", "restore", "Old fix", "--board", "Product")
	if code != 0 {
		t.Fatalf("restore by archived name: %d %s %s", code, out, errs)
	}
	if f.called("POST /api/v1/cards/c9/restore") != 1 {
		t.Fatalf("restore did not resolve the archived card: %v", f.calls)
	}
	found := false
	for _, c := range f.calls {
		if strings.HasPrefix(c, "GET /api/v1/boards/b1/cards?") && strings.Contains(c, "includeArchived=true") {
			found = true
		}
	}
	if !found {
		t.Fatalf("name resolution did not ask card.list for archived cards: %v", f.calls)
	}
}

func TestLabelVisualsAndGroupCLI(t *testing.T) {
	f := newFake(t)
	f.json("GET /api/v1/projects", map[string]any{"items": []any{map[string]any{"id": "p1", "name": "Alpha"}}})
	f.json("GET /api/v1/projects/{projectId}/boards", map[string]any{"items": []any{map[string]any{"id": "b1", "name": "Product"}}})
	f.json("GET /api/v1/boards/{boardId}/label-groups", map[string]any{"items": []any{
		map[string]any{"id": "lg1", "name": "Priority", "singleSelect": true},
	}})
	f.json("POST /api/v1/boards/{boardId}/labels", map[string]any{"item": map[string]any{
		"id": "lb1", "boardId": "b1", "groupId": "lg1", "name": "High", "color": "", "pattern": "diagonal", "icon": "flame",
	}})
	f.json("PATCH /api/v1/labels/{id}", map[string]any{"item": map[string]any{
		"id": "01a20faba2a50000000c33cc776e1f", "color": "", "pattern": "", "icon": "",
	}})
	f.json("PATCH /api/v1/label-groups/{id}", map[string]any{"item": map[string]any{
		"id": "lg1", "name": "Priority", "singleSelect": true,
	}})
	f.json("GET /api/v1/boards/{boardId}/labels", map[string]any{"items": []any{
		map[string]any{"id": "lb1", "boardId": "b1", "groupId": "lg1", "name": "High", "color": "", "pattern": "diagonal", "icon": "flame", "position": 65536, "createdAt": "2026-01-01T00:00:00Z"},
	}})

	code, _, errs := f.run("label", "create", "--board", "Product", "--name", "High", "--color", "", "--pattern", "diagonal", "--icon", "flame", "--group", "Priority")
	if code != 0 {
		t.Fatalf("label create failed: %d %s", code, errs)
	}
	createBody := f.body("POST /api/v1/boards/b1/labels")
	for _, want := range []string{`"name":"High"`, `"color":""`, `"pattern":"diagonal"`, `"icon":"flame"`, `"groupId":"lg1"`} {
		if !strings.Contains(createBody, want) {
			t.Fatalf("label create body missing %s: %s", want, createBody)
		}
	}

	code, _, errs = f.run("label", "update", "01a20faba2a50000000c33cc776e1f", "--color", "", "--pattern", "", "--icon", "", "--groupId", "")
	if code != 0 {
		t.Fatalf("label update clear fields failed: %d %s", code, errs)
	}
	updBody := f.body("PATCH /api/v1/labels/01a20faba2a50000000c33cc776e1f")
	for _, want := range []string{`"color":""`, `"pattern":""`, `"icon":""`, `"groupId":""`} {
		if !strings.Contains(updBody, want) {
			t.Fatalf("label update body missing %s: %s", want, updBody)
		}
	}

	code, _, errs = f.run("labelgroup", "update", "Priority", "--board", "Product", "--singleSelect", "true")
	if code != 0 {
		t.Fatalf("labelgroup update by name failed: %d %s", code, errs)
	}
	if f.called("PATCH /api/v1/label-groups/lg1") != 1 {
		t.Fatalf("labelgroup update did not resolve Priority to lg1: %v", f.calls)
	}

	code, out, errs := f.run("label", "list", "--board", "Product", "--output", "table")
	if code != 0 {
		t.Fatalf("label list table failed: %d %s", code, errs)
	}
	for _, want := range []string{"COLOR", "PATTERN", "ICON", "GROUPID", "diagonal", "flame", "lg1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("label list table missing %q:\n%s", want, out)
		}
	}
}
