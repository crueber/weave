package cli

// MCP tool derivation for the stdio connector. The derivation itself lives in internal/mcp/spec
// (shared with the server-hosted /mcp endpoint, so both expose identical tools); this file adapts
// the CLI's catalog types to it. The only hand-written input is spec.Curated, a list of op NAMES.

import (
	"encoding/json"

	"github.com/crueber/weave/internal/mcp/spec"
)

// mcpCurated is the agent-grain tool set exposed as named tools (see spec.Curated).
var mcpCurated = spec.Curated

const (
	mcpOpsTool  = spec.OpsTool
	mcpCallTool = spec.CallTool

	mcpDefaultListLimit = spec.DefaultListLimit
	mcpClientItemCap    = spec.ClientItemCap
	mcpDescCap          = spec.DescCap
)

// MCPCuratedTools returns the curated tool names with their op names, in order (used by the skill
// generator so the documented list never drifts from the code).
func MCPCuratedTools() [][2]string {
	out := make([][2]string, 0, len(mcpCurated))
	for _, n := range mcpCurated {
		out = append(out, [2]string{mcpToolName(n), n})
	}
	return out
}

func mcpToolName(op string) string { return spec.ToolName(op) }

type mcpAnnotations = spec.Annotations

// specOp adapts a catalog op to the shared derivation.
func specOp(o *Op) *spec.Op {
	s := &spec.Op{Name: o.Name, Tag: o.Tag, Summary: o.Summary, Method: o.Method, Path: o.Path, Auth: o.Auth,
		Binary: o.Binary, Destructive: o.Destructive, MaxBytes: o.MaxBytes}
	for _, f := range o.Fields {
		s.Fields = append(s.Fields, spec.Field{Name: f.Name, In: f.In, Type: f.Type, Required: f.Required, Desc: f.Desc})
	}
	return s
}

// mcpDestructive gates weave_call's confirm:true and sets destructiveHint (the CLI's TTY prompt
// keeps using isDestructive).
func mcpDestructive(o *Op) bool { return spec.Destructive(specOp(o)) }

func mcpIsDownload(o *Op) bool { return o.Binary }
func mcpIsUpload(o *Op) bool   { return o.HasFile() }

func mcpAnnotate(o *Op) mcpAnnotations { return spec.Annotate(specOp(o)) }

func mcpDescTrunc(o *Op) bool { return spec.DescTrunc(specOp(o)) }

func mcpFileField(o *Op) (field, pathArg string) { return spec.FileField(specOp(o)) }

func mcpInputSchema(o *Op) map[string]any { return spec.InputSchema(specOp(o), false) }

func mcpDescription(o *Op) string { return spec.Description(specOp(o), false) }

// mcpToolSpec is one derived tool.
type mcpToolSpec struct {
	Name        string
	Title       string
	Description string
	Schema      map[string]any
	Ann         mcpAnnotations
	Op          *Op
}

func mcpSpecFor(o *Op) mcpToolSpec {
	t := spec.ToolFor(specOp(o), false)
	return mcpToolSpec{Name: t.Name, Title: t.Title, Description: t.Description, Schema: t.Schema, Ann: t.Ann, Op: o}
}

// mcpCuratedSpecs derives the curated tools present in the catalog. adminKnown/isAdmin come from
// a startup whoami: admin-only ops are hidden from a caller known not to be an admin, and shown
// when the role is unknown (the server stays the real gate).
func mcpCuratedSpecs(cat *Catalog, curated []string, adminKnown, isAdmin bool) []mcpToolSpec {
	var out []mcpToolSpec
	for _, n := range curated {
		o := cat.Get(n)
		if o == nil || !mcpVisible(o, adminKnown, isAdmin) {
			continue
		}
		out = append(out, mcpSpecFor(o))
	}
	return out
}

func mcpVisible(o *Op, adminKnown, isAdmin bool) bool {
	return o.Auth != "admin" || !adminKnown || isAdmin
}

// ---- meta tools ----

func mcpOpsSchema() map[string]any { return spec.OpsSchema() }

func mcpCallSchema() map[string]any { return spec.CallSchema(false) }

const mcpOpsDesc = spec.OpsDesc

const mcpCallDesc = spec.CallDesc

// mcpOpSummary is one weave_ops search hit.
func mcpOpSummary(o *Op, curated map[string]bool) map[string]any {
	return spec.OpSummary(specOp(o), curated)
}

// mcpSearchOps filters the catalog for weave_ops.
func mcpSearchOps(cat *Catalog, query, tag string, adminKnown, isAdmin bool) []*Op {
	byName := map[string]*Op{}
	var all []*spec.Op
	for _, o := range cat.All() {
		so := specOp(o)
		byName[o.Name] = o
		all = append(all, so)
	}
	found := spec.SearchOps(all, query, tag, func(so *spec.Op) bool { return mcpVisible(byName[so.Name], adminKnown, isAdmin) })
	out := make([]*Op, 0, len(found))
	for _, so := range found {
		out = append(out, byName[so.Name])
	}
	return out
}

// MCPDerived is one tool as the stdio connector derives it.
type MCPDerived struct {
	Name        string
	Description string
	Schema      map[string]any
	Ann         spec.Annotations
}

// MCPDerive applies the stdio derivation to every op of a GET /api/v1/_ops body. It exists so the
// server-hosted endpoint's tests can prove both transports derive identical tools.
func MCPDerive(opsJSON []byte) (map[string]MCPDerived, error) {
	var body struct {
		Items []Op `json:"items"`
	}
	if err := json.Unmarshal(opsJSON, &body); err != nil {
		return nil, err
	}
	out := map[string]MCPDerived{}
	for i := range body.Items {
		t := mcpSpecFor(&body.Items[i])
		out[body.Items[i].Name] = MCPDerived{Name: t.Name, Description: t.Description, Schema: t.Schema, Ann: t.Ann}
	}
	return out, nil
}
