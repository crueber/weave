package server_test

// Conformance and security tests of the server-hosted MCP endpoint (/mcp), driven by the Go MCP SDK's own client.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/crueber/weave/internal/mcp/spec"
)

type bearerRT struct{ key string }

func (b bearerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	return http.DefaultTransport.RoundTrip(r)
}

func (e *env) mcpSession(key, query string) *sdk.ClientSession {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	e.t.Cleanup(cancel)
	c := sdk.NewClient(&sdk.Implementation{Name: "conformance", Version: "1"}, nil)
	u := e.ts.URL + "/mcp"
	if query != "" {
		u += "?" + query
	}
	cs, err := c.Connect(ctx, &sdk.StreamableClientTransport{Endpoint: u, HTTPClient: &http.Client{Transport: bearerRT{key}}}, nil)
	if err != nil {
		e.t.Fatalf("connect: %v", err)
	}
	e.t.Cleanup(func() { cs.Close() })
	return cs
}

// callTool returns the decoded JSON text of a tool result and whether it was an error.
func callTool(t *testing.T, cs *sdk.ClientSession, name string, args map[string]any) (map[string]any, bool, *sdk.CallToolResult) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", name, err)
	}
	var m map[string]any
	if len(res.Content) > 0 {
		if tc, ok := res.Content[0].(*sdk.TextContent); ok {
			_ = json.Unmarshal([]byte(tc.Text), &m)
		}
	}
	return m, res.IsError, res
}

func errCodeOf(m map[string]any) string {
	e, _ := m["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

func TestMCPEndpoint(t *testing.T) {
	e := newEnv(t)
	bd := e.newBoard("Remote")
	card := e.card(bd.a, "First card")
	cs := e.mcpSession(e.admin, "")
	ctx := context.Background()

	// tools: the curated set plus the meta tools; annotations are present
	tl, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]*sdk.Tool{}
	for _, tool := range tl.Tools {
		names[tool.Name] = tool
	}
	for _, n := range []string{"weave_auth_whoami", "weave_card_create", "weave_card_claim", "weave_card_next", "weave_ops", "weave_call", "weave_wait"} {
		if names[n] == nil {
			t.Errorf("tool %s missing (have %d tools)", n, len(names))
		}
	}
	if len(names) != 36 {
		for _, n := range spec.Curated {
			if names["weave_"+strings.NewReplacer(".", "_").Replace(n)] == nil {
				t.Logf("missing curated tool for op %s", n)
			}
		}
		t.Errorf("default toolset has %d tools, want 36 (33 curated + 3 meta)", len(names))
	}
	if a := names["weave_card_get"].Annotations; a == nil || !a.ReadOnlyHint {
		t.Errorf("card.get must be read-only: %+v", a)
	}
	if props, _ := names["weave_attachment_create"].InputSchema.(map[string]any)["properties"].(map[string]any); props["path"] != nil || props["contentBase64"] == nil {
		t.Errorf("the remote upload schema takes contentBase64, never a local path: %v", props)
	}

	// whoami and a board read as the key's user
	who, isErr, _ := callTool(t, cs, "weave_auth_whoami", nil)
	if isErr || who["item"].(map[string]any)["role"] != "admin" {
		t.Fatalf("whoami: %v", who)
	}
	tree, isErr, _ := callTool(t, cs, "weave_board_tree", map[string]any{"id": bd.id})
	if isErr || !strings.Contains(jsonOf(tree), "First card") {
		t.Fatalf("board tree: %v", tree)
	}

	// create, fields, get, validation errors, unknown arguments
	cr, isErr, _ := callTool(t, cs, "weave_card_create", map[string]any{"listId": bd.a, "name": "Made over MCP", "description": "hello"})
	if isErr {
		t.Fatalf("create: %v", cr)
	}
	newID := cr["item"].(map[string]any)["id"].(string)
	got, _, _ := callTool(t, cs, "weave_card_get", map[string]any{"id": newID, "fields": []any{"name"}})
	if it := got["item"].(map[string]any); it["name"] != "Made over MCP" || it["description"] != nil {
		t.Errorf("fields must project the item: %v", it)
	}
	if m, isErr, _ := callTool(t, cs, "weave_card_get", map[string]any{}); !isErr || errCodeOf(m) != "validation" {
		t.Errorf("missing id: %v", m)
	}
	if m, isErr, _ := callTool(t, cs, "weave_card_get", map[string]any{"id": newID, "bogus": 1}); !isErr || errCodeOf(m) != "validation" {
		t.Errorf("unknown argument: %v", m)
	}
	if m, isErr, _ := callTool(t, cs, "weave_card_get", map[string]any{"id": "nope"}); !isErr || errCodeOf(m) != "not_found" {
		t.Errorf("unknown card: %v", m)
	}

	// weave_ops and weave_call; destructive ops need confirm
	ops, _, _ := callTool(t, cs, "weave_ops", map[string]any{"op": "card.due.set"})
	if ops["item"] == nil {
		t.Errorf("weave_ops op=: %v", ops)
	}
	if m, isErr, _ := callTool(t, cs, "weave_call", map[string]any{"op": "card.delete", "args": map[string]any{"id": newID}}); !isErr || errCodeOf(m) != "confirm_required" {
		t.Errorf("destructive without confirm: %v", m)
	}
	if m, isErr, _ := callTool(t, cs, "weave_call", map[string]any{"op": "card.update", "args": map[string]any{"id": newID, "name": "Renamed"}}); isErr {
		t.Errorf("weave_call card.update: %v", m)
	}
	if m, isErr, _ := callTool(t, cs, "weave_call", map[string]any{"op": "no.such"}); !isErr || errCodeOf(m) != "not_found" {
		t.Errorf("unknown op: %v", m)
	}

	// claims: a second agent loses the claim race with a conflict, release frees the card
	agent := e.must(e.admin, "POST", "/agents", map[string]any{"name": "Runner", "boardIds": []string{bd.id}, "role": "worker"})
	akey := str(agent["key"].(map[string]any), "key")
	acs := e.mcpSession(akey, "")
	if m, isErr, _ := callTool(t, cs, "weave_card_claim", map[string]any{"id": card}); isErr {
		t.Fatalf("claim: %v", m)
	}
	if m, isErr, _ := callTool(t, acs, "weave_card_claim", map[string]any{"id": card}); !isErr || errCodeOf(m) != "conflict" {
		t.Errorf("second claim must conflict: %v", m)
	}
	if m, isErr, _ := callTool(t, cs, "weave_card_release", map[string]any{"id": card}); isErr {
		t.Errorf("release: %v", m)
	}

	// weave_wait: times out empty, then returns the event of a card created meanwhile
	w, isErr, _ := callTool(t, acs, "weave_wait", map[string]any{"board": bd.id, "timeoutSec": 1})
	if isErr || w["timedOut"] != true || w["resumeFrom"] == nil {
		t.Fatalf("wait timeout: %v", w)
	}
	since := w["resumeFrom"].(string)
	go func() {
		time.Sleep(300 * time.Millisecond)
		e.card(bd.b, "Arrives while waiting")
	}()
	start := time.Now()
	w, isErr, _ = callTool(t, acs, "weave_wait", map[string]any{"board": bd.id, "since": since, "timeoutSec": 10, "types": []any{"card.created"}})
	if isErr || w["count"].(float64) < 1 || time.Since(start) > 8*time.Second || !strings.Contains(jsonOf(w), "Arrives while waiting") {
		t.Fatalf("wait event: %v (%v)", w, time.Since(start))
	}
	// the board's creator (owner and project manager, not a listed member) may wait too
	if ow, isErr, _ := callTool(t, cs, "weave_wait", map[string]any{"board": bd.id, "timeoutSec": 1}); isErr || ow["timedOut"] != true {
		t.Errorf("owner wait: %v", ow)
	}
	if m, isErr, _ := callTool(t, acs, "weave_wait", map[string]any{}); !isErr || errCodeOf(m) != "validation" {
		t.Errorf("wait without board: %v", m)
	}

	// resources: listable and readable; a card by id
	rl, err := cs.ListResources(ctx, nil)
	if err != nil || len(rl.Resources) == 0 || rl.Resources[0].URI != "weave://board/"+bd.id {
		t.Fatalf("resources/list: %v %v", rl, err)
	}
	rb, err := cs.ReadResource(ctx, &sdk.ReadResourceParams{URI: "weave://board/" + bd.id})
	if err != nil || !strings.Contains(rb.Contents[0].Text, `"columns"`) {
		t.Fatalf("read board: %v %v", rb, err)
	}
	rc, err := cs.ReadResource(ctx, &sdk.ReadResourceParams{URI: "weave://card/" + card})
	if err != nil || !strings.Contains(rc.Contents[0].Text, "First card") {
		t.Fatalf("read card: %v %v", rc, err)
	}
	if _, err := cs.ReadResource(ctx, &sdk.ReadResourceParams{URI: "weave://card/nope"}); err == nil {
		t.Errorf("unknown card resource must fail")
	}

	// prompts from agent.prompt, resolved by board name
	pl, err := cs.ListPrompts(ctx, nil)
	if err != nil || len(pl.Prompts) != 5 {
		t.Fatalf("prompts/list: %v %v", pl, err)
	}
	pr, err := cs.GetPrompt(ctx, &sdk.GetPromptParams{Name: "board", Arguments: map[string]string{"board": "Remote"}})
	if err != nil || !strings.Contains(pr.Messages[0].Content.(*sdk.TextContent).Text, "Remote") {
		t.Fatalf("prompt board: %v %v", pr, err)
	}
	if strings.Contains(pr.Messages[0].Content.(*sdk.TextContent).Text, e.admin) {
		t.Errorf("a prompt must never contain the key")
	}
	if _, err := cs.GetPrompt(ctx, &sdk.GetPromptParams{Name: "board", Arguments: map[string]string{"board": "Nope"}}); err == nil {
		t.Errorf("unknown board prompt must fail")
	}

	// files: base64 upload, inline download, cap
	png := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\n" + strings.Repeat("x", 64)))
	up, isErr, _ := callTool(t, cs, "weave_attachment_create", map[string]any{"cardId": card, "contentBase64": png, "filename": "pic.png"})
	if isErr || up["uploaded"] == nil {
		t.Fatalf("upload: %v", up)
	}
	att := up["item"].(map[string]any)
	dl, isErr, res := callTool(t, cs, "weave_attachment_download", map[string]any{"id": att["id"], "name": "pic.png"})
	if isErr || len(res.Content) < 2 || dl["item"].(map[string]any)["bytes"].(float64) != 72 {
		t.Fatalf("download: %v %v", dl, res.Content)
	}
	if m, isErr, _ := callTool(t, cs, "weave_attachment_create", map[string]any{"cardId": card, "contentBase64": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("a"), 3<<20)), "filename": "big.bin"}); !isErr || errCodeOf(m) != "too_large" {
		t.Errorf("oversized upload: %v", m)
	}
}

func jsonOf(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestMCPAuthAndAccess(t *testing.T) {
	e := newEnv(t)
	bd := e.newBoard("Private")
	card := e.card(bd.a, "Secret CANARY card")
	outsider := e.newUser("out@x.io", "boardUser")
	reader := e.newUser("read@x.io", "boardUser")

	post := func(hdr map[string]string, query string) (int, http.Header, string) {
		req, _ := http.NewRequest("POST", e.ts.URL+"/mcp"+query, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, res.Header, string(b)
	}

	// anonymous: 401 with the resource_metadata challenge
	code, h, _ := post(nil, "")
	if code != 401 || !strings.Contains(h.Get("WWW-Authenticate"), `resource_metadata="http://weave.test/.well-known/oauth-protected-resource/mcp"`) {
		t.Errorf("anonymous: %d %v", code, h)
	}
	if code, _, _ := post(map[string]string{"Authorization": "Bearer wk_nonsense"}, ""); code != 401 {
		t.Errorf("bad key: %d", code)
	}
	if code, _, _ := post(map[string]string{"Authorization": "Bearer not-an-api-key"}, ""); code != 401 {
		t.Errorf("non-key bearer: %d", code)
	}
	// a valid browser session cookie is never a credential on /mcp
	if _, err := e.d.Exec(`INSERT INTO sessions(id,user_id,token_hash,created_at,expires_at) VALUES('s1',(SELECT id FROM users WHERE email='out@x.io'),?,?,?)`, sha("cookie-tok"), "2026-01-01T00:00:00Z", "2099-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := post(map[string]string{"Cookie": "weave_session=cookie-tok"}, ""); code != 401 {
		t.Errorf("session cookie: %d", code)
	}
	// ... nor does it ride along with a key
	if code, _, _ := post(map[string]string{"Authorization": "Bearer " + outsider, "Cookie": "weave_session=cookie-tok"}, ""); code != 200 {
		t.Errorf("key with a stray cookie: %d", code)
	}
	// Origin validation (DNS rebinding / cross-site pages)
	if code, _, _ := post(map[string]string{"Authorization": "Bearer " + outsider, "Origin": "https://evil.example.com"}, ""); code != 403 {
		t.Errorf("foreign Origin: %d", code)
	}
	if code, _, _ := post(map[string]string{"Authorization": "Bearer " + outsider, "Origin": "http://weave.test"}, ""); code != 200 {
		t.Errorf("own Origin: %d", code)
	}
	if code, _, _ := post(map[string]string{"Authorization": "Bearer " + outsider}, "?toolsets=nope"); code != 400 {
		t.Errorf("unknown toolset: %d", code)
	}
	// the protected-resource document
	res, err := http.Get(e.ts.URL + "/.well-known/oauth-protected-resource/mcp")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	_ = json.NewDecoder(res.Body).Decode(&doc)
	res.Body.Close()
	if doc["resource"] != "http://weave.test/mcp" {
		t.Errorf("metadata: %v", doc)
	}

	// authorization is exactly REST's: an outsider cannot see the board or card through any path
	cs := e.mcpSession(outsider, "toolsets=core")
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"weave_board_tree", map[string]any{"id": bd.id}},
		{"weave_card_get", map[string]any{"id": card}},
		{"weave_card_create", map[string]any{"listId": bd.a, "name": "intruder"}},
		{"weave_wait", map[string]any{"board": bd.id, "timeoutSec": 1}},
		{"weave_call", map[string]any{"op": "card.get", "args": map[string]any{"id": card}}},
	} {
		m, isErr, res := callTool(t, cs, c.tool, c.args)
		if !isErr || errCodeOf(m) != "not_found" || strings.Contains(jsonOf(res.Content), "CANARY") {
			t.Errorf("outsider %s: isErr=%v %v", c.tool, isErr, m)
		}
	}
	if _, err := cs.ReadResource(context.Background(), &sdk.ReadResourceParams{URI: "weave://card/" + card}); err == nil {
		t.Errorf("outsider read a card resource")
	}
	if rl, err := cs.ListResources(context.Background(), nil); err != nil || len(rl.Resources) != 0 {
		t.Errorf("outsider resources: %v %v", rl, err)
	}
	// a read-only member (viewer) can read but not write
	var readerID string
	_ = e.d.QueryRow(`SELECT id FROM users WHERE email='read@x.io'`).Scan(&readerID)
	e.must(e.admin, "POST", "/boards/"+bd.id+"/members", map[string]any{"userId": readerID, "role": "viewer"})
	rcs := e.mcpSession(reader, "")
	if m, isErr, _ := callTool(t, rcs, "weave_card_get", map[string]any{"id": card}); isErr {
		t.Errorf("viewer read: %v", m)
	}
	if m, isErr, _ := callTool(t, rcs, "weave_card_update", map[string]any{"id": card, "name": "x"}); !isErr || errCodeOf(m) != "forbidden" {
		t.Errorf("viewer write: %v", m)
	}
	// admin ops are neither listed nor callable for a non-admin; the admin sees them under toolsets=admin
	tl, _ := rcs.ListTools(context.Background(), nil)
	for _, tool := range tl.Tools {
		if strings.HasPrefix(tool.Name, "weave_admin_") {
			t.Errorf("non-admin sees %s", tool.Name)
		}
	}
	if m, isErr, _ := callTool(t, rcs, "weave_call", map[string]any{"op": "admin.backup"}); !isErr {
		t.Errorf("non-admin ran an admin op: %v", m)
	}
	acs := e.mcpSession(e.admin, "toolsets=all")
	all, _ := acs.ListTools(context.Background(), nil)
	if len(all.Tools) < 150 {
		t.Errorf("toolsets=all lists %d tools", len(all.Tools))
	}
}

func TestMCPNeverEchoesTheKey(t *testing.T) {
	e := newEnv(t)
	bd := e.newBoard("Echo")
	cs := e.mcpSession(e.admin, "")
	m, _, res := callTool(t, cs, "weave_card_create", map[string]any{"listId": bd.a, "name": "key " + e.admin})
	if strings.Contains(jsonOf(res.Content), e.admin) || strings.Contains(jsonOf(m), e.admin) {
		t.Errorf("the presented key came back in a result")
	}
}

func TestMCPBoardTreeAndSearchFields(t *testing.T) {
	e := newEnv(t)
	bd := e.newBoard("TreeFields")
	e.must(e.admin, "POST", "/lists/"+bd.a+"/cards", map[string]any{"name": "Alpha zebra", "description": "long detail text"})
	cs := e.mcpSession(e.admin, "")

	// 1. Bare card fields on weave_board_tree keep the board/list skeleton and project each card (never {}).
	got, isErr, _ := callTool(t, cs, "weave_board_tree", map[string]any{"id": bd.id, "fields": []any{"name"}})
	if isErr {
		t.Fatalf("board_tree fields=[name]: %v", got)
	}
	item, ok := got["item"].(map[string]any)
	if !ok {
		t.Fatalf("expected item map, got %v", got)
	}
	bObj, _ := item["board"].(map[string]any)
	if bObj["id"] != bd.id || bObj["name"] != "TreeFields" || bObj["defaultView"] != nil {
		t.Fatalf("unexpected projected board: %v", bObj)
	}
	lists, _ := item["lists"].([]any)
	if len(lists) == 0 {
		t.Fatalf("expected non-empty lists, got %v", item)
	}
	l0 := lists[0].(map[string]any)
	if l0["id"] == nil || l0["name"] == nil || l0["type"] == nil {
		t.Fatalf("list missing skeleton keys: %v", l0)
	}
	cards, _ := l0["cards"].([]any)
	if len(cards) != 1 {
		t.Fatalf("expected 1 card in first list, got %v", cards)
	}
	c0 := cards[0].(map[string]any)
	if c0["id"] == nil || c0["name"] != "Alpha zebra" || c0["description"] != nil {
		t.Fatalf("unexpected projected card: %v", c0)
	}

	// 2. Dotted board.<k> and lists.<k> keep those extra fields alongside card fields.
	got, isErr, _ = callTool(t, cs, "weave_board_tree", map[string]any{"id": bd.id, "fields": []any{"board.defaultView", "lists.position", "name"}})
	if isErr {
		t.Fatalf("board_tree dotted fields: %v", got)
	}
	item = got["item"].(map[string]any)
	if item["board"].(map[string]any)["defaultView"] == nil {
		t.Fatalf("expected board.defaultView: %v", item["board"])
	}
	if item["lists"].([]any)[0].(map[string]any)["position"] == nil {
		t.Fatalf("expected lists.position: %v", item["lists"])
	}

	// 3. Top-level slice fields=["board"] or ["lists"] slices the tree at top level.
	got, isErr, _ = callTool(t, cs, "weave_board_tree", map[string]any{"id": bd.id, "fields": []any{"board"}})
	if isErr {
		t.Fatalf("board_tree fields=[board]: %v", got)
	}
	item = got["item"].(map[string]any)
	if item["board"] == nil || item["lists"] != nil {
		t.Fatalf("expected only board key: %v", item)
	}
	got, isErr, _ = callTool(t, cs, "weave_board_tree", map[string]any{"id": bd.id, "fields": []any{"lists"}})
	if isErr {
		t.Fatalf("board_tree fields=[lists]: %v", got)
	}
	item = got["item"].(map[string]any)
	if item["lists"] == nil || item["board"] != nil {
		t.Fatalf("expected only lists key: %v", item)
	}

	// 4. weave_search_query documents title (not name) and projects hit keys cleanly.
	sq, isErr, _ := callTool(t, cs, "weave_search_query", map[string]any{"q": "zebra", "fields": []any{"kind", "title"}})
	if isErr {
		t.Fatalf("search_query: %v", sq)
	}
	hits, _ := sq["item"].(map[string]any)["items"].([]any)
	if len(hits) != 1 {
		t.Fatalf("expected 1 search hit, got %v", sq)
	}
	h0 := hits[0].(map[string]any)
	if h0["id"] == nil || h0["kind"] != "card" || h0["title"] != "Alpha zebra" || h0["url"] != nil {
		t.Fatalf("unexpected projected search hit: %v", h0)
	}
}

func TestMCPLabelGuidance(t *testing.T) {
	e := newEnv(t)
	cs := e.mcpSession(e.admin, "toolsets=all")
	initRes := cs.InitializeResult()
	if initRes == nil || !strings.Contains(initRes.Instructions, "explicitly asked") || !strings.Contains(initRes.Instructions, "labels are to be applied") {
		t.Fatalf("server MCP instructions missing label guidance: %+v", initRes)
	}
	tl, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*sdk.Tool{}
	for _, tool := range tl.Tools {
		byName[tool.Name] = tool
	}
	for _, name := range []string{"weave_label_create", "weave_label_list", "weave_card_label_add"} {
		tool := byName[name]
		if tool == nil || !strings.Contains(tool.Description, "explicitly asked") {
			t.Errorf("%s description missing label creation guidance: %v", name, tool)
		}
	}
}

func TestMCPCachedServerCrossPrincipalIsolation(t *testing.T) {
	e := newEnv(t)
	keyA := e.newUser("alpha@x.io", "boardUser")
	keyB := e.newUser("beta@x.io", "boardUser")

	csA := e.mcpSession(keyA, "toolsets=core")
	csB := e.mcpSession(keyB, "toolsets=core")

	// Create one private project+board per principal through the shared cached server.
	pA, isErr, _ := callTool(t, csA, "weave_call", map[string]any{"op": "project.create", "args": map[string]any{"name": "Alpha Proj"}})
	if isErr {
		t.Fatalf("alpha project.create: %v", pA)
	}
	pB, isErr, _ := callTool(t, csB, "weave_call", map[string]any{"op": "project.create", "args": map[string]any{"name": "Beta Proj"}})
	if isErr {
		t.Fatalf("beta project.create: %v", pB)
	}
	itemID := func(m map[string]any) string {
		it, _ := m["item"].(map[string]any)
		id, _ := it["id"].(string)
		return id
	}
	bA, isErr, _ := callTool(t, csA, "weave_call", map[string]any{"op": "board.create", "args": map[string]any{"projectId": itemID(pA), "name": "Alpha Board"}})
	if isErr {
		t.Fatalf("alpha board.create: %v", bA)
	}
	bB, isErr, _ := callTool(t, csB, "weave_call", map[string]any{"op": "board.create", "args": map[string]any{"projectId": itemID(pB), "name": "Beta Board"}})
	if isErr {
		t.Fatalf("beta board.create: %v", bB)
	}
	idA, idB := itemID(bA), itemID(bB)

	// Tools resolve the current request's principal from ctx, not whoever populated the cache.
	whoA, isErr, _ := callTool(t, csA, "weave_auth_whoami", nil)
	if isErr || whoA["item"].(map[string]any)["user"].(map[string]any)["email"] != "alpha@x.io" {
		t.Fatalf("whoami A = %v (err=%v)", whoA, isErr)
	}
	whoB, isErr, _ := callTool(t, csB, "weave_auth_whoami", nil)
	if isErr || whoB["item"].(map[string]any)["user"].(map[string]any)["email"] != "beta@x.io" {
		t.Fatalf("whoami B = %v (err=%v)", whoB, isErr)
	}

	if m, isErr, _ := callTool(t, csA, "weave_board_tree", map[string]any{"id": idB}); !isErr || errCodeOf(m) != "not_found" {
		t.Fatalf("A read B board = %v (err=%v), want not_found", m, isErr)
	}
	if m, isErr, _ := callTool(t, csB, "weave_board_tree", map[string]any{"id": idA}); !isErr || errCodeOf(m) != "not_found" {
		t.Fatalf("B read A board = %v (err=%v), want not_found", m, isErr)
	}

	// Prompts and resources (including resources/list receiving middleware) are also per-principal.
	resA, err := csA.ListResources(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range resA.Resources {
		if strings.Contains(r.URI, idB) {
			t.Fatalf("A resources/list leaked B board %s", r.URI)
		}
	}
	if _, err := csA.ReadResource(context.Background(), &sdk.ReadResourceParams{URI: "weave://board/" + idB}); err == nil {
		t.Fatalf("A ReadResource succeeded on B board %s", idB)
	}
	if _, err := csB.GetPrompt(context.Background(), &sdk.GetPromptParams{Name: "board", Arguments: map[string]string{"board": idA}}); err == nil {
		t.Fatalf("B GetPrompt succeeded on A board %s", idA)
	}
}
