package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func (a *App) runGeneric(args []string) int {
	cat := a.catalogNow(false)
	tag := args[0]
	if len(cat.Tag(tag)) == 0 {
		cat = a.catalogNow(true) // the server may know newer tags than our cache
		if len(cat.Tag(tag)) == 0 {
			return a.fail(usageErr(fmt.Sprintf("unknown command %q; run `weave help` (tags: %s)", tag, strings.Join(cat.Tags(), " "))))
		}
	}
	if len(args) == 1 || strings.HasPrefix(args[1], "-") || args[1] == "help" {
		fmt.Fprint(a.Stdout, tagHelp(cat, tag))
		if len(args) == 1 {
			return ExitUsage
		}
		return 0
	}
	verb := args[1]
	o := cat.LookupVerb(tag, verb)
	if o == nil {
		if c2 := a.catalogNow(true); c2.LookupVerb(tag, verb) != nil {
			o = c2.LookupVerb(tag, verb)
		}
	}
	if o == nil {
		var verbs []string
		for _, x := range cat.Tag(tag) {
			verbs = append(verbs, x.Verb())
		}
		return a.fail(usageErr(fmt.Sprintf("unknown command %s %s; verbs: %s", tag, verb, strings.Join(verbs, " "))))
	}
	return a.cmdOp(o, args[2:])
}

func fieldSpecs(o *Op) []FlagSpec {
	var specs []FlagSpec
	for _, f := range o.Fields {
		s := FlagSpec{Name: f.Name, Bool: f.Type == "bool", Multi: strings.HasPrefix(f.Type, "array")}
		if kindOfField(f.Name, o.Tag) != "" && f.Name != "id" && strings.HasSuffix(f.Name, "Id") {
			s.Aliases = append(s.Aliases, strings.TrimSuffix(f.Name, "Id"))
		}
		if f.Name == "assigneeUserId" {
			s.Aliases = append(s.Aliases, "assignee")
		}
		if f.Name == "labelIds" {
			for _, al := range []string{"label", "labels", "label-id"} {
				if o.Field(al) == nil {
					s.Aliases = append(s.Aliases, al)
				}
			}
		}
		for _, al := range fieldAliases[f.Name] {
			if o.Field(al) == nil {
				s.Aliases = append(s.Aliases, al)
			}
		}
		specs = append(specs, s)
	}
	return specs
}

// fieldAliases are the short flag names the workflow shortcuts use (card create --desc/--due), accepted
// by every op that has the long field so create and update read the same: card update --desc @notes.md.
var fieldAliases = map[string][]string{"description": {"desc"}, "dueDate": {"due"}}

func (a *App) cmdOp(o *Op, args []string) int {
	p, err := a.parse(args, fieldSpecs(o))
	if err != nil {
		if ae, ok := err.(*APIError); ok && strings.HasPrefix(ae.Message, "unknown flag") && !a.refreshed {
			// our cached schema may predate a server upgrade: refresh once and retry
			a.refreshed = true
			if o2 := a.catalogNow(true).Get(o.Name); o2 != nil && len(o2.Fields) != len(o.Fields) {
				return a.cmdOp(o2, args)
			}
		}
		return a.fail(err)
	}
	if p.Bool("help") {
		fmt.Fprint(a.Stdout, opHelp(o))
		return 0
	}
	ctx := a.ctx
	vals := map[string]any{}
	// payload: --body JSON / @file / - and --stdin
	if (p.Has("body") && o.Field("body") == nil) || (p.Bool("stdin") && o.Field("stdin") == nil) {
		src := p.Str("body")
		if p.Bool("stdin") && src == "" {
			src = "-"
		}
		raw, err := a.readValue(src)
		if err != nil {
			return a.fail(err)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			return a.failUsage("--body must be a JSON object: " + err.Error())
		}
		for k, v := range m {
			vals[k] = v
		}
	}
	// positional path args fill unset path fields in order
	var pathFields []Field
	for _, f := range o.Fields {
		if f.In == "path" {
			pathFields = append(pathFields, f)
		}
	}
	pi := 0
	raws := map[string]string{}
	for _, f := range o.Fields {
		if p.Has(f.Name) {
			raws[f.Name] = joinMulti(p.All(f.Name))
		}
	}
	for _, pos := range p.Pos {
		for pi < len(pathFields) && (raws[pathFields[pi].Name] != "" || vals[pathFields[pi].Name] != nil) {
			pi++
		}
		if pi >= len(pathFields) {
			return a.failUsage("unexpected argument " + strconv.Quote(pos) + " (see `weave " + o.Tag + " " + o.Verb() + " --help`)")
		}
		raws[pathFields[pi].Name] = pos
		pi++
	}
	// context for name resolution: only resolve WEAVE_PROJECT/WEAVE_BOARD lazily when an op field
	// needs it or explicit --project/--board flags were passed.
	needProject := raws["projectId"] != "" || p.Has("project")
	needBoard := raws["boardId"] != "" || p.Has("board") || (o.Tag == "board" && raws["id"] != "")
	for _, f := range o.Fields {
		raw, ok := raws[f.Name]
		if !ok || f.In == "file" {
			continue
		}
		if f.Name == "labelIds" && strings.HasPrefix(f.Type, "array") {
			if items, err := parseLabelArgs(p.All(f.Name)); err == nil {
				for _, it := range items {
					if !looksLikeID(it) {
						needBoard = true
						break
					}
				}
			}
			continue
		}
		if f.Type != "string" {
			continue
		}
		switch kindOfField(f.Name, o.Tag) {
		case "board":
			needBoard = true
			if !looksLikeID(raw) {
				needProject = true
			}
		case "list", "label", "card":
			if !looksLikeID(raw) {
				needBoard = true
			}
		}
	}
	boardRaw := firstNonEmpty(raws["boardId"], p.Str("board"), os.Getenv("WEAVE_BOARD"))
	if o.Tag == "board" && o.Field("id") != nil {
		if r, ok := raws["id"]; ok {
			boardRaw = r
		}
	}
	if needBoard && !needProject && boardRaw != "" && !looksLikeID(boardRaw) {
		needProject = true
	}
	sc := Scope{}
	var rerr error
	if needProject && o.Tag != "project" {
		if v := firstNonEmpty(raws["projectId"], p.Str("project"), os.Getenv("WEAVE_PROJECT")); v != "" {
			if sc.ProjectID, rerr = a.Resolve(ctx, "project", v, Scope{}); rerr != nil {
				return a.fail(rerr)
			}
			if _, ok := raws["projectId"]; ok {
				raws["projectId"] = sc.ProjectID
			}
		}
	}
	if needBoard && boardRaw != "" {
		if sc.BoardID, rerr = a.Resolve(ctx, "board", boardRaw, Scope{ProjectID: sc.ProjectID}); rerr != nil {
			return a.fail(rerr)
		}
	}
	if o.Tag == "card" && looksLikeID(raws["id"]) {
		sc.CardID = raws["id"]
	}
	for _, f := range o.Fields {
		raw, ok := raws[f.Name]
		if !ok {
			continue
		}
		if f.In == "file" {
			vals[f.Name] = raw
			continue
		}
		if f.Name == "labelIds" && strings.HasPrefix(f.Type, "array") {
			var items []string
			rawVals := p.All(f.Name)
			if len(rawVals) == 1 && strings.HasPrefix(strings.TrimSpace(rawVals[0]), "[") {
				var arr []string
				if err := json.Unmarshal([]byte(rawVals[0]), &arr); err != nil {
					return a.failUsage("invalid --labelIds JSON array: " + err.Error())
				}
				items = arr
			} else {
				var perr error
				items, perr = parseLabelArgs(rawVals)
				if perr != nil {
					return a.fail(perr)
				}
			}
			lsc := sc
			if lsc.BoardID == "" && looksLikeID(raws["listId"]) {
				if li, err := a.Item(ctx, "list.get", Params{"id": raws["listId"]}); err == nil {
					lsc.BoardID = firstStr(li, "boardId")
				}
			}
			resolved := make([]string, 0, len(items))
			for _, it := range items {
				if strings.TrimSpace(it) == "" {
					return a.failUsage("empty --label value (give a label name or id)")
				}
				id, err := a.Resolve(ctx, "label", it, lsc)
				if err != nil {
					return a.fail(err)
				}
				resolved = append(resolved, id)
			}
			vals[f.Name] = resolved
			continue
		}
		if kind := kindOfField(f.Name, o.Tag); kind != "" && f.Type == "string" {
			if f.Name == "boardId" || (f.Name == "id" && o.Tag == "board") {
				raw = sc.BoardID
			} else if kind == "card" && f.Name == "id" && !looksLikeID(raw) {
				id, err := a.Resolve(ctx, "card", raw, sc)
				if err != nil {
					return a.fail(err)
				}
				raw = id
			} else if !(kind == "project" && sc.ProjectID != "" && f.Name == "projectId") {
				id, err := a.Resolve(ctx, kind, raw, sc)
				if err != nil {
					return a.fail(err)
				}
				raw = id
			}
		} else if f.Type == "string" || f.Type == "json" || strings.HasPrefix(f.Type, "array") || f.Type == "number" {
			if raw, err = a.readValueMaybe(raw); err != nil {
				return a.fail(err)
			}
		}
		vals[f.Name] = parseValue(f.Type, raw)
	}
	var files map[string]string
	for _, f := range o.Fields {
		if f.Required && vals[f.Name] == nil {
			return a.failUsage(fmt.Sprintf("missing %s (%s); see `weave %s %s --help`", flagHint(&f), orDash(f.Desc, f.Type), o.Tag, o.Verb()))
		}
		if f.In == "file" {
			if v, ok := vals[f.Name].(string); ok {
				if files == nil {
					files = map[string]string{}
				}
				files[f.Name] = v
				delete(vals, f.Name)
			}
		}
	}
	params := Params(vals)
	if p.Has("cursor") && o.Field("cursor") != nil {
		params["cursor"] = p.Str("cursor")
	}
	if p.Has("limit") && o.Field("limit") != nil && !p.Bool("all") {
		params["limit"] = parseValue("number", p.Str("limit"))
	}
	if isDestructive(o) && !a.Yes && !a.DryRun {
		if !a.stdinTTY() {
			return a.failUsage(fmt.Sprintf("refusing to run destructive op %s without a TTY; pass --yes to confirm", o.Name))
		}
		if !a.confirm(fmt.Sprintf("Run %s %v?", o.Name, redactParams(params))) {
			return a.failUsage("aborted (pass --yes to skip the prompt)")
		}
	}
	limit := 0
	if p.Has("limit") {
		n, err := strconv.Atoi(strings.TrimSpace(p.Str("limit")))
		if err != nil || n < 0 {
			return a.failUsage("--limit needs a non-negative integer")
		}
		limit = n
	}
	outFile := p.Str("output-file")
	all := p.Bool("all")
	if outFile != "" && !all && !(limit > 0 && o.Field("limit") == nil) && !(a.DryRun && o.Method != "GET") {
		return a.streamToFile(ctx, o, params, files, outFile)
	}
	resp, err := a.fetchPaged(ctx, o, params, files, limit, all)
	if err != nil {
		return a.fail(err)
	}
	return a.finish(resp, outFile)
}

func (a *App) streamToFile(ctx context.Context, o *Op, params Params, files map[string]string, outFile string) int {
	var written int64
	stream := func(resp *http.Response) error {
		dir := filepath.Dir(outFile)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return &APIError{Code: "io", Message: err.Error()}
		}
		f, err := os.CreateTemp(dir, ".tmp-*")
		if err != nil {
			return &APIError{Code: "io", Message: err.Error()}
		}
		tmp := f.Name()
		n, cerr := io.Copy(f, resp.Body)
		if cerr == nil {
			cerr = f.Sync()
		}
		if err := f.Close(); cerr == nil {
			cerr = err
		}
		if cerr == nil {
			cerr = os.Chmod(tmp, 0o644)
		}
		if cerr == nil {
			cerr = os.Rename(tmp, outFile)
		}
		if cerr != nil {
			_ = os.Remove(tmp)
			return &APIError{Code: "io", Message: cerr.Error()}
		}
		written = n
		return nil
	}
	if _, err := a.call(ctx, o, params, callOpts{files: files, stream: stream}); err != nil {
		return a.fail(err)
	}
	if err := a.emit(map[string]any{"item": map[string]any{"saved": outFile, "bytes": written}}, nil); err != nil {
		return a.fail(err)
	}
	return 0
}

func joinMulti(v []string) string {
	if len(v) == 1 {
		return v[0]
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func flagHint(f *Field) string {
	if f.In == "path" {
		return "<" + f.Name + "> (or --" + f.Name + ")"
	}
	return "--" + f.Name
}

func orDash(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

// finish writes the response: to --output-file, or to stdout per the output options.
func (a *App) finish(resp *Response, outFile string) int {
	if outFile != "" {
		if err := atomicWrite(outFile, resp.Body, 0o644); err != nil {
			return a.fail(&APIError{Code: "io", Message: err.Error()})
		}
		_ = a.emit(map[string]any{"item": map[string]any{"saved": outFile, "bytes": len(resp.Body)}}, nil)
		return 0
	}
	if resp.Status == 204 || len(resp.Body) == 0 {
		return 0
	}
	if !resp.IsJSON() && a.stdoutTTY() {
		return a.failUsage("binary response; use -o FILE to save it")
	}
	if err := a.emitResponse(resp); err != nil {
		return a.fail(err)
	}
	return 0
}

// ---- pagination ----

func nextCursorOf(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	if in, ok := m["item"].(map[string]any); ok {
		if _, has := in["items"]; has {
			m = in
		}
	}
	for _, k := range []string{"nextCursor", "next_cursor", "cursor", "next"} {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	if pg, ok := m["page"].(map[string]any); ok {
		for _, k := range []string{"nextCursor", "next", "cursor"} {
			if s, ok := pg[k].(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

// fetchPaged calls an op once, or (all=true) follows the server's cursor until exhausted and
// merges every page into one {"items":[...]} response. limit is the page size when the op has a
// `limit` field, otherwise a client-side cap.
func (a *App) fetchPaged(ctx context.Context, o *Op, params Params, files map[string]string, limit int, all bool) (*Response, error) {
	q := make(Params, len(params)+2)
	for k, v := range params {
		q[k] = v
	}
	paged := o.Field("limit") != nil && o.Field("cursor") != nil
	if !all {
		if limit > 0 && o.Field("limit") != nil {
			q["limit"] = float64(limit)
		}
		r, err := a.Call(ctx, o, q, files)
		if err != nil {
			return r, err
		}
		if limit > 0 && o.Field("limit") == nil {
			r = truncateItems(r, limit)
		}
		return r, nil
	}
	if !paged {
		if limit > 0 && o.Field("limit") != nil {
			q["limit"] = float64(limit)
		}
		r, err := a.Call(ctx, o, q, files)
		if err == nil && limit > 0 {
			r = truncateItems(r, limit)
		}
		return r, err
	}
	pageSize := 100
	if limit > 0 && limit < pageSize {
		pageSize = limit
	}
	q["limit"] = float64(pageSize)
	items := []any{}
	seen := map[string]bool{}
	if start, ok := q["cursor"].(string); ok && start != "" {
		seen[start] = true
	}
	var last *Response
	for page := 0; page < 100000; page++ {
		r, err := a.Call(ctx, o, q, files)
		if err != nil {
			return r, err
		}
		last = r
		v := r.JSON()
		items = append(items, itemsOf(v)...)
		next := nextCursorOf(v)
		if next == "" || seen[next] || (limit > 0 && len(items) >= limit) {
			break
		}
		seen[next] = true
		q["cursor"] = next
	}
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	b, _ := json.Marshal(map[string]any{"items": items})
	return &Response{Status: 200, Header: last.Header, Body: b}, nil
}

func truncateItems(r *Response, n int) *Response {
	var m map[string]any
	if json.Unmarshal(r.Body, &m) != nil {
		return r
	}
	if it, ok := m["items"].([]any); ok && len(it) > n {
		m["items"] = it[:n]
		b, _ := json.Marshal(m)
		return &Response{Status: r.Status, Header: r.Header, Body: b}
	}
	return r
}

// ---- value helpers ----

func parseValue(typ, v string) any {
	switch {
	case typ == "bool":
		return v == "true" || v == "1"
	case typ == "number":
		if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return f
		}
		return v
	case typ == "string":
		return v
	case strings.HasPrefix(typ, "array"):
		var j []any
		if json.Unmarshal([]byte(v), &j) == nil {
			return j
		}
		var out []any
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	var j any
	if json.Unmarshal([]byte(v), &j) == nil {
		return j
	}
	return v
}

// readValue reads "-" (stdin) or "@path" (file); anything else is returned as is.
func (a *App) readValue(src string) (string, error) {
	switch {
	case src == "-":
		b, err := io.ReadAll(a.Stdin)
		if err != nil {
			return "", usageErr("reading stdin: " + err.Error())
		}
		return strings.TrimRight(string(b), "\r\n"), nil
	case strings.HasPrefix(src, "@") && len(src) > 1:
		b, err := os.ReadFile(src[1:])
		if err != nil {
			return "", usageErr(err.Error())
		}
		return string(b), nil
	}
	return src, nil
}

// readValueMaybe expands "-" and "@file" but leaves "@name" alone when no such file exists.
func (a *App) readValueMaybe(src string) (string, error) {
	if strings.HasPrefix(src, "@") && len(src) > 1 {
		if _, err := os.Stat(src[1:]); err != nil {
			return src, nil
		}
	}
	return a.readValue(src)
}

// firstVerb returns the leading action of a compound CLI verb: "delete.bulk" -> "delete".
func firstVerb(o *Op) string {
	verb, _, _ := strings.Cut(o.Verb(), ".")
	return verb
}

// destructiveOps lists non-DELETE ops that irreversibly destroy, revoke, detach, reassign, or
// bulk-rewrite state and therefore require confirmation in both the CLI and MCP even when talking
// to a server whose schema predates Op.Destructive.
var destructiveOps = map[string]bool{
	"list.archive":            true,
	"project.reassign":        true,
	"user.deactivate":         true,
	"user.activate":           true,
	"user.relink":             true,
	"user.sessions.revokeAll": true,
	"board.template.apply":    true,
}

func isDestructive(o *Op) bool {
	if o.Method == "GET" {
		return false
	}
	if o.Destructive || o.Method == "DELETE" || destructiveOps[o.Name] {
		return true
	}
	for _, seg := range strings.Split(o.Verb(), ".") {
		switch seg {
		case "clear", "reset", "revoke", "revokeAll", "revoke_others", "rotateKey", "purge", "delete", "deactivate", "relink", "reassign":
			return true
		}
	}
	return false
}

func (a *App) confirm(q string) bool {
	fmt.Fprintf(a.Stderr, "%s [y/N] ", q)
	line, _ := bufio.NewReader(a.Stdin).ReadString('\n')
	line = strings.ToLower(strings.TrimSpace(line))
	return line == "y" || line == "yes"
}

func isSensitiveParam(k string) bool {
	lk := strings.ToLower(k)
	for _, sub := range []string{"secret", "token", "password", "credential", "key"} {
		if strings.Contains(lk, sub) {
			return true
		}
	}
	return false
}

func redactParams(p Params) string {
	var parts []string
	for _, k := range sortedKeys(p) {
		var s string
		if isSensitiveParam(k) {
			s = "[redacted]"
		} else {
			s = scalarString(p[k])
			if r := []rune(s); len(r) > 40 {
				s = string(r[:40]) + "..."
			}
		}
		parts = append(parts, k+"="+s)
	}
	return strings.Join(parts, " ")
}

// ---- help generated from the schema ----

func placeholder(f Field) string {
	switch f.Type {
	case "bool":
		return "true"
	case "number":
		return "1"
	}
	switch strings.ToLower(f.Name) {
	case "name":
		return `"Example"`
	case "text":
		return `"text"`
	}
	return "<" + f.Name + ">"
}

func opHelp(o *Op) string {
	var sb strings.Builder
	var pos []string
	for _, f := range o.Fields {
		if f.In == "path" {
			pos = append(pos, "<"+f.Name+">")
		}
	}
	fmt.Fprintf(&sb, "weave %s %s %s [flags]\n\n%s\n", o.Tag, o.Verb(), strings.Join(pos, " "), o.Summary)
	fmt.Fprintf(&sb, "\nOp: %s   %s %s   auth: %s\n", o.Name, o.Method, o.Path, o.Auth)
	if len(o.Fields) > 0 {
		sb.WriteString("\nFields (flags; path fields may also be positional; a text value may be @FILE or - for stdin):\n")
		for _, f := range o.Fields {
			req := ""
			if f.Required {
				req = " (required)"
			}
			desc := f.Desc
			if als := fieldAliases[f.Name]; len(als) > 0 {
				desc = strings.TrimSpace(desc + " (also --" + strings.Join(als, ", --") + ")")
			}
			fmt.Fprintf(&sb, "  --%-18s %-8s%s %s\n", f.Name, f.Type, req, desc)
		}
	}
	sb.WriteString("\nExample:\n  " + exampleFor(o) + "\n")
	sb.WriteString(globalFlagHelp)
	return sb.String()
}

func exampleFor(o *Op) string {
	parts := []string{"weave", o.Tag, o.Verb()}
	for _, f := range o.Fields {
		if f.In == "path" {
			parts = append(parts, placeholder(f))
		}
	}
	for _, f := range o.Fields {
		if f.Required && f.In != "path" {
			parts = append(parts, "--"+f.Name, placeholder(f))
		}
	}
	return strings.Join(parts, " ")
}

const globalFlagHelp = `
Global flags: --profile NAME  --url U  --token K  --output json|ndjson|table|ids|quiet  --fields a,b.c
  --jq '.item.id'  --limit N --cursor C --all  --dry-run  --yes  --timeout 30s  --body @file.json|-  --stdin
  -o/--output-file PATH   Names work wherever an id is expected: --board "Launch plan" --list Backlog.
`

func tagHelp(cat *Catalog, tag string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "weave %s <verb> ...\n\n", tag)
	for _, o := range cat.Tag(tag) {
		fmt.Fprintf(&sb, "  %-22s %s\n", o.Verb(), o.Summary)
	}
	for _, al := range sortedKeys(verbAliases) {
		if cat.Lookup(tag, al) == nil && cat.Lookup(tag, verbAliases[al]) != nil {
			fmt.Fprintf(&sb, "  %-22s alias of %s\n", al, verbAliases[al])
		}
	}
	sb.WriteString("\nweave " + tag + " <verb> --help for fields and an example.\n")
	return sb.String()
}
