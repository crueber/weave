package mcp_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"reflect"
	"sort"
	"testing"

	_ "github.com/crueber/weave/internal/all"
	"github.com/crueber/weave/internal/cli"
	"github.com/crueber/weave/internal/mcp"
	"github.com/crueber/weave/internal/mcp/spec"
	"github.com/crueber/weave/internal/ops"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func roundtrip(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// Both transports derive the same tools: the stdio connector (internal/cli, from the _ops JSON)
// and the server (from the registry) agree on name, description, schema and annotations for
// every op, in the local flavour. The remote flavour differs only where there is no filesystem.
func TestParityWithStdioDerivation(t *testing.T) {
	var schemas []ops.Schema
	for _, o := range ops.All() {
		schemas = append(schemas, o.Schema())
	}
	body, _ := json.Marshal(map[string]any{"items": schemas})
	cliTools, err := cli.MCPDerive(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(cliTools) != len(ops.All()) {
		t.Fatalf("cli derived %d tools, registry has %d", len(cliTools), len(ops.All()))
	}
	for _, o := range ops.All() {
		c := cliTools[o.Name]
		s := spec.ToolFor(mcp.SpecOf(o), false)
		if c.Name != s.Name || c.Description != s.Description || c.Ann != s.Ann ||
			!reflect.DeepEqual(roundtrip(t, c.Schema), roundtrip(t, s.Schema)) {
			t.Errorf("op %s: stdio and server derivations differ:\n cli:    %+v\n server: %+v", o.Name, c, s)
		}
		// remote flavour: same properties, minus local paths and plus `fields` on reads
		r := spec.ToolFor(mcp.SpecOf(o), true)
		if r.Name != s.Name || r.Ann != s.Ann {
			t.Errorf("op %s: remote name/annotations differ", o.Name)
		}
		lp := s.Schema["properties"].(map[string]any)
		rp := r.Schema["properties"].(map[string]any)
		for k := range lp {
			if rp[k] == nil && k != "saveTo" && k != "overwrite" && k != "path" && k != "filePath" && !isPathArg(o, k) {
				t.Errorf("op %s: remote schema lost %q", o.Name, k)
			}
		}
		for k := range rp {
			if lp[k] == nil && k != "fields" {
				t.Errorf("op %s: remote schema adds %q", o.Name, k)
			}
		}
	}
}

func isPathArg(o *ops.Op, k string) bool {
	_, pa := spec.FileField(mcp.SpecOf(o))
	return k == pa
}

func TestCuratedAreRegisteredOps(t *testing.T) {
	for _, n := range spec.Curated {
		if ops.Get(n) == nil {
			t.Errorf("curated op %s is not registered", n)
		}
	}
}

type goldenTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Annotations any            `json:"annotations"`
	InputSchema map[string]any `json:"inputSchema"`
}

func golden(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, '\n')
	if *update {
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test ./internal/mcp -run Golden -update)", err)
	}
	if !bytes.Equal(want, b) {
		t.Errorf("%s differs from the derived tools; review and run go test ./internal/mcp -run Golden -update", path)
	}
}

// The core toolset (the default) and the list of every op reachable as a named tool are pinned:
// a change of name, description, schema or annotation must be a visible diff.
func TestGoldenToolsets(t *testing.T) {
	s := mcp.New(mcp.Deps{BaseURL: "http://weave.test"})
	var core []goldenTool
	for _, d := range s.CoreDump() {
		core = append(core, goldenTool{Name: d.Name, Description: d.Description, Annotations: d.Ann, InputSchema: roundtrip(t, d.Schema).(map[string]any)})
	}
	golden(t, "testdata/tools_core.golden.json", core)
	names := s.AllNames()
	sort.Strings(names)
	golden(t, "testdata/tools_all_names.golden.json", names)
}

func TestToolsetSelection(t *testing.T) {
	s := mcp.New(mcp.Deps{BaseURL: "http://weave.test"})
	scopes := []string{mcp.ScopeRead, mcp.ScopeWrite, mcp.ScopeAdmin}
	sel := func(role string, sc []string, q string) []mcp.Picked {
		out, err := s.Select(role, false, sc, q)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if n := len(sel("boardUser", scopes, "")); n != len(spec.Curated) {
		t.Errorf("core has %d tools, want %d", n, len(spec.Curated))
	}
	if len(sel("boardUser", scopes, "core,admin")) != len(spec.Curated) {
		t.Errorf("admin toolset leaked to a non-admin")
	}
	core, all := len(sel("admin", scopes, "core")), len(sel("admin", scopes, "all"))
	if len(sel("admin", scopes, "admin")) == 0 || all <= core || len(sel("admin", scopes, "files")) == 0 {
		t.Errorf("admin/all/files toolsets are empty for an admin")
	}
	ro := sel("admin", []string{mcp.ScopeRead}, "all")
	if len(ro) >= all {
		t.Errorf("a read-only grant must hide write tools")
	}
	for _, p := range ro {
		if p.Method != "GET" {
			t.Errorf("read-only grant lists %s (%s)", p.Op, p.Method)
		}
	}
	if _, err := s.Select("admin", false, scopes, "core,bogus"); err == nil {
		t.Errorf("unknown toolset accepted")
	}
}
