package server_test

// The authorization sweep through /mcp: every op, run with weave_call as every non-privileged persona of the
// REST sweep (authz_sweep_test.go, same seeded world, same allowlists), must be refused or leak nothing.

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/crueber/weave/internal/ops"
)

// mcpArgs builds weave_call arguments for an op from the sweep's seeded ids (the same value rules as w.call).
func (w *world) mcpArgs(o *ops.Op, caller string) map[string]any {
	args := map[string]any{}
	for _, f := range o.Schema().Fields {
		if f.In == "file" {
			continue
		}
		v, ok := w.val(o, f, caller)
		if f.In == "query" && f.Name == "q" {
			v, ok = canary, true
		}
		if !ok {
			switch {
			case f.Required && f.In != "path":
				if d, ok2 := bodyDefaults[f.Name]; ok2 {
					args[f.Name] = d
				} else {
					args[f.Name] = "x"
				}
			case f.In == "body":
				if d, ok2 := bodyDefaults[f.Name]; ok2 {
					args[f.Name] = d
				}
			}
			continue
		}
		if f.In == "body" {
			if d, ok2 := bodyDefaults[f.Name]; ok2 && (!f.Required || f.Type != "string") {
				args[f.Name] = d
				continue
			}
		}
		args[f.Name] = v
	}
	switch o.Name {
	case "card.restore.bulk":
		args = map[string]any{"cardIds": []string{w.ids["archivecard"]}, "confirmCount": 1}
	case "card.delete.bulk":
		args = map[string]any{"cardIds": []string{w.ids["trashcard"]}, "confirmCount": 1}
	case "board.import":
		args["format"], args["data"] = "json", `{"lists":[{"name":"x","cards":[{"name":"y"}]}]}`
	case "agent.create":
		args["boardIds"] = []string{w.ids["board"]}
		delete(args, "role")
	case "apikey.revoke":
		args["all"] = true
	}
	return args
}

// mcpWorld is the sweep's world with the MCP limiters off (a sweep makes far more calls than the burst).
func mcpWorld(t *testing.T) *world {
	t.Setenv("WEAVE_RATE_LIMIT_MCP", "0")
	t.Setenv("WEAVE_RATE_LIMIT", "0")
	t.Setenv("WEAVE_RATE_LIMIT_SEARCH", "0")
	t.Setenv("WEAVE_RATE_LIMIT_HEAVY", "0")
	return newWorld(t)
}

func (w *world) mcpCall(cs *sdk.ClientSession, o *ops.Op, caller string) (isErr bool, text string) {
	res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "weave_call",
		Arguments: map[string]any{"op": o.Name, "args": w.mcpArgs(o, caller), "confirm": true}})
	if err != nil {
		return true, "protocol error: " + err.Error()
	}
	b := jsonOf(res.Content)
	return res.IsError, b
}

func mcpSweep(t *testing.T, caller string, writesOnly bool, extraOK func(string) bool) []string {
	w := mcpWorld(t)
	cs := w.e.mcpSession(w.keys[caller], "")
	var bad []string
	for _, o := range ops.All() {
		if skipOp(o) || (writesOnly && o.Method == "GET") {
			continue
		}
		isErr, text := w.mcpCall(cs, o, caller)
		ok := !isErr
		r := result{op: o.Name}
		switch {
		case strings.HasPrefix(text, "protocol error"):
			bad = append(bad, fmt.Sprintf("%s %s: %s", caller, o.Name, text))
		case ok && !w.allowed(r) && (extraOK == nil || !extraOK(o.Name)):
			bad = append(bad, fmt.Sprintf("%s %s succeeded through weave_call: %.120s", caller, o.Name, text))
		case strings.Contains(strings.ReplaceAll(text, `\"query\":\"`+canary+`\"`, ""), canary) &&
			!(directoryOps[o.Name] && (caller != "G" && caller != "W" || publicOps[o.Name] != "")) && !(extraOK != nil && extraOK(o.Name)):
			bad = append(bad, fmt.Sprintf("%s %s leaked seeded data through weave_call: %.120s", caller, o.Name, text))
		}
	}
	return bad
}

func TestMCPSweepOutsiders(t *testing.T) {
	var mu sync.Mutex
	var all []string
	for _, caller := range []string{"B", "W", "G"} {
		caller := caller
		t.Run(caller, func(t *testing.T) {
			bad := mcpSweep(t, caller, false, nil)
			mu.Lock()
			all = append(all, bad...)
			mu.Unlock()
		})
	}
	sort.Strings(all)
	for _, b := range all {
		t.Error(b)
	}
}

func TestMCPSweepReadOnlyMembersCannotWrite(t *testing.T) {
	var all []string
	for _, caller := range []string{"V", "CM", "WV", "GV"} {
		caller := caller
		t.Run(caller, func(t *testing.T) {
			all = append(all, mcpSweep(t, caller, true, func(op string) bool {
				switch op {
				case "card.edit.release", "card.notifications.read", "card.subscribe", "card.unsubscribe", "project.favorite", "project.unfavorite",
					"board.subscribe", "board.unsubscribe", "list.subscribe", "list.unsubscribe", "card.next", "filter.create":
					return true // per-user state, as in the REST sweep
				case "board.member.remove":
					return caller == "V"
				case "comment.create":
					return caller == "CM"
				}
				return false
			})...)
		})
	}
	sort.Strings(all)
	for _, b := range all {
		t.Error(b)
	}
}

// An agent account with access to a different board is an outsider here too.
func TestMCPSweepOutsiderAgent(t *testing.T) {
	w := mcpWorld(t)
	other := w.e.newBoard("Other")
	agent := w.e.must(w.e.admin, "POST", "/agents", map[string]any{"name": "Elsewhere", "boardIds": []string{other.id}, "role": "worker"})
	key := str(agent["key"].(map[string]any), "key")
	w.keys["AG"] = key
	cs := w.e.mcpSession(key, "")
	for _, o := range ops.All() {
		if skipOp(o) {
			continue
		}
		isErr, text := w.mcpCall(cs, o, "AG")
		if !isErr && !w.allowed(result{op: o.Name}) {
			t.Errorf("agent %s succeeded: %.120s", o.Name, text)
		}
		if strings.Contains(strings.ReplaceAll(text, `\"query\":\"`+canary+`\"`, ""), canary) && !directoryOps[o.Name] {
			t.Errorf("agent %s leaked: %.120s", o.Name, text)
		}
	}
}

// Reads through weave_call reach the same decision REST makes: for the owner and an outsider, every GET op
// succeeds through MCP exactly when it succeeds through REST (so a refusal above is the authz rule, not a bad request).
func TestMCPReadParityWithREST(t *testing.T) {
	w := mcpWorld(t)
	for _, caller := range []string{"A", "B", "V"} {
		cs := w.e.mcpSession(w.keys[caller], "")
		for _, o := range ops.All() {
			if o.Method != "GET" || skipOp(o) || o.Binary || strings.HasPrefix(o.Name, "auth.oidc.") { // the login flow is not in the MCP catalog
				continue
			}
			rest := w.call(o, caller)
			isErr, text := w.mcpCall(cs, o, caller)
			restOK := rest.status >= 200 && rest.status < 300
			if restOK != !isErr {
				t.Errorf("%s %s: REST %d but MCP isError=%v (%.100s)", caller, o.Name, rest.status, isErr, text)
			}
		}
	}
}

// Listings and prompts as an outsider reveal nothing of the seeded world.
func TestMCPOutsiderListingsAndPrompts(t *testing.T) {
	w := mcpWorld(t)
	cs := w.e.mcpSession(w.keys["B"], "toolsets=all")
	ctx := context.Background()
	if rl, err := cs.ListResources(ctx, nil); err != nil || len(rl.Resources) != 0 {
		t.Errorf("outsider resources: %v %v", rl, err)
	}
	for _, q := range []map[string]any{{"query": "CANARY"}, {"tag": "card"}, {}, {"op": "card.get"}} {
		m, _, res := callTool(t, cs, "weave_ops", q)
		if strings.Contains(jsonOf(res.Content), "CANARY") {
			t.Errorf("weave_ops %v leaked: %v", q, m)
		}
	}
	for _, name := range []string{"ProjCANARY", w.ids["project"]} {
		if _, err := cs.GetPrompt(ctx, &sdk.GetPromptParams{Name: "project", Arguments: map[string]string{"project": name}}); err == nil {
			t.Errorf("outsider resolved project prompt %q", name)
		}
	}
	for _, name := range []string{"BoardCANARY", w.ids["board"]} {
		pr, err := cs.GetPrompt(ctx, &sdk.GetPromptParams{Name: "board", Arguments: map[string]string{"board": name}})
		if err == nil {
			t.Errorf("outsider resolved board prompt %q: %v", name, pr)
		}
	}
	if _, err := cs.GetPrompt(ctx, &sdk.GetPromptParams{Name: "column", Arguments: map[string]string{"board": w.ids["board"], "list": w.ids["list"]}}); err == nil {
		t.Errorf("outsider resolved a column prompt")
	}
	tl, _ := cs.ListTools(ctx, nil)
	if strings.Contains(jsonOf(tl), "CANARY") {
		t.Errorf("tool list mentions seeded data")
	}
}

// A hostile `op` string must not reach the log (a newline would forge an AUDIT line).
func TestMCPAuditLineCannotBeForged(t *testing.T) {
	e := newEnv(t)
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	cs := e.mcpSession(e.admin, "")
	callTool(t, cs, "weave_call", map[string]any{"op": "x\n2026/01/01 mcp: AUDIT call user=FORGED outcome=ok"})
	callTool(t, cs, "weave_call", map[string]any{"op": "auth.whoami"})
	out := buf.String()
	if strings.Contains(out, "FORGED") {
		t.Errorf("caller text reached the audit log:\n%s", out)
	}
	if !strings.Contains(out, "name=weave_call:unknown outcome=not_found") || !strings.Contains(out, "name=weave_call:auth.whoami outcome=ok") {
		t.Errorf("audit lines missing:\n%s", out)
	}
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.Contains(l, "AUDIT") && strings.Count(l, "user=") != 1 {
			t.Errorf("malformed audit line: %q", l)
		}
	}
}

// The search and heavy rate classes of REST apply to the same ops over /mcp, and the Origin check refuses a
// rebinding page (its Origin equals its own Host, which the browser-side CSRF check cannot tell from same-origin).
func TestMCPRateClassesAndOrigin(t *testing.T) {
	t.Setenv("WEAVE_RATE_LIMIT_SEARCH", "60")
	t.Setenv("WEAVE_RATE_LIMIT_MCP", "0")
	e := newEnv(t)
	cs := e.mcpSession(e.admin, "")
	limited := 0
	for i := 0; i < 45; i++ {
		_, isErr, res := callTool(t, cs, "weave_search_query", map[string]any{"q": "x"})
		if isErr && strings.Contains(jsonOf(res.Content), "rate_limited") {
			limited++
		}
	}
	if limited == 0 {
		t.Errorf("45 searches over /mcp were never throttled by the search class")
	}

	req, _ := http.NewRequest("POST", e.ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer "+e.admin)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Origin", "http://rebind.example.net")
	req.Host = "rebind.example.net"
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("rebinding-style Origin: %d", res.StatusCode)
	}
}
