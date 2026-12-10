package mcp

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/crueber/weave/internal/ops"
)

func (s *Server) addPrompts(srv *sdk.Server) {
	arg := func(name, desc string, req bool) *sdk.PromptArgument {
		return &sdk.PromptArgument{Name: name, Description: desc, Required: req}
	}
	compact := arg("compact", "true for the shorter variant", false)
	add := func(name, title, desc string, args []*sdk.PromptArgument) {
		srv.AddPrompt(&sdk.Prompt{Name: name, Title: title, Description: desc, Arguments: args},
			func(ctx context.Context, req *sdk.GetPromptRequest) (res *sdk.GetPromptResult, err error) {
				c, cerr := s.callerFromCtx(ctx)
				if cerr != nil {
					return nil, cerr
				}
				defer func() { c.a.audit("prompts/get", name, outcomeOf(err)) }()
				return c.prompt(ctx, name, req.Params.Arguments)
			})
	}
	add("about_weave", "About Weave", "How to work with this Weave server: concepts, etiquette, security (the general agent prompt).", []*sdk.PromptArgument{compact})
	add("project", "Project", "Brief for working across one project's boards.", []*sdk.PromptArgument{arg("project", "project name or id", true), compact})
	add("board", "Board", "Brief for working on one board: its columns and what each asks for.", []*sdk.PromptArgument{arg("board", "board name or id", true), compact})
	add("column", "Column", "Brief for taking work from one column (list) of a board.", []*sdk.PromptArgument{arg("board", "board name or id", true), arg("list", "column name or id", true), compact})
	add("runner", "Runner", "Brief for an unattended runner that pulls cards (use weave_wait to listen).", []*sdk.PromptArgument{arg("board", "board name or id (optional)", false), compact})
}

// call runs an op as the caller and returns the decoded output.
func (c *caller) call(ctx context.Context, op string, args map[string]any) (any, error) {
	out, err := ops.CallMap(c.env(ctx), op, args)
	if err != nil {
		return nil, err
	}
	return toAny(out), nil
}

// pick resolves raw (an id or a case-insensitive name) among items with id and name.
func pick(kind, raw string, items []any) (string, error) {
	raw = strings.TrimSpace(raw)
	var byName []string
	for _, x := range items {
		m, _ := x.(map[string]any)
		id, _ := m["id"].(string)
		name, _ := m["name"].(string)
		if id == raw {
			return id, nil
		}
		if strings.EqualFold(name, raw) {
			byName = append(byName, id)
		}
	}
	switch len(byName) {
	case 1:
		return byName[0], nil
	case 0:
		return "", fmt.Errorf("%s %q not found", kind, raw)
	}
	return "", fmt.Errorf("%s name %q is ambiguous (%d matches); use its id", kind, raw, len(byName))
}

func (c *caller) prompt(ctx context.Context, name string, args map[string]string) (*sdk.GetPromptResult, error) {
	if !c.a.has(ScopeRead) {
		return nil, errors.New("this connection's scopes do not allow reading")
	}
	if ok, _ := c.s.rl.take(c.a.P.UserID); !ok {
		return nil, errors.New("rate limited")
	}
	p := map[string]any{}
	need := func(k string) (string, error) {
		v := strings.TrimSpace(args[k])
		if v == "" {
			return "", fmt.Errorf("argument %q is required", k)
		}
		return v, nil
	}
	board := func(raw string) (string, error) {
		w, err := c.call(ctx, "auth.whoami", nil)
		if err != nil {
			return "", err
		}
		bs, _ := w.(map[string]any)["boards"].([]any)
		return pick("board", raw, bs)
	}
	var err error
	switch name {
	case "about_weave":
		p["scope"] = "general"
	case "project":
		var raw string
		if raw, err = need("project"); err == nil {
			var out any
			if out, err = c.call(ctx, "project.list", nil); err == nil {
				items, _ := out.([]any)
				if m, ok := out.(map[string]any); ok {
					items, _ = m["items"].([]any)
				}
				p["scope"] = "project"
				p["id"], err = pick("project", raw, items)
			}
		}
	case "board":
		var raw string
		if raw, err = need("board"); err == nil {
			p["scope"] = "board"
			p["id"], err = board(raw)
		}
	case "column":
		var braw, lraw, bid string
		if braw, err = need("board"); err == nil {
			if lraw, err = need("list"); err == nil {
				if bid, err = board(braw); err == nil {
					var out any
					if out, err = c.call(ctx, "list.list", map[string]any{"boardId": bid}); err == nil {
						items, _ := out.([]any)
						p["scope"] = "list"
						p["id"], err = pick("list", lraw, items)
					}
				}
			}
		}
	case "runner":
		p["scope"] = "runner"
		if b := strings.TrimSpace(args["board"]); b != "" {
			p["id"], err = board(b)
		}
	}
	if err != nil {
		var oe *ops.Error
		if errors.As(err, &oe) {
			return nil, errors.New(oe.Msg)
		}
		return nil, err
	}
	if cp, _ := strconv.ParseBool(args["compact"]); cp {
		p["compact"] = true
	}
	out, err := c.call(ctx, "agent.prompt", p)
	if err != nil {
		return nil, errors.New(errMsg(err))
	}
	text, _ := out.(map[string]any)["text"].(string)
	if tok := c.a.Token; len(tok) >= 6 {
		text = strings.ReplaceAll(text, tok, "[redacted]")
	}
	return &sdk.GetPromptResult{Description: "Weave agent prompt (" + fmt.Sprint(p["scope"]) + ")",
		Messages: []*sdk.PromptMessage{{Role: "user", Content: &sdk.TextContent{Text: text}}}}, nil
}
