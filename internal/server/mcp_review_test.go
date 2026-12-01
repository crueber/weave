package server_test

// Regression tests for the independent review of the /mcp endpoint: wait pagination under the result cap,
// admin-scope rules, the login flow kept out of the catalog.

import (
	"strings"
	"testing"
)

// weave_wait never loses events to the result cap: it returns what fits, resumeFrom stops at the last event
// included, and more:true says to continue.
func TestMCPWaitResumesWithinResultCap(t *testing.T) {
	t.Setenv("WEAVE_MCP_MAX_RESULT", "6000")
	e := newEnv(t)
	bd := e.newBoard("Big")
	cs := e.mcpSession(e.admin, "")
	w, _, _ := callTool(t, cs, "weave_wait", map[string]any{"board": bd.id, "timeoutSec": 1})
	since := w["resumeFrom"].(string)
	var want []string
	for i := 0; i < 12; i++ {
		desc := strings.Repeat("d", 1500)
		it := e.must(e.admin, "POST", "/lists/"+bd.a+"/cards", map[string]any{"name": strings.Repeat("n", 300) + string(rune('A'+i)), "description": desc})
		want = append(want, id(it))
	}
	got := map[string]int{}
	for round := 0; round < 40; round++ {
		w, isErr, res := callTool(t, cs, "weave_wait", map[string]any{"board": bd.id, "since": since, "timeoutSec": 1, "types": []any{"card.created"}})
		if isErr || w == nil {
			t.Fatalf("round %d: %v", round, res.Content)
		}
		if txt := jsonOf(w); strings.Contains(txt, "[truncated") {
			t.Fatalf("a result was cut by the cap: %.200s", txt)
		}
		evs, _ := w["events"].([]any)
		for _, ev := range evs {
			m := ev.(map[string]any)
			if c, _ := m["card"].(map[string]any); c != nil {
				got[c["id"].(string)]++
			} else if d, _ := m["data"].(map[string]any); d != nil {
				if c, _ := d["card"].(map[string]any); c != nil {
					got[c["id"].(string)]++
				}
			}
		}
		t.Logf("round %d: %d events more=%v", round, len(evs), w["more"])
		since = w["resumeFrom"].(string)
		if w["timedOut"] == true {
			break
		}
		if len(evs) > 0 && w["more"] != true && round > 0 && len(got) >= len(want) {
			break
		}
	}
	for _, id := range want {
		if got[id] != 1 {
			t.Errorf("card %s delivered %d times, want exactly once (%d seen)", id, got[id], len(got))
		}
	}
}

// The login-flow ops cannot be reached through weave_call either.
func TestMCPLoginFlowOpsAreNotCallable(t *testing.T) {
	e := newEnv(t)
	cs := e.mcpSession(e.admin, "toolsets=all")
	if m, isErr, _ := callTool(t, cs, "weave_call", map[string]any{"op": "auth.oidc.callback", "args": map[string]any{"code": "x", "state": "y"}}); !isErr || errCodeOf(m) != "not_found" {
		t.Errorf("auth.oidc.callback via weave_call: %v", m)
	}
}
