package cards

import (
	"fmt"
	"html/template"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/crueber/weave/internal/config"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/auth"
	"github.com/crueber/weave/internal/domain/projects"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/web"
)

type pubCardLabel struct {
	Name, Color, Pattern, Icon string
}

type pubCardMember struct {
	ID      string
	Name    string
	IsAgent bool
	Anon    bool
}

type pubCardTask struct {
	Name         string
	IsCompleted  bool
	linkedCardID string
}

type pubCardTaskList struct {
	Name  string
	Tasks []pubCardTask
}

type pubCardField struct {
	Group, Name, Value string
}

type pubCardComment struct {
	AuthorID   string
	AuthorName string
	AuthorAnon bool
	IsAgent    bool
	BodyHTML   template.HTML
	CreatedAt  string
}

type pubCardAttachment struct {
	ID           string
	Name         string
	Type         string // file | link
	URL          string
	IsImage      bool
	ThumbnailURL string
	DownloadURL  string
}

type publicCardData struct {
	Project     projects.PublicProject
	BasePrefix  string
	BoardID     string
	BoardName   string
	ListName    string
	CardID      string
	Name        string
	IsClosed    bool
	IsArchived  bool
	StartDate   string
	DueDate     string
	DueDone     bool
	ClosedAt    string
	CoverURL    string
	Labels      []pubCardLabel
	Members     []pubCardMember
	Full        bool
	DescHTML    template.HTML
	Location    string
	TaskLists   []pubCardTaskList
	Fields      []pubCardField
	Comments    []pubCardComment
	Attachments []pubCardAttachment
	InModal     bool
}

var pubMentionRe = regexp.MustCompile(`@\[([^\]]+)\]\([^)]+\)`)

func init() {
	reg := func(suffix string, h func(*web.Ctx, bool) error) {
		web.RoutePublic("GET /public/projects/{token}/boards/{boardId}/cards/{cardId}"+suffix, func(c *web.Ctx) error { return h(c, false) })
		web.RoutePublic("GET /p/{slug}/boards/{boardId}/cards/{cardId}"+suffix, func(c *web.Ctx) error { return h(c, true) })
	}
	reg("", publicProjectCardSheet)
	reg("/cover", publicProjectCardCover)
	reg("/attachments/{attId}/{kind}", publicProjectCardAttachment)
}

type verifiedPublicCard struct {
	proj       projects.PublicProject
	boardID    string
	boardName  string
	listName   string
	listType   string
	cardID     string
	name       string
	desc       string
	isClosed   bool
	startDate  string
	dueDate    string
	dueDone    bool
	closedAt   string
	coverAttID string
	locName    string
}

func resolvePublicCard(c *web.Ctx, bySlug bool) (verifiedPublicCard, error) {
	ref := c.R.PathValue("token")
	if bySlug {
		ref = c.R.PathValue("slug")
	}
	p, err := projects.ResolvePublic(c.Env.Ctx, c.Env.DB, ref, bySlug)
	if err != nil {
		return verifiedPublicCard{}, err
	}
	boardID := strings.TrimSpace(c.R.PathValue("boardId"))
	cardID := strings.TrimSpace(c.R.PathValue("cardId"))
	if boardID == "" || cardID == "" {
		return verifiedPublicCard{}, ops.NotFound("card")
	}
	var vc verifiedPublicCard
	vc.proj = p
	err = c.Env.DB.QueryRowContext(c.Env.Ctx, `SELECT b.id, b.name, COALESCE(l.name, l.type), l.type,
		c.id, c.name, COALESCE(c.description,''), c.is_closed, COALESCE(c.start_date,''), COALESCE(c.due_date,''), COALESCE(c.is_due_completed,0),
		COALESCE(c.closed_at,''), COALESCE(c.cover_attachment_id,''), COALESCE(c.location_name,'')
		FROM card_placements cp
		JOIN boards b ON b.id=cp.board_id
		JOIN lists l ON l.id=cp.list_id
		JOIN cards c ON c.id=cp.card_id
		WHERE cp.card_id=? AND cp.board_id=? AND b.project_id=? AND b.is_template=0 AND COALESCE(b.public_excluded,0)=0
		AND c.is_draft=0 AND c.is_template=0 AND l.type IN ('active','closed','archive')`,
		cardID, boardID, p.ID).Scan(
		&vc.boardID, &vc.boardName, &vc.listName, &vc.listType,
		&vc.cardID, &vc.name, &vc.desc, &vc.isClosed, &vc.startDate, &vc.dueDate, &vc.dueDone,
		&vc.closedAt, &vc.coverAttID, &vc.locName)
	if err != nil {
		return verifiedPublicCard{}, ops.NotFound("card")
	}
	return vc, nil
}

func publicProjectCardSheet(c *web.Ctx, bySlug bool) error {
	vc, err := resolvePublicCard(c, bySlug)
	if err != nil {
		return err
	}
	full := vc.proj.PublicLevel == projects.PublicLevelFull
	d := publicCardData{
		Project:    vc.proj,
		BasePrefix: vc.proj.BasePrefix,
		BoardID:    vc.boardID,
		BoardName:  vc.boardName,
		ListName:   vc.listName,
		CardID:     vc.cardID,
		Name:       vc.name,
		IsClosed:   vc.isClosed,
		IsArchived: vc.listType == "archive",
		StartDate:  vc.startDate,
		DueDate:    vc.dueDate,
		DueDone:    vc.dueDone,
		ClosedAt:   vc.closedAt,
		Full:       full,
		InModal:    c.IsHTMX(),
	}
	if vc.coverAttID != "" {
		d.CoverURL = fmt.Sprintf("%s/boards/%s/cards/%s/cover", vc.proj.BasePrefix, vc.boardID, vc.cardID)
	}

	// Board-scoped labels (both summary and full levels).
	if lrows, err := c.Env.DB.QueryContext(c.Env.Ctx, `SELECT COALESCE(l.name,''), l.color, l.pattern, l.icon
		FROM card_labels cl JOIN labels l ON l.id=cl.label_id
		WHERE cl.card_id=? AND `+db.LabelOnBoard("l", "?")+` ORDER BY l.position, l.id`, vc.cardID, vc.boardID); err == nil {
		for lrows.Next() {
			var lb pubCardLabel
			if lrows.Scan(&lb.Name, &lb.Color, &lb.Pattern, &lb.Icon) == nil {
				d.Labels = append(d.Labels, lb)
			}
		}
		lrows.Close()
	}

	// Card members respecting each user's public display privacy preference.
	if mrows, err := c.Env.DB.QueryContext(c.Env.Ctx, `SELECT u.id, u.name, u.is_agent, COALESCE(u.public_name_mode,'default'), COALESCE(u.public_display_name,'')
		FROM card_memberships cm JOIN users u ON u.id=cm.user_id WHERE cm.card_id=? ORDER BY u.name, u.id`, vc.cardID); err == nil {
		for mrows.Next() {
			var m pubCardMember
			var mode, alias string
			if mrows.Scan(&m.ID, &m.Name, &m.IsAgent, &mode, &alias) == nil {
				if !m.IsAgent {
					shown, anon := auth.PublicIdentity(m.Name, mode, alias)
					m.Name, m.Anon = shown, anon
					if anon {
						m.ID = ""
					}
				}
				d.Members = append(d.Members, m)
			}
		}
		mrows.Close()
	}

	if full {
		if strings.TrimSpace(vc.desc) != "" {
			d.DescHTML = RenderMarkdown(vc.desc)
		}
		d.Location = vc.locName

		// Read-only checklists / tasks
		if tlrows, err := c.Env.DB.QueryContext(c.Env.Ctx, `SELECT id, name FROM task_lists WHERE card_id=? ORDER BY position, id`, vc.cardID); err == nil {
			var tlIDs []string
			tlByID := map[string]int{}
			for tlrows.Next() {
				var id, name string
				if tlrows.Scan(&id, &name) == nil {
					tlByID[id] = len(d.TaskLists)
					tlIDs = append(tlIDs, id)
					d.TaskLists = append(d.TaskLists, pubCardTaskList{Name: name})
				}
			}
			tlrows.Close()
			if len(tlIDs) > 0 {
				args := make([]any, len(tlIDs))
				for i, id := range tlIDs {
					args[i] = id
				}
				if trows, err := c.Env.DB.QueryContext(c.Env.Ctx, `SELECT task_list_id, name, is_completed, COALESCE(linked_card_id, '') FROM tasks WHERE task_list_id IN (`+inPlaceholders(len(tlIDs))+`) ORDER BY position, id`, args...); err == nil {
					var linkedIDs []string
					seenLinked := map[string]bool{}
					for trows.Next() {
						var tid string
						var tk pubCardTask
						if trows.Scan(&tid, &tk.Name, &tk.IsCompleted, &tk.linkedCardID) == nil {
							if idx, ok := tlByID[tid]; ok {
								d.TaskLists[idx].Tasks = append(d.TaskLists[idx].Tasks, tk)
								if tk.linkedCardID != "" && !seenLinked[tk.linkedCardID] {
									seenLinked[tk.linkedCardID] = true
									linkedIDs = append(linkedIDs, tk.linkedCardID)
								}
							}
						}
					}
					trows.Close()
					if len(linkedIDs) > 0 {
						vArgs := make([]any, 0, len(linkedIDs)+1)
						for _, id := range linkedIDs {
							vArgs = append(vArgs, id)
						}
						vArgs = append(vArgs, vc.proj.ID)
						visible := map[string]bool{}
						if vrows, err := c.Env.DB.QueryContext(c.Env.Ctx, `SELECT DISTINCT p.card_id
							FROM card_placements p
							JOIN boards b ON b.id=p.board_id
							JOIN lists l ON l.id=p.list_id
							JOIN cards c ON c.id=p.card_id
							WHERE p.card_id IN (`+inPlaceholders(len(linkedIDs))+`) AND b.project_id=?
							AND COALESCE(b.public_excluded,0)=0 AND b.is_template=0
							AND c.is_draft=0 AND c.is_template=0 AND l.type IN ('active','closed','archive')`, vArgs...); err == nil {
							for vrows.Next() {
								var cid string
								if vrows.Scan(&cid) == nil {
									visible[cid] = true
								}
							}
							vrows.Close()
						}
						for i := range d.TaskLists {
							for j := range d.TaskLists[i].Tasks {
								lid := d.TaskLists[i].Tasks[j].linkedCardID
								if lid != "" && !visible[lid] {
									d.TaskLists[i].Tasks[j].Name = "Linked card"
								}
							}
						}
					}
				}
			}
		}

		// Read-only custom fields (strictly scoped to card-owned groups or this shown board's board-wide groups)
		if frows, err := c.Env.DB.QueryContext(c.Env.Ctx, `SELECT COALESCE(g.name, bg.name, ''), COALESCE(f.name, ''), COALESCE(v.content, '')
			FROM custom_field_values v
			JOIN card_placements p ON p.card_id=v.card_id AND p.board_id=?
			JOIN custom_fields f ON f.id=v.field_id
			LEFT JOIN custom_field_groups g ON g.id=v.group_id
			LEFT JOIN base_custom_field_groups bg ON bg.id=g.base_group_id
			WHERE v.card_id=? AND (COALESCE(g.board_id, f.board_id)=p.board_id OR (g.id IS NOT NULL AND g.card_id=v.card_id)) AND COALESCE(v.content,'')<>''
			ORDER BY (f.group_id IS NULL) DESC, COALESCE(g.board_id, f.board_id) IS NULL, COALESCE(g.position, 0), f.position, v.row_id, v.id`, vc.boardID, vc.cardID); err != nil {
			log.Printf("cards: public card custom fields query failed (card=%s board=%s): %v", vc.cardID, vc.boardID, err)
		} else {
			for frows.Next() {
				var cf pubCardField
				if frows.Scan(&cf.Group, &cf.Name, &cf.Value) == nil {
					d.Fields = append(d.Fields, cf)
				}
			}
			if rerr := frows.Err(); rerr != nil {
				log.Printf("cards: public card custom fields scan failed (card=%s board=%s): %v", vc.cardID, vc.boardID, rerr)
			}
			frows.Close()
		}

		// Read-only comments (respecting author privacy mode, mentions sanitized, zero emails)
		if crows, err := c.Env.DB.QueryContext(c.Env.Ctx, `SELECT COALESCE(u.id,''), COALESCE(u.name,'Deleted user'), COALESCE(u.is_agent,0),
			COALESCE(u.public_name_mode,'default'), COALESCE(u.public_display_name,''), co.text, co.created_at
			FROM comments co LEFT JOIN users u ON u.id=co.user_id
			WHERE co.card_id=? ORDER BY co.created_at ASC, co.id ASC LIMIT 200`, vc.cardID); err == nil {
			for crows.Next() {
				var cm pubCardComment
				var mode, alias, rawText string
				if crows.Scan(&cm.AuthorID, &cm.AuthorName, &cm.IsAgent, &mode, &alias, &rawText, &cm.CreatedAt) == nil {
					if !cm.IsAgent {
						shown, anon := auth.PublicIdentity(cm.AuthorName, mode, alias)
						cm.AuthorName, cm.AuthorAnon = shown, anon
						if anon {
							cm.AuthorID = ""
						}
					}
					cleanText := pubMentionRe.ReplaceAllString(rawText, "@$1")
					cm.BodyHTML = RenderMarkdown(cleanText)
					d.Comments = append(d.Comments, cm)
				}
			}
			crows.Close()
		}

		// Read-only attachments (scoped strictly to this card/board/project)
		if arows, err := c.Env.DB.QueryContext(c.Env.Ctx, `SELECT id, name, type, COALESCE(url,''), COALESCE(is_image,0)
			FROM attachments WHERE card_id=? ORDER BY created_at DESC, id DESC LIMIT 200`, vc.cardID); err == nil {
			for arows.Next() {
				var a pubCardAttachment
				if arows.Scan(&a.ID, &a.Name, &a.Type, &a.URL, &a.IsImage) == nil {
					if a.Type == "link" {
						if u, err := url.Parse(a.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") {
							a.URL = ""
						}
					} else {
						attBase := fmt.Sprintf("%s/boards/%s/cards/%s/attachments/%s", vc.proj.BasePrefix, vc.boardID, vc.cardID, a.ID)
						a.DownloadURL = attBase + "/download"
						if a.IsImage {
							a.ThumbnailURL = attBase + "/thumbnail"
						}
					}
					d.Attachments = append(d.Attachments, a)
				}
			}
			arows.Close()
		}
	}

	c.W.Header().Set("Cache-Control", "no-store")
	if c.IsHTMX() {
		return c.RenderBlock("cards_public_sheet.html", "cards_public_modal", d)
	}
	return c.Render("cards_public_sheet.html", d)
}

func publicProjectCardCover(c *web.Ctx, bySlug bool) error {
	vc, err := resolvePublicCard(c, bySlug)
	if err != nil {
		return err
	}
	if vc.coverAttID == "" {
		return ops.NotFound("cover")
	}
	return servePublicAttachmentFile(c, vc.cardID, vc.coverAttID, true)
}

func publicProjectCardAttachment(c *web.Ctx, bySlug bool) error {
	vc, err := resolvePublicCard(c, bySlug)
	if err != nil {
		return err
	}
	if vc.proj.PublicLevel != projects.PublicLevelFull {
		return ops.NotFound("attachment")
	}
	kind := c.R.PathValue("kind")
	if kind != "thumbnail" && kind != "download" {
		return ops.NotFound("attachment")
	}
	attID := strings.TrimSpace(c.R.PathValue("attId"))
	if attID == "" {
		return ops.NotFound("attachment")
	}
	return servePublicAttachmentFile(c, vc.cardID, attID, kind == "thumbnail")
}

func servePublicAttachmentFile(c *web.Ctx, cardID, attID string, thumb bool) error {
	var file, name, mime string
	err := c.Env.DB.QueryRowContext(c.Env.Ctx, `SELECT COALESCE(file,''), COALESCE(name,''), COALESCE(mime,'')
		FROM attachments WHERE id=? AND card_id=? AND type='file'`, attID, cardID).Scan(&file, &name, &mime)
	if err != nil || file == "" {
		return ops.NotFound("attachment")
	}
	dataDir := "./data"
	if cfg, ok := c.Env.Svc["config"].(config.Config); ok && cfg.DataDir != "" {
		dataDir = cfg.DataDir
	}
	rel := file
	ct := mime
	if thumb {
		rel = path.Join(path.Dir(file), "thumb.jpg")
		ct = "image/jpeg"
	}
	root := filepath.Join(dataDir, "files")
	full := filepath.Join(root, filepath.FromSlash(rel))
	if relCheck, rerr := filepath.Rel(root, full); rerr != nil || strings.HasPrefix(relCheck, "..") {
		return ops.NotFound("attachment")
	}
	data, err := os.ReadFile(full)
	if err != nil {
		if thumb {
			// Fallback to original file if thumbnail was not generated, only for safe raster images.
			if mime == "image/png" || mime == "image/jpeg" || mime == "image/gif" || mime == "image/webp" {
				orig := filepath.Join(root, filepath.FromSlash(file))
				if rc, e2 := filepath.Rel(root, orig); e2 == nil && !strings.HasPrefix(rc, "..") {
					if b, e3 := os.ReadFile(orig); e3 == nil {
						data, ct = b, mime
						err = nil
					}
				}
			}
		}
		if err != nil {
			return ops.NotFound("attachment")
		}
	}
	if ct == "" {
		ct = "application/octet-stream"
	}
	h := c.W.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Type", ct)
	if !thumb {
		safeName := strings.NewReplacer("\"", "", "\r", "", "\n", "", "/", "_", "\\", "_").Replace(name)
		if safeName == "" {
			safeName = "attachment"
		}
		h.Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", safeName))
	}
	_, _ = c.W.Write(data)
	return nil
}
