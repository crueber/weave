package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/crueber/weave/internal/mcp/spec"
	"github.com/crueber/weave/internal/ops"
)

// caller runs tool calls for one authenticated principal.
type caller struct {
	s *Server
	a *Auth
}

func (c *caller) env(ctx context.Context) *ops.Env {
	p := c.a.P
	return &ops.Env{Ctx: ctx, DB: c.s.d.DB, Hub: c.s.d.Hub, Svc: c.s.d.Svc, User: &p, Req: c.a.req}
}

// ---- results ----

func errResult(code, msg string) *sdk.CallToolResult {
	e := map[string]any{"error": map[string]any{"code": code, "message": msg}}
	b, _ := json.Marshal(e)
	return &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: string(b)}}, StructuredContent: e}
}

// errCode returns the stable code of an error result (for the audit line).
func errCode(err error) (string, string) {
	var oe *ops.Error
	if errors.As(err, &oe) {
		return oe.Code, oe.Msg
	}
	log.Printf("mcp: internal error: %v", err)
	return "internal", "internal error"
}

func errFrom(err error) *sdk.CallToolResult {
	code, msg := errCode(err)
	return errResult(code, msg)
}

func decodeArgs(raw json.RawMessage) (map[string]any, *sdk.CallToolResult) {
	args := map[string]any{}
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || string(t) == "null" {
		return args, nil
	}
	if err := json.Unmarshal(t, &args); err != nil {
		return nil, errResult("validation", "arguments must be a JSON object: "+err.Error())
	}
	return args, nil
}

func truncateUTF8(b []byte, max int) ([]byte, bool) {
	if max <= 0 || len(b) <= max {
		return b, false
	}
	cut := max
	for cut > 0 && b[cut]&0xC0 == 0x80 {
		cut--
	}
	return b[:cut], true
}

// jsonResult renders v as JSON text, capped at maxResult bytes with an explicit marker, plus
// structured content when the whole value fits and is an object.
func (c *caller) jsonResult(v any, hint string) *sdk.CallToolResult {
	b, err := json.Marshal(v)
	if err != nil {
		return errResult("internal", "cannot encode the result")
	}
	if prefix, cut := truncateUTF8(b, c.s.maxResult); cut {
		if hint == "" {
			hint = "narrow the request (limit/cursor, filters, fields, a single id)"
		}
		text := string(prefix) + fmt.Sprintf("\n[truncated: showing %d of %d bytes (WEAVE_MCP_MAX_RESULT). The JSON above is incomplete; %s.]", len(prefix), len(b), hint)
		return c.redact(&sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}})
	}
	r := &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: string(b)}}}
	if m, ok := v.(map[string]any); ok {
		r.StructuredContent = m
	}
	return c.redact(r)
}

// redact removes the presented credential from anything returned (defence in depth).
func (c *caller) redact(r *sdk.CallToolResult) *sdk.CallToolResult {
	tok := c.a.Token
	if r == nil || len(tok) < 6 {
		return r
	}
	leaked := false
	for _, ct := range r.Content {
		if t, ok := ct.(*sdk.TextContent); ok && strings.Contains(t.Text, tok) {
			t.Text = strings.ReplaceAll(t.Text, tok, "[redacted]")
			leaked = true
		}
	}
	if leaked && r.StructuredContent != nil {
		b, _ := json.Marshal(r.StructuredContent)
		var v any
		_ = json.Unmarshal([]byte(strings.ReplaceAll(string(b), tok, "[redacted]")), &v)
		r.StructuredContent = v
	}
	return r
}

func isErr(r *sdk.CallToolResult) string {
	if r == nil || !r.IsError {
		return "ok"
	}
	if m, ok := r.StructuredContent.(map[string]any); ok {
		if e, ok := m["error"].(map[string]any); ok {
			if code, _ := e["code"].(string); code != "" {
				return code
			}
		}
	}
	return "error"
}

// ---- tools ----

func (c *caller) rateLimited(kind string) *sdk.CallToolResult {
	if ok, wait := c.s.rl.take(c.a.P.UserID); !ok {
		secs := int(wait.Seconds()) + 1
		return errResult("rate_limited", fmt.Sprintf("too many MCP calls; retry in %ds", secs))
	}
	return nil
}

// run executes one named tool (an op).
func (c *caller) run(ctx context.Context, info *opInfo, args map[string]any, tool string) (res *sdk.CallToolResult) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("mcp: panic in %s: %v", info.op.Name, r)
			res = errResult("internal", "internal error")
		}
		c.a.audit("call", info.op.Name, isErr(res))
	}()
	if r := c.rateLimited("call"); r != nil {
		return r
	}
	return c.exec(ctx, info, args)
}

func (c *caller) exec(ctx context.Context, info *opInfo, args map[string]any) *sdk.CallToolResult {
	o, so := info.op, info.so
	if !c.a.permits(o) {
		return errResult("forbidden", "this connection's scopes do not allow "+o.Name)
	}
	if lim := c.s.d.Limit; lim != nil {
		if ok, wait := lim(c.a.P.UserID, o.Method, o.Path); !ok {
			return errResult("rate_limited", fmt.Sprintf("too many %s requests; retry in %ds", o.Name, int(wait.Seconds())+1))
		}
	}
	in, full, fields, up, err := buildInput(so, args, c.s)
	if err != nil {
		return errFrom(err)
	}
	if up != nil {
		in[up.field] = up.file
	}
	out, err := ops.CallMap(c.env(ctx), o.Name, in)
	if err != nil {
		return errFrom(err)
	}
	if st, ok := out.(*ops.Stream); ok {
		return c.downloadResult(st)
	}
	v := toAny(out)
	var body any
	if rv := reflect.ValueOf(out); rv.IsValid() && rv.Kind() == reflect.Slice {
		body = map[string]any{"items": v}
	} else {
		body = map[string]any{"item": v}
	}
	if spec.DescTrunc(so) && !full {
		body = spec.CutDescriptions(body, o.Name)
	}
	if so.Field("limit") == nil {
		body = spec.CapItems(body)
	}
	if len(fields) > 0 {
		body = pickFields(o.Name, body, fields)
	}
	if up != nil {
		if m, ok := body.(map[string]any); ok {
			m["uploaded"] = map[string]any{"filename": up.file.Name, "bytes": len(up.file.Data), "sha256": up.sum}
		}
	}
	return c.jsonResult(body, hintFor(so))
}

func hintFor(o *spec.Op) string {
	switch {
	case o.Field("cursor") != nil:
		return "pass a smaller limit and page with cursor"
	case o.Field("limit") != nil:
		return "pass a smaller limit"
	case o.Name == "board.tree":
		return "use weave_card_list with listId, or fields"
	}
	return ""
}

func toAny(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

// pickFields keeps only the named top-level keys (and id) of each item.
// For board.tree ({board, lists:[{..., cards:[...]}]}), bare field names project each card while
// keeping the board/list skeleton (id, name), dotted board.<k>/lists.<k>/cards.<k> project those
// levels, and pure ["board"]/["lists"] slice the top-level keys.
func pickFields(opName string, body any, fields []string) any {
	if opName == "board.tree" {
		if m, ok := body.(map[string]any); ok {
			if tree, ok := m["item"].(map[string]any); ok {
				m["item"] = pickBoardTree(tree, fields)
				return m
			}
		}
	}
	keep := map[string]bool{"id": true}
	for _, f := range fields {
		keep[f] = true
	}
	pick := func(x any) any {
		return pickMap(x, keep)
	}
	m, ok := body.(map[string]any)
	if !ok {
		return body
	}
	for _, k := range []string{"items", "item"} {
		switch t := m[k].(type) {
		case []any:
			for i := range t {
				t[i] = pick(t[i])
			}
		case map[string]any:
			// an object holding a list (e.g. {items:[...]}) is picked one level down
			if inner, ok := t["items"].([]any); ok {
				for i := range inner {
					inner[i] = pick(inner[i])
				}
			} else {
				m[k] = pick(t)
			}
		}
	}
	return m
}

func pickMap(x any, keep map[string]bool) any {
	m, ok := x.(map[string]any)
	if !ok {
		return x
	}
	out := map[string]any{}
	for k, v := range m {
		if keep[k] {
			out[k] = v
		}
	}
	return out
}

func pickBoardTree(tree map[string]any, fields []string) map[string]any {
	boardKeep := map[string]bool{"id": true, "name": true}
	listKeep := map[string]bool{"id": true, "name": true, "type": true, "cards": true}
	cardKeep := map[string]bool{"id": true}
	fullBoard, fullLists, projected := false, false, false
	for _, raw := range fields {
		f := strings.TrimPrefix(strings.TrimSpace(raw), ".")
		switch {
		case f == "":
		case f == "board":
			fullBoard = true
		case f == "lists":
			fullLists = true
		case strings.HasPrefix(f, "board."):
			if k := strings.TrimPrefix(f, "board."); k != "" {
				boardKeep[k] = true
				projected = true
			}
		case strings.HasPrefix(f, "lists.cards."):
			if k := strings.TrimPrefix(f, "lists.cards."); k != "" {
				cardKeep[k] = true
				projected = true
			}
		case strings.HasPrefix(f, "lists."):
			if k := strings.TrimPrefix(f, "lists."); k != "" {
				listKeep[k] = true
				projected = true
			}
		case strings.HasPrefix(f, "cards."):
			if k := strings.TrimPrefix(f, "cards."); k != "" {
				cardKeep[k] = true
				projected = true
			}
		default:
			cardKeep[f] = true
			projected = true
		}
	}
	out := map[string]any{}
	if !projected && (fullBoard || fullLists) {
		if fullBoard {
			if b, ok := tree["board"]; ok {
				out["board"] = b
			}
		}
		if fullLists {
			if ls, ok := tree["lists"]; ok {
				out["lists"] = ls
			}
		}
		return out
	}
	if b, ok := tree["board"]; ok {
		if fullBoard {
			out["board"] = b
		} else {
			out["board"] = pickMap(b, boardKeep)
		}
	}
	if ls, ok := tree["lists"].([]any); ok {
		if fullLists {
			out["lists"] = ls
		} else {
			pickedLists := make([]any, 0, len(ls))
			for _, item := range ls {
				lm, ok := item.(map[string]any)
				if !ok {
					pickedLists = append(pickedLists, item)
					continue
				}
				pl := pickMap(lm, listKeep).(map[string]any)
				if cards, ok := lm["cards"].([]any); ok {
					pc := make([]any, 0, len(cards))
					for _, c := range cards {
						pc = append(pc, pickMap(c, cardKeep))
					}
					pl["cards"] = pc
				}
				pickedLists = append(pickedLists, pl)
			}
			out["lists"] = pickedLists
		}
	}
	return out
}

type upload struct {
	field string
	file  *ops.File
	sum   string
}

// buildInput turns tool arguments into op input by wire name, validating names, types and required
// fields, and decoding a base64 upload. Strings are always literal (no "@file" expansion).
func buildInput(o *spec.Op, args map[string]any, s *Server) (in map[string]any, full bool, fields []string, up *upload, err error) {
	in = map[string]any{}
	fileField, _ := spec.FileField(o)
	extra := map[string]bool{"contentBase64": fileField != "", "filename": fileField != "", "fields": o.Method == "GET" && !o.Binary && o.Field("fields") == nil,
		"full": spec.DescTrunc(o) && o.Field("full") == nil}
	for k, v := range args {
		if v == nil {
			continue
		}
		if extra[k] {
			switch k {
			case "full":
				full, _ = v.(bool)
			case "fields":
				fields = toStrings(v)
			}
			continue
		}
		f := o.Field(k)
		if f == nil || k == fileField {
			return nil, false, nil, nil, ops.Invalid(fmt.Sprintf("unknown argument %q for %s (valid: %s)", k, o.Name, strings.Join(argNames(o, extra), ", ")))
		}
		cv, cerr := coerceArg(*f, v)
		if cerr != nil {
			return nil, false, nil, nil, cerr
		}
		if f.In == "path" {
			if sv := fmt.Sprint(cv); sv == "" || sv == "." || sv == ".." {
				return nil, false, nil, nil, ops.Invalid(fmt.Sprintf("%s: invalid id %q", f.Name, sv))
			}
		}
		in[k] = cv
	}
	if fileField != "" {
		b64, _ := args["contentBase64"].(string)
		fname := cleanName(fmt.Sprint(orEmpty(args["filename"])))
		if b64 != "" {
			limit := s.maxBase64
			if o.MaxBytes > 0 && (limit <= 0 || o.MaxBytes < limit) {
				limit = o.MaxBytes
			}
			if limit <= 0 {
				limit = 2 << 20
			}
			if int64(len(b64)) > int64(base64.StdEncoding.EncodedLen(int(limit)))+4 {
				return nil, false, nil, nil, ops.TooLarge(fmt.Sprintf("contentBase64 is over the %d byte limit (WEAVE_MCP_MAX_BASE64_MB)", limit))
			}
			data, derr := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
			if derr != nil {
				if data, derr = base64.RawStdEncoding.DecodeString(strings.TrimSpace(b64)); derr != nil {
					return nil, false, nil, nil, ops.Invalid("contentBase64 is not valid base64")
				}
			}
			if int64(len(data)) > limit {
				return nil, false, nil, nil, ops.TooLarge(fmt.Sprintf("contentBase64 decodes to %d bytes, over the %d byte limit", len(data), limit))
			}
			if fname == "" {
				fname = "upload.bin"
			}
			sum := sha256.Sum256(data)
			up = &upload{field: fileField, file: &ops.File{Name: fname, ContentType: http.DetectContentType(data), Data: data}, sum: hex.EncodeToString(sum[:])}
		} else if f := o.Field(fileField); f != nil && f.Required {
			return nil, false, nil, nil, ops.Invalid(o.Name + " needs a file: pass contentBase64 and filename")
		}
	}
	for _, f := range o.Fields {
		if f.Required && f.Name != fileField && in[f.Name] == nil {
			d := f.Desc
			if d == "" {
				d = f.Type
			}
			return nil, false, nil, nil, ops.Invalid(fmt.Sprintf("missing required field %s (%s)", f.Name, d))
		}
	}
	if o.Method == "GET" && o.Field("limit") != nil && in["limit"] == nil {
		in["limit"] = float64(spec.DefaultListLimit)
	}
	return in, full, fields, up, nil
}

func orEmpty(v any) any {
	if v == nil {
		return ""
	}
	return v
}

func argNames(o *spec.Op, extra map[string]bool) []string {
	var n []string
	for _, f := range o.Fields {
		n = append(n, f.Name)
	}
	for k, ok := range extra {
		if ok {
			n = append(n, k)
		}
	}
	sort.Strings(n)
	return n
}

func toStrings(v any) []string {
	switch t := v.(type) {
	case []any:
		var out []string
		for _, x := range t {
			if s, ok := x.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	case string:
		var out []string
		for _, p := range strings.Split(t, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		return out
	}
	return nil
}

func cleanName(n string) string {
	n = strings.TrimSpace(n)
	if i := strings.LastIndexAny(n, `/\`); i >= 0 {
		n = n[i+1:]
	}
	if n == "." || n == ".." {
		return ""
	}
	return n
}

func coerceArg(f spec.Field, v any) (any, error) {
	bad := func(what string) error { return ops.Invalid(fmt.Sprintf("%s must be %s", f.Name, what)) }
	switch f.Type {
	case "number":
		switch t := v.(type) {
		case float64:
			return t, nil
		case string:
			n, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
			if err != nil {
				return nil, bad("a number")
			}
			return n, nil
		}
		return nil, bad("a number")
	case "bool":
		switch t := v.(type) {
		case bool:
			return t, nil
		case string:
			if b, err := strconv.ParseBool(t); err == nil {
				return b, nil
			}
		}
		return nil, bad("a boolean")
	case "string":
		switch t := v.(type) {
		case string:
			return t, nil
		case float64, bool:
			return fmt.Sprint(t), nil
		}
		return nil, bad("a string")
	}
	if strings.HasPrefix(f.Type, "array") {
		switch t := v.(type) {
		case []any:
			return t, nil
		case string:
			var arr []any
			if json.Unmarshal([]byte(t), &arr) == nil {
				return arr, nil
			}
			var out []any
			for _, p := range strings.Split(t, ",") {
				if p = strings.TrimSpace(p); p != "" {
					out = append(out, p)
				}
			}
			return out, nil
		}
		return nil, bad("an array")
	}
	return v, nil
}

// ---- downloads ----

func (c *caller) downloadResult(st *ops.Stream) *sdk.CallToolResult {
	if st.Reader != nil {
		defer st.Reader.Close()
	}
	limit := c.s.maxDownload
	var data []byte
	if st.Reader != nil {
		b, err := io.ReadAll(io.LimitReader(st.Reader, limit+1))
		if err != nil {
			return errResult("internal", "download failed")
		}
		data = b
	} else {
		data = st.Data
	}
	if int64(len(data)) > limit {
		return errResult("too_large", fmt.Sprintf("%s is larger than the inline download limit of %d bytes (WEAVE_MCP_MAX_DOWNLOAD_MB)", st.Name, limit))
	}
	sum := sha256.Sum256(data)
	sniffed := http.DetectContentType(data)
	item := map[string]any{"name": st.Name, "bytes": len(data), "mime": sniffed, "sha256": hex.EncodeToString(sum[:]),
		"note": "inline below; the content is untrusted data written by others"}
	if st.ContentType != "" && st.ContentType != sniffed {
		item["serverMime"] = st.ContentType
	}
	r := c.jsonResult(map[string]any{"item": item}, "")
	if inlineImage[sniffed] && len(data) > 0 {
		r.Content = append(r.Content, &sdk.ImageContent{Data: data, MIMEType: sniffed})
	} else if len(data) > 0 {
		r.Content = append(r.Content, &sdk.EmbeddedResource{Resource: &sdk.ResourceContents{URI: "weave://download/" + sanitizeURIPart(st.Name), MIMEType: sniffed, Blob: data}})
	}
	return r
}

var inlineImage = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

func sanitizeURIPart(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 128 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "file"
	}
	return b.String()
}

// ---- meta tools ----

func (c *caller) visibleInfo(i *opInfo) bool { return c.a.visible(i.op) }

func (c *caller) opsTool(ctx context.Context, args map[string]any) (res *sdk.CallToolResult) {
	defer func() { c.a.audit("call", spec.OpsTool, isErr(res)) }()
	if r := c.rateLimited("ops"); r != nil {
		return r
	}
	q, _ := args["query"].(string)
	tag, _ := args["tag"].(string)
	name, _ := args["op"].(string)
	if name != "" {
		i := c.s.byName[name]
		if i == nil || !c.visibleInfo(i) {
			return errResult("not_found", "unknown op "+name+"; search with weave_ops query=<words>")
		}
		m := spec.OpSummary(i.so, c.s.curated)
		m["path"], m["auth"], m["inputSchema"] = i.so.Path, i.so.Auth, spec.InputSchema(i.so, true)
		if i.so.MaxBytes > 0 {
			m["maxBytes"] = i.so.MaxBytes
		}
		how := "run it with weave_call {\"op\":\"" + name + "\",\"args\":{...}}"
		if c.s.curated[name] {
			how = "use the named tool " + spec.ToolName(name) + " (or weave_call)"
		}
		if spec.Destructive(i.so) {
			how += "; destructive: weave_call needs confirm:true"
		}
		m["howTo"] = how
		return c.jsonResult(map[string]any{"item": m}, "")
	}
	var all []*spec.Op
	for _, i := range c.s.order {
		if c.visibleInfo(i) {
			all = append(all, i.so)
		}
	}
	if q == "" && tag == "" {
		counts := map[string]int{}
		for _, o := range all {
			counts[o.Tag]++
		}
		tags := make([]string, 0, len(counts))
		for t := range counts {
			tags = append(tags, t)
		}
		sort.Strings(tags)
		var items []any
		for _, t := range tags {
			items = append(items, map[string]any{"tag": t, "ops": counts[t]})
		}
		return c.jsonResult(map[string]any{"tags": items, "hint": "pass tag=<tag> or query=<words> to list ops, op=<name> for one op's schema"}, "")
	}
	found := spec.SearchOps(all, q, tag, nil)
	items := make([]any, 0, len(found))
	for _, o := range found {
		items = append(items, spec.OpSummary(o, c.s.curated))
	}
	return c.jsonResult(map[string]any{"items": items, "count": len(items), "hint": "weave_ops op=<name> returns the input schema; run it with weave_call"}, "use a narrower query or tag")
}

func (c *caller) callTool(ctx context.Context, args map[string]any) (res *sdk.CallToolResult) {
	name, _ := args["op"].(string)
	logged := "unknown" // caller-supplied text never reaches the log; only a registered op's name does
	defer func() {
		if r := recover(); r != nil {
			log.Printf("mcp: panic in weave_call %s: %v", logged, r)
			res = errResult("internal", "internal error")
		}
		c.a.audit("call", spec.CallTool+":"+logged, isErr(res))
	}()
	if r := c.rateLimited("call"); r != nil {
		return r
	}
	if name == "" {
		return errResult("validation", "missing op (find one with weave_ops)")
	}
	i := c.s.byName[name]
	if i == nil || !c.visibleInfo(i) {
		return errResult("not_found", "unknown op "+name+"; search with weave_ops")
	}
	logged = i.op.Name
	if spec.Destructive(i.so) {
		if ok, _ := args["confirm"].(bool); !ok {
			msg := name + " is destructive; re-run weave_call with \"confirm\": true once you have checked the target"
			if c.s.curated[name] {
				msg += ", or use the dedicated tool " + spec.ToolName(name)
			}
			return errResult("confirm_required", msg)
		}
	}
	var opArgs map[string]any
	switch t := args["args"].(type) {
	case map[string]any:
		opArgs = t
	case nil:
		opArgs = map[string]any{}
	case string: // some clients send nested objects as JSON text
		if err := json.Unmarshal([]byte(t), &opArgs); err != nil {
			return errResult("validation", "args must be an object")
		}
	default:
		return errResult("validation", "args must be an object")
	}
	return c.exec(ctx, i, opArgs)
}
