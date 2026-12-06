package notify

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"html/template"
	"log"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/auth"
	"github.com/crueber/weave/internal/ops"
)

type ExportBoardIn struct {
	ID     string `path:"id" desc:"board id"`
	Format string `query:"format" desc:"html (standalone page, default) | pdf (see description)"`
}
type ExportCardIn struct {
	ID     string `path:"id" desc:"card id"`
	Format string `query:"format" desc:"html (standalone page, default) | pdf (see description)"`
}

type exLabel struct{ Name, Color string }
type exTask struct {
	Name         string
	Done         bool
	linkedCardID string
}
type exTaskList struct {
	Name  string
	Tasks []exTask
}
type exComment struct{ User, Text, At string }
type exField struct{ Group, Name, Value string }
type exCard struct {
	ID, Name, Description, Due, ListID, List string
	Closed, DueDone                          bool
	Labels                                   []exLabel
	Members                                  []string
	TaskLists                                []exTaskList
	Comments                                 []exComment
	Attachments                              []string
	Fields                                   []exField
}
type exList struct {
	Name  string
	Cards []*exCard
}
type exDoc struct {
	Title, Project, Board, Kind string
	Generated                   string
	Print                       bool
	PrintJS                     template.JS
	Lists                       []exList
	Cards                       []*exCard // single-card export
}

// printJS is the only script in an export (the print button). Exports must not need external files
// because they are also saved and opened offline, so it is inline; the page that serves it inline
// allows exactly this script by hash (see serveExport).
const printJS = template.JS(`document.getElementById("weave-print").addEventListener("click",function(){window.print()})`)

// exportCSP is the policy for an export shown in the browser: no network, only the print script.
func exportCSP() string {
	h := sha256.Sum256([]byte(printJS))
	return "default-src 'none'; style-src 'unsafe-inline'; script-src 'sha256-" + base64.StdEncoding.EncodeToString(h[:]) +
		"'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'; sandbox allow-scripts allow-modals"
}

var slugRe = regexp.MustCompile(`[^a-zA-Z0-9]+`)

func slug(s string) string {
	s = strings.Trim(slugRe.ReplaceAllString(s, "-"), "-")
	if s == "" {
		return "export"
	}
	if len(s) > 60 {
		s = s[:60]
	}
	return s
}

// loadCards loads the cards placed on boardID (only cardID when not empty) with labels, members, tasks, comments,
// attachments and custom fields, as seen on that board: its columns, its card order and only the labels shown on it
// (db.LabelOnBoard). Every query is scoped by the placement alias p, so a card is loaded once per board.
func loadCards(e *ops.Env, boardID, cardID string) ([]*exCard, error) {
	where, args := "p.board_id=?", []any{boardID}
	mainWhere := where
	pJoin, cWhere := "", where
	if cardID != "" {
		where += " AND p.card_id=?"
		mainWhere = where
		cWhere = where
		args = append(args, cardID)
	} else {
		// archived/trashed lists are not part of an export of the live board
		mainWhere = where + " AND l.type NOT IN ('archive','trash')"
		pJoin = " JOIN lists pl ON pl.id=p.list_id"
		cWhere = where + " AND pl.type NOT IN ('archive','trash')"
	}
	rows, err := e.DB.QueryContext(e.Ctx, `SELECT c.id,c.name,COALESCE(c.description,''),COALESCE(c.due_date,''),COALESCE(c.is_due_completed,0),c.is_closed,l.id,COALESCE(l.name,l.type)
	 FROM card_placements p JOIN cards c ON c.id=p.card_id JOIN lists l ON l.id=p.list_id WHERE c.is_draft=0 AND c.is_template=0 AND `+mainWhere+` ORDER BY l.position, p.position`, args...)
	if err != nil {
		return nil, err
	}
	var cards []*exCard
	byID := map[string]*exCard{}
	for rows.Next() {
		c := &exCard{}
		if err := rows.Scan(&c.ID, &c.Name, &c.Description, &c.Due, &c.DueDone, &c.Closed, &c.ListID, &c.List); err != nil {
			rows.Close()
			return nil, err
		}
		cards = append(cards, c)
		byID[c.ID] = c
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if len(cards) == 0 {
		return cards, nil
	}
	query := func(q string, fn func(scan func(...any) error) error) error {
		rs, err := e.DB.QueryContext(e.Ctx, q, args...)
		if err != nil {
			return err
		}
		defer rs.Close()
		for rs.Next() {
			if err := fn(rs.Scan); err != nil {
				return err
			}
		}
		return rs.Err()
	}
	if err := query(`SELECT cl.card_id,COALESCE(l.name,''),l.color FROM card_labels cl JOIN labels l ON l.id=cl.label_id JOIN card_placements p ON p.card_id=cl.card_id`+pJoin+` WHERE `+cWhere+` AND `+db.LabelOnBoard("l", "p.board_id")+` ORDER BY l.position`, func(s func(...any) error) error {
		var id string
		var l exLabel
		if err := s(&id, &l.Name, &l.Color); err != nil {
			return err
		}
		if c := byID[id]; c != nil {
			c.Labels = append(c.Labels, l)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	publicViewer := !authz.IsBoardMember(e, boardID)
	if err := query(`SELECT m.card_id,u.name,COALESCE(u.is_agent,0),COALESCE(u.public_name_mode,'default'),COALESCE(u.public_display_name,'') FROM card_memberships m JOIN users u ON u.id=m.user_id JOIN card_placements p ON p.card_id=m.card_id`+pJoin+` WHERE `+cWhere+` ORDER BY u.name`, func(s func(...any) error) error {
		var id, n, mode, alias string
		var isAgent bool
		if err := s(&id, &n, &isAgent, &mode, &alias); err != nil {
			return err
		}
		if publicViewer && !isAgent {
			n, _ = auth.PublicIdentity(n, mode, alias)
		}
		if c := byID[id]; c != nil {
			c.Members = append(c.Members, n)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	type tlref struct {
		c *exCard
		i int
	}
	tls := map[string]tlref{}
	if err := query(`SELECT tl.id,tl.card_id,tl.name FROM task_lists tl JOIN card_placements p ON p.card_id=tl.card_id`+pJoin+` WHERE `+cWhere+` ORDER BY tl.position`, func(s func(...any) error) error {
		var id, cid, n string
		if err := s(&id, &cid, &n); err != nil {
			return err
		}
		if c := byID[cid]; c != nil {
			c.TaskLists = append(c.TaskLists, exTaskList{Name: n})
			tls[id] = tlref{c, len(c.TaskLists) - 1}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	var linkedIDs []string
	seenLinked := map[string]bool{}
	if err := query(`SELECT t.task_list_id,t.name,t.is_completed,COALESCE(t.linked_card_id,'') FROM tasks t JOIN task_lists tl ON tl.id=t.task_list_id JOIN card_placements p ON p.card_id=tl.card_id`+pJoin+` WHERE `+cWhere+` ORDER BY t.position`, func(s func(...any) error) error {
		var id string
		var t exTask
		if err := s(&id, &t.Name, &t.Done, &t.linkedCardID); err != nil {
			return err
		}
		if r, ok := tls[id]; ok {
			r.c.TaskLists[r.i].Tasks = append(r.c.TaskLists[r.i].Tasks, t)
			if t.linkedCardID != "" && !seenLinked[t.linkedCardID] {
				seenLinked[t.linkedCardID] = true
				linkedIDs = append(linkedIDs, t.linkedCardID)
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(linkedIDs) > 0 {
		vis := authz.CardAccesses(e, linkedIDs, "")
		for _, c := range cards {
			for i := range c.TaskLists {
				for j := range c.TaskLists[i].Tasks {
					lid := c.TaskLists[i].Tasks[j].linkedCardID
					if lid == "" {
						continue
					}
					if a, ok := vis[lid]; !ok || a.Level < authz.View {
						c.TaskLists[i].Tasks[j].Name = "Linked card"
					}
				}
			}
		}
	}
	if err := query(`SELECT m.card_id,COALESCE(u.name,''),COALESCE(u.is_agent,0),COALESCE(u.public_name_mode,'default'),COALESCE(u.public_display_name,''),m.text,m.created_at FROM comments m LEFT JOIN users u ON u.id=m.user_id JOIN card_placements p ON p.card_id=m.card_id`+pJoin+` WHERE `+cWhere+` ORDER BY m.created_at`, func(s func(...any) error) error {
		var id, mode, alias string
		var isAgent bool
		var cm exComment
		if err := s(&id, &cm.User, &isAgent, &mode, &alias, &cm.Text, &cm.At); err != nil {
			return err
		}
		if cm.User == "" {
			cm.User = "Unknown"
		} else if publicViewer && !isAgent {
			cm.User, _ = auth.PublicIdentity(cm.User, mode, alias)
		}
		if c := byID[id]; c != nil {
			c.Comments = append(c.Comments, cm)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if err := query(`SELECT a.card_id,a.name,COALESCE(a.url,'') FROM attachments a JOIN card_placements p ON p.card_id=a.card_id`+pJoin+` WHERE `+cWhere+` ORDER BY a.created_at`, func(s func(...any) error) error {
		var id, n, u string
		if err := s(&id, &n, &u); err != nil {
			return err
		}
		if c := byID[id]; c != nil {
			if u != "" {
				n += " (" + u + ")"
			}
			c.Attachments = append(c.Attachments, n)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if err := query(`SELECT v.card_id,COALESCE(g.name,bg.name,''),f.name,COALESCE(v.content,'') FROM custom_field_values v JOIN custom_fields f ON f.id=v.field_id LEFT JOIN custom_field_groups g ON g.id=v.group_id LEFT JOIN base_custom_field_groups bg ON bg.id=g.base_group_id JOIN card_placements p ON p.card_id=v.card_id`+pJoin+` WHERE `+cWhere+` AND (COALESCE(g.board_id,f.board_id) IS NULL OR COALESCE(g.board_id,f.board_id)=p.board_id) ORDER BY (f.group_id IS NULL) DESC,COALESCE(g.position,0),f.position`, func(s func(...any) error) error {
		var id string
		var f exField
		if err := s(&id, &f.Group, &f.Name, &f.Value); err != nil {
			return err
		}
		if c := byID[id]; c != nil && f.Value != "" {
			c.Fields = append(c.Fields, f)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return cards, nil
}

var exportTpl = template.Must(template.New("export").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}}</title>
<style>
:root{color-scheme:light}
body{font:14px/1.5 system-ui,-apple-system,"Segoe UI",sans-serif;color:#1d2433;margin:0;padding:24px;background:#fff}
h1{font-size:24px;margin:0 0 4px}h2{font-size:18px;margin:28px 0 10px;padding-bottom:4px;border-bottom:2px solid #d5dbe6}
h3{font-size:15px;margin:0 0 4px}.meta{color:#5b6579;font-size:12px}
.card{border:1px solid #d5dbe6;border-radius:6px;padding:10px 12px;margin:10px 0;break-inside:avoid;page-break-inside:avoid}
.card.closed h3{text-decoration:line-through;color:#5b6579}
.desc{white-space:pre-wrap;margin:6px 0}.label{display:inline-block;padding:0 8px;border-radius:10px;background:#e8ecf4;font-size:11px;margin-right:4px}
ul.tasks{list-style:none;margin:4px 0;padding-left:0}ul.tasks li:before{content:"\2610  "}ul.tasks li.done:before{content:"\2611  "}ul.tasks li.done{color:#5b6579;text-decoration:line-through}
.comment{border-left:3px solid #d5dbe6;padding:2px 8px;margin:6px 0}.comment .who{font-size:12px;color:#5b6579}
dl{margin:6px 0}dt{font-weight:600;float:left;margin-right:6px}dd{margin:0}
.noprint{margin-bottom:16px}.noprint button{font:inherit;padding:6px 12px}
@page{size:A4;margin:14mm}
@media print{.noprint{display:none}body{padding:0}h2{break-after:avoid}}
</style></head><body>
{{if .Print}}<div class="noprint"><button id="weave-print">Print / Save as PDF</button></div><script>{{.PrintJS}}</script>{{end}}
<h1>{{.Title}}</h1>
<div class="meta">{{if .Project}}Project: {{.Project}} &middot; {{end}}{{if .Board}}Board: {{.Board}} &middot; {{end}}Exported {{.Generated}}</div>
{{define "card"}}<div class="card{{if .Closed}} closed{{end}}"><h3>{{.Name}}</h3>
<div class="meta">{{.List}}{{if .Due}} &middot; Due {{.Due}}{{if .DueDone}} (done){{end}}{{end}}{{if .Members}} &middot; Members: {{range $i,$m := .Members}}{{if $i}}, {{end}}{{$m}}{{end}}{{end}}</div>
{{if .Labels}}<div>{{range .Labels}}<span class="label">{{if .Name}}{{.Name}}{{else}}{{.Color}}{{end}}</span>{{end}}</div>{{end}}
{{if .Description}}<div class="desc">{{.Description}}</div>{{end}}
{{range .TaskLists}}<div><strong>{{.Name}}</strong><ul class="tasks">{{range .Tasks}}<li{{if .Done}} class="done"{{end}}>{{.Name}}</li>{{end}}</ul></div>{{end}}
{{if .Fields}}<dl>{{range .Fields}}<dt>{{if .Group}}{{.Group}} / {{end}}{{.Name}}:</dt><dd>{{.Value}}</dd><br>{{end}}</dl>{{end}}
{{if .Attachments}}<div class="meta">Attachments: {{range $i,$a := .Attachments}}{{if $i}}, {{end}}{{$a}}{{end}}</div>{{end}}
{{range .Comments}}<div class="comment"><div class="who">{{.User}} &middot; {{.At}}</div><div class="desc">{{.Text}}</div></div>{{end}}
</div>{{end}}
{{range .Lists}}<h2>{{.Name}} <span class="meta">({{len .Cards}})</span></h2>{{range .Cards}}{{template "card" .}}{{end}}{{end}}
{{range .Cards}}{{template "card" .}}{{end}}
</body></html>`))

// PDFCommand, when non-empty (env WEAVE_PDF_CMD, e.g. "wkhtmltopdf -q - -"), renders the HTML
// to a real PDF: HTML on stdin, PDF on stdout.
func pdfCommand() string { return os.Getenv("WEAVE_PDF_CMD") }

func finish(ctx context.Context, doc exDoc, format, base string) (*ops.Stream, error) {
	switch format {
	case "", "html", "pdf":
	default:
		return nil, ops.Invalid("format must be html or pdf")
	}
	doc.Print = format == "pdf"
	doc.PrintJS = printJS
	doc.Generated = time.Now().UTC().Format("2006-01-02 15:04 UTC")
	var buf bytes.Buffer
	if err := exportTpl.Execute(&buf, doc); err != nil {
		return nil, err
	}
	if format == "pdf" {
		if cmd := strings.Fields(pdfCommand()); len(cmd) > 0 {
			pctx, cancel := context.WithTimeout(ctx, 60*time.Second)
			defer cancel()
			c := exec.CommandContext(pctx, cmd[0], cmd[1:]...)
			c.Stdin = bytes.NewReader(buf.Bytes())
			var out, stderr bytes.Buffer
			c.Stdout = &out
			c.Stderr = &stderr
			if err := c.Run(); err == nil && bytes.HasPrefix(out.Bytes(), []byte("%PDF")) {
				return &ops.Stream{Name: base + ".pdf", ContentType: "application/pdf", Data: out.Bytes()}, nil
			} else {
				log.Printf("notify: pdf export command failed: %v (%s)", err, strings.TrimSpace(stderr.String()))
			}
			// engine failed: fall through to print-optimised HTML
		}
		// No PDF engine available: print-optimised HTML (use the browser's "Save as PDF").
		return &ops.Stream{Name: base + ".print.html", ContentType: "text/html; charset=utf-8", Data: buf.Bytes()}, nil
	}
	return &ops.Stream{Name: base + ".html", ContentType: "text/html; charset=utf-8", Data: buf.Bytes()}, nil
}

func init() {
	ops.Register(ops.Op{Name: "export.board", Summary: "Export a board as standalone HTML, or print-optimised HTML / PDF (PDF only with WEAVE_PDF_CMD; otherwise print-ready HTML to save as PDF from the browser)", Method: "GET", Path: "/export/boards/{id}", Binary: true, UI: "GET /export/boards/{id}"},
		func(e *ops.Env, in ExportBoardIn) (*ops.Stream, error) {
			if err := authz.RequireBoard(e, in.ID, authz.View); err != nil {
				return nil, err
			}
			doc := exDoc{Kind: "board"}
			if err := e.DB.QueryRowContext(e.Ctx, `SELECT b.name,p.name FROM boards b JOIN projects p ON p.id=b.project_id WHERE b.id=?`, in.ID).Scan(&doc.Board, &doc.Project); err != nil {
				return nil, ops.NotFound("board")
			}
			doc.Title = doc.Board
			cards, err := loadCards(e, in.ID, "")
			if err != nil {
				return nil, err
			}
			idx := map[string]int{}
			for _, c := range cards {
				i, ok := idx[c.ListID]
				if !ok {
					i = len(doc.Lists)
					idx[c.ListID] = i
					doc.Lists = append(doc.Lists, exList{Name: c.List})
				}
				doc.Lists[i].Cards = append(doc.Lists[i].Cards, c)
			}
			return finish(e.Ctx, doc, in.Format, slug(doc.Board))
		})
	ops.Register(ops.Op{Name: "export.card", Summary: "Export a card as standalone HTML, or print-optimised HTML / PDF (see export.board)", Method: "GET", Path: "/export/cards/{id}", Binary: true, UI: "GET /export/cards/{id}"},
		func(e *ops.Env, in ExportCardIn) (*ops.Stream, error) {
			board, err := authz.RequireCard(e, in.ID, authz.View)
			if err != nil {
				return nil, err
			}
			doc := exDoc{Kind: "card"}
			_ = e.DB.QueryRowContext(e.Ctx, `SELECT b.name,p.name FROM boards b JOIN projects p ON p.id=b.project_id WHERE b.id=?`, board).Scan(&doc.Board, &doc.Project)
			cards, err := loadCards(e, board, in.ID) // as seen on the context board
			if err != nil || len(cards) == 0 {
				return nil, ops.NotFound("card")
			}
			doc.Cards, doc.Title = cards, cards[0].Name
			return finish(e.Ctx, doc, in.Format, slug(cards[0].Name))
		})
}
