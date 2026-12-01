package mcp

import (
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/crueber/weave/internal/mcp/spec"
	"github.com/crueber/weave/internal/ops"
)

var SpecOf = specOf

type ToolDump struct {
	Name, Description string
	Ann               *sdk.ToolAnnotations
	Schema            any
}

func (s *Server) CoreDump() []ToolDump {
	var out []ToolDump
	add := func(t *sdk.Tool) {
		out = append(out, ToolDump{Name: t.Name, Description: t.Description, Ann: t.Annotations, Schema: t.InputSchema})
	}
	for _, n := range spec.Curated {
		add(s.byName[n].tool)
	}
	for _, m := range s.meta {
		add(m)
	}
	return out
}

func (s *Server) AllNames() []string {
	var n []string
	for _, i := range s.order {
		n = append(n, i.tool.Name)
	}
	return n
}

type Picked struct{ Op, Method string }

// Select lists the named tools one credential gets for a ?toolsets= value.
func (s *Server) Select(role string, agent bool, scopes []string, q string) ([]Picked, error) {
	ts, err := parseToolsets(q)
	if err != nil {
		return nil, err
	}
	var out []Picked
	for _, i := range s.selectTools(&Auth{P: ops.Principal{Role: role, IsAgent: agent}, Scopes: scopes}, ts) {
		out = append(out, Picked{i.op.Name, i.op.Method})
	}
	return out, nil
}
