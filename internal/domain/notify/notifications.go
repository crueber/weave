package notify

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/realtime"
	"github.com/containrrr/shoutrrr"
	"github.com/containrrr/shoutrrr/pkg/format"
	"github.com/containrrr/shoutrrr/pkg/router"
	"github.com/containrrr/shoutrrr/pkg/services/generic"
	"github.com/containrrr/shoutrrr/pkg/services/ntfy"
	"github.com/containrrr/shoutrrr/pkg/types"
)

// ---- notifications -------------------------------------------------------

type ListIn struct {
	Unread bool   `query:"unread" desc:"only unread notifications"`
	Limit  int    `query:"limit" desc:"max items (default 50, max 200)"`
	Before string `query:"before" desc:"cursor: return notifications older than this id"`
}
type ListOut struct {
	Items       []NotificationOut `json:"items"`
	UnreadCount int               `json:"unreadCount"`
	NextBefore  string            `json:"nextBefore,omitempty"`
}
type IDIn struct {
	ID string `path:"id" desc:"id"`
}
type CountOut struct {
	Count int `json:"count"`
}

const notifSelect = `SELECT n.id,n.user_id,COALESCE(n.creator_user_id,''),COALESCE(u.name,''),COALESCE(n.board_id,''),COALESCE(b.name,''),
 COALESCE(n.card_id,''),COALESCE(c.name,''),COALESCE(n.comment_id,''),COALESCE(n.action_id,''),n.type,n.data,n.is_read,n.created_at
 FROM notifications n LEFT JOIN users u ON u.id=n.creator_user_id LEFT JOIN boards b ON b.id=n.board_id LEFT JOIN cards c ON c.id=n.card_id`

func scanNotif(r interface{ Scan(...any) error }) (NotificationOut, error) {
	var n NotificationOut
	var data string
	err := r.Scan(&n.ID, &n.UserID, &n.CreatorID, &n.CreatorName, &n.BoardID, &n.BoardName, &n.CardID, &n.CardName, &n.CommentID, &n.ActionID, &n.Type, &data, &n.IsRead, &n.CreatedAt)
	n.Data = map[string]any{}
	_ = json.Unmarshal([]byte(data), &n.Data)
	if n.CardName == "" {
		if c, ok := n.Data["card"].(map[string]any); ok {
			n.CardName = str(c, "name")
		}
	}
	n.Summary, n.Reason = summaryOf(n), Reason(n)
	return n, err
}

// unreadCount counts the caller's unread notifications that notification.list would show: those without a board,
// and those about boards the caller can still view.
func unreadCount(e *ops.Env) int {
	rows, err := e.DB.QueryContext(e.Ctx, `SELECT COALESCE(board_id,''),COUNT(*) FROM notifications WHERE user_id=? AND is_read=0 GROUP BY board_id`, e.User.UserID)
	if err != nil {
		return 0
	}
	per := map[string]int{}
	var ids []string
	for rows.Next() {
		var b string
		var n int
		if rows.Scan(&b, &n) == nil {
			per[b] += n
			if b != "" {
				ids = append(ids, b)
			}
		}
	}
	rows.Close()
	lv := authz.BoardLevels(e, ids)
	c := per[""]
	for _, b := range ids {
		if lv[b] >= authz.View {
			c += per[b]
		}
	}
	return c
}

func unreadCountFor(ctx context.Context, d *db.DB, userID string) int {
	var p ops.Principal
	if err := d.QueryRowContext(ctx, `SELECT id,role,name,is_agent FROM users WHERE id=? AND deleted_at IS NULL AND is_deactivated=0`, userID).
		Scan(&p.UserID, &p.Role, &p.Name, &p.IsAgent); err != nil {
		return 0
	}
	return unreadCount(&ops.Env{Ctx: ctx, DB: d, User: &p})
}

// notificationVisible: the notification belongs to the caller and, when it is about a board, the caller can still
// view that board (the same rule as notification.list).
func notificationVisible(e *ops.Env, id string) bool {
	var b string
	if e.DB.QueryRowContext(e.Ctx, `SELECT COALESCE(board_id,'') FROM notifications WHERE id=? AND user_id=?`, id, e.User.UserID).Scan(&b) != nil {
		return false
	}
	return b == "" || authz.BoardLevel(e, b) >= authz.View
}

func pushUpdate(e *ops.Env, action string, data any) {
	if e.Hub != nil {
		room := "user:" + e.User.UserID
		payload := map[string]any{"action": action, "item": data}
		if e.Hub.HasSubscribers(room) {
			payload["unread"] = unreadCount(e)
		}
		e.Hub.Publish(realtime.Event{Name: "notification", Room: room, Data: payload})
	}
}

// ReadCardNotifications marks all of the caller's notifications for a card as read
// (exported for the cards domain `card.read-notifications`). Returns the number changed.
func ReadCardNotifications(e *ops.Env, cardID string) (int, error) {
	if e.User == nil {
		return 0, ops.Unauthorized()
	}
	res, err := e.DB.ExecContext(e.Ctx, `UPDATE notifications SET is_read=1 WHERE user_id=? AND card_id=? AND is_read=0`, e.User.UserID, cardID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		pushUpdate(e, "read", map[string]any{"cardId": cardID})
	}
	return int(n), nil
}

func init() {
	ops.Register(ops.Op{Name: "notification.list", Summary: "List my notifications", Method: "GET", Path: "/notifications", UI: "GET /notifications"},
		func(e *ops.Env, in ListIn) (ListOut, error) {
			limit := in.Limit
			if limit <= 0 || limit > 200 {
				limit = 50
			}
			out := ListOut{Items: []NotificationOut{}}
			cursor := in.Before
			levels := map[string]authz.Level{}
			const maxPages = 10
			moreInDB := false
			for pageNum := 0; pageNum < maxPages && len(out.Items) < limit; pageNum++ {
				q := notifSelect + ` WHERE n.user_id=?`
				args := []any{e.User.UserID}
				if in.Unread {
					q += ` AND n.is_read=0`
				}
				if cursor != "" {
					q += ` AND n.id<?`
					args = append(args, cursor)
				}
				fetch := limit - len(out.Items) + 1
				if fetch < 50 {
					fetch = 50
				}
				q += ` ORDER BY n.id DESC LIMIT ?`
				args = append(args, fetch)
				rows, err := e.DB.QueryContext(e.Ctx, q, args...)
				if err != nil {
					return ListOut{}, err
				}
				var page []NotificationOut
				for rows.Next() {
					n, err := scanNotif(rows)
					if err != nil {
						rows.Close()
						return out, err
					}
					page = append(page, n)
				}
				err = rows.Err()
				rows.Close()
				if err != nil {
					return out, err
				}
				if len(page) == 0 {
					moreInDB = false
					break
				}
				// a notification shows board and card names (joined live): keep only those about boards the caller can still
				// view, so losing access (leaving a board, or an administrator upgrading to ownership-based permissions)
				// also ends what old notifications reveal
				var unseen []string
				unseenSet := map[string]bool{}
				for _, n := range page {
					if n.BoardID != "" {
						if _, ok := levels[n.BoardID]; !ok && !unseenSet[n.BoardID] {
							unseenSet[n.BoardID] = true
							unseen = append(unseen, n.BoardID)
						}
					}
				}
				if len(unseen) > 0 {
					lv := authz.BoardLevels(e, unseen)
					for _, b := range unseen {
						levels[b] = lv[b]
					}
				}
				moreInDB = len(page) == fetch
				for i, n := range page {
					cursor = n.ID
					if n.BoardID == "" || levels[n.BoardID] >= authz.View {
						out.Items = append(out.Items, n)
						if len(out.Items) == limit {
							if i+1 < len(page) || moreInDB {
								out.NextBefore = n.ID
							}
							break
						}
					}
				}
				if !moreInDB {
					break
				}
			}
			if len(out.Items) < limit && moreInDB && cursor != "" {
				out.NextBefore = cursor
			}
			out.UnreadCount = unreadCount(e)
			return out, nil
		})
	ops.Register(ops.Op{Name: "notification.unread_count", Summary: "Number of my unread notifications", Method: "GET", Path: "/notifications/unread-count", UI: "GET /ui/notifications/badge"},
		func(e *ops.Env, _ NoInput) (CountOut, error) { return CountOut{unreadCount(e)}, nil })
	ops.Register(ops.Op{Name: "notification.read", Summary: "Mark one notification as read", Method: "POST", Path: "/notifications/{id}/read", UI: "POST /ui/notifications/{id}/read"},
		func(e *ops.Env, in IDIn) (NotificationOut, error) {
			if !notificationVisible(e, in.ID) {
				return NotificationOut{}, ops.NotFound("notification")
			}
			res, err := e.DB.ExecContext(e.Ctx, `UPDATE notifications SET is_read=1 WHERE id=? AND user_id=?`, in.ID, e.User.UserID)
			if err != nil {
				return NotificationOut{}, err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				var x string
				if e.DB.QueryRowContext(e.Ctx, `SELECT id FROM notifications WHERE id=? AND user_id=?`, in.ID, e.User.UserID).Scan(&x) != nil {
					return NotificationOut{}, ops.NotFound("notification")
				}
			}
			n, err := scanNotif(e.DB.QueryRowContext(e.Ctx, notifSelect+` WHERE n.id=?`, in.ID))
			if err == nil {
				pushUpdate(e, "update", n)
			}
			return n, err
		})
	ops.Register(ops.Op{Name: "notification.read_all", Summary: "Mark all my notifications as read", Method: "POST", Path: "/notifications/read-all", UI: "POST /ui/notifications/read-all"},
		func(e *ops.Env, _ NoInput) (CountOut, error) {
			res, err := e.DB.ExecContext(e.Ctx, `UPDATE notifications SET is_read=1 WHERE user_id=? AND is_read=0`, e.User.UserID)
			if err != nil {
				return CountOut{}, err
			}
			n, _ := res.RowsAffected()
			pushUpdate(e, "read_all", nil)
			return CountOut{int(n)}, nil
		})
}

// ---- notification services ----------------------------------------------

// Sender delivers one message to a shoutrrr URL. Replaceable in tests.
var Sender = shoutrrrSend

func shoutrrrSend(rawURL, title, body string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	scheme, _, _ := strings.Cut(strings.ToLower(u.Scheme), "+")
	p := loadDestPolicy()
	switch scheme {
	case "generic":
		return sendGenericStrict(u, title, body, p)
	case "ntfy":
		return sendNtfyStrict(u, title, body, p)
	case "gotify":
		return sendGotifyStrict(rawURL, title, body, p)
	}
	s, err := shoutrrr.CreateSender(rawURL)
	if err != nil {
		return err
	}
	params := types.Params{"title": title}
	for _, e := range s.Send(body, &params) {
		if e != nil {
			return e
		}
	}
	return nil
}

func normalizeGenericHeaderKey(key string) string {
	var sb strings.Builder
	sb.Grow(len(key) * 2)
	for i, c := range key {
		if 'A' <= c && c <= 'Z' {
			if i > 0 && key[i-1] != '-' {
				sb.WriteRune('-')
			}
		} else if i == 0 || key[i-1] == '-' {
			if 'a' <= c && c <= 'z' {
				c -= 'a' - 'A'
			}
		}
		sb.WriteRune(c)
	}
	return sb.String()
}

func sendGenericStrict(u *url.URL, title, body string, p destPolicy) error {
	cfgURL := u
	if strings.Contains(u.Scheme, "+") {
		var svc generic.Service
		conv, err := svc.GetConfigURLFromCustom(u)
		if err != nil {
			return err
		}
		cfgURL = conv
	}
	headers := map[string]string{}
	extraData := map[string]string{}
	for key, vals := range cfgURL.Query() {
		if len(key) < 2 || len(vals) == 0 {
			continue
		}
		switch key[0] {
		case '@':
			headers[normalizeGenericHeaderKey(key[1:])] = vals[0]
		case '$':
			extraData[key[1:]] = vals[0]
		}
	}
	cfg, _ := generic.DefaultConfig()
	if err := cfg.SetURL(cfgURL); err != nil {
		return err
	}
	if title != "" {
		cfg.Title = title
	}
	var payload io.Reader
	switch cfg.Template {
	case "":
		payload = bytes.NewBufferString(body)
	case "json", "JSON":
		m := map[string]string{}
		for k, v := range extraData {
			m[k] = v
		}
		if cfg.Title != "" {
			m[cfg.TitleKey] = cfg.Title
		}
		m[cfg.MessageKey] = body
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(b)
	default:
		return fmt.Errorf("template %q has not been loaded", cfg.Template)
	}
	req, err := http.NewRequest(cfg.RequestMethod, cfg.WebhookURL().String(), payload)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", cfg.ContentType)
	req.Header.Set("Accept", cfg.ContentType)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := strictClient(p).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("server returned response status code %s", resp.Status)
	}
	return nil
}

func sendNtfyStrict(u *url.URL, title, body string, p destPolicy) error {
	cfg := &ntfy.Config{}
	pkr := format.NewPropKeyResolver(cfg)
	_ = pkr.SetDefaultProps(cfg)
	uCopy := *u
	if err := cfg.SetURL(&uCopy); err != nil {
		return err
	}
	if title != "" {
		cfg.Title = title
	}
	req, err := http.NewRequest(http.MethodPost, cfg.GetAPIURL(), strings.NewReader(body))
	if err != nil {
		return err
	}
	addHdr := func(k, v string) {
		if v != "" {
			req.Header.Add(k, v)
		}
	}
	addHdr("Title", cfg.Title)
	addHdr("Priority", cfg.Priority.String())
	addHdr("Tags", strings.Join(cfg.Tags, ","))
	addHdr("Delay", cfg.Delay)
	addHdr("Actions", strings.Join(cfg.Actions, ";"))
	addHdr("Click", cfg.Click)
	addHdr("Attach", cfg.Attach)
	addHdr("X-Icon", cfg.Icon)
	addHdr("Filename", cfg.Filename)
	addHdr("Email", cfg.Email)
	if !cfg.Cache {
		req.Header.Add("Cache", "no")
	}
	if !cfg.Firebase {
		req.Header.Add("Firebase", "no")
	}
	resp, err := strictClient(p).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("ntfy returned HTTP %s", resp.Status)
	}
	return nil
}

func sendGotifyStrict(rawURL, title, body string, p destPolicy) error {
	r := &router.ServiceRouter{}
	svc, err := r.Locate(rawURL)
	if err != nil {
		return err
	}
	if hcp, ok := svc.(interface{ GetHTTPClient() *http.Client }); ok {
		hc := hcp.GetHTTPClient()
		var tlsCfg *tls.Config
		if tr, ok := hc.Transport.(*http.Transport); ok {
			tlsCfg = tr.TLSClientConfig
		}
		hc.Transport = strictTransport(p, tlsCfg)
		hc.CheckRedirect = strictCheckRedirect
		hc.Timeout = 15 * time.Second
	}
	params := types.Params{"title": title}
	return svc.Send(body, &params)
}

type ServiceOut struct {
	ID             string `json:"id"`
	UserID         string `json:"userId,omitempty"`
	BoardID        string `json:"boardId,omitempty"`
	CreatedBy      string `json:"createdBy,omitempty"`
	URL            string `json:"url"`
	HasCredentials bool   `json:"hasCredentials"`
	URLMasked      bool   `json:"urlMasked,omitempty"`
	Format         string `json:"format"`
	CreatedAt      string `json:"createdAt"`
}
type ServiceListIn struct {
	BoardID string `query:"boardId" desc:"board whose services to list (needs board manage rights); omit for my own"`
}
type ServiceListOut struct {
	Items []ServiceOut `json:"items"`
}
type ServiceCreateIn struct {
	URL     string `json:"url" required:"true" desc:"shoutrrr service URL, e.g. discord://token@id or generic://host/path"`
	Format  string `json:"format" desc:"text (default) | markdown | html"`
	BoardID string `json:"boardId" desc:"attach to a board instead of myself (needs board manage rights)"`
}
type ServiceUpdateIn struct {
	ID     string  `path:"id"`
	URL    *string `json:"url" desc:"new shoutrrr URL (leave empty to keep existing)"`
	Format *string `json:"format" desc:"text | markdown | html"`
}

func validService(ctx context.Context, url, format string) error {
	if _, err := shoutrrr.CreateSender(url); err != nil {
		return ops.Invalid("invalid notification service URL: " + err.Error())
	}
	switch format {
	case "text", "markdown", "html":
	default:
		return ops.Invalid("format must be text, markdown or html")
	}
	if err := checkDestination(ctx, url); err != nil {
		return ops.Invalid("destination not allowed: loopback, link-local/cloud-metadata and unspecified addresses are blocked (see WEAVE_NOTIFY_ALLOW_HOSTS)")
	}
	return nil
}

func loadService(e *ops.Env, id string) (ServiceOut, error) {
	var s ServiceOut
	var u, b, cb sql.NullString
	err := e.DB.QueryRowContext(e.Ctx, `SELECT id,user_id,board_id,created_by,url,format,created_at FROM notification_services WHERE id=?`, id).Scan(&s.ID, &u, &b, &cb, &s.URL, &s.Format, &s.CreatedAt)
	if err != nil {
		return s, ops.NotFound("notification service")
	}
	s.UserID, s.BoardID, s.CreatedBy = u.String, b.String, cb.String
	return s, nil
}

func authService(e *ops.Env, s ServiceOut) error {
	if s.BoardID != "" {
		return authz.RequireBoard(e, s.BoardID, authz.Manage)
	}
	if s.UserID != e.User.UserID {
		return ops.NotFound("notification service") // a person's own services are theirs alone (admins included)
	}
	return nil
}

func serviceEvent(e *ops.Env, typ, name string, s ServiceOut) {
	// the service URL usually carries credentials (bot tokens): never put it in events,
	// which reach realtime rooms, the activity log and webhooks. Managers read it via the REST list.
	item := map[string]any{"id": s.ID, "userId": s.UserID, "boardId": s.BoardID, "format": s.Format, "createdAt": s.CreatedAt}
	ev := ops.Event{Type: typ, BoardID: s.BoardID, Name: name, Data: map[string]any{"item": item}}
	if s.BoardID == "" {
		ev.Room = "user:" + s.UserID
	}
	Record(e, ev)
}

func (s ServiceOut) redactedFor(viewerID string) ServiceOut {
	maskedURL := maskServiceURL(s.URL)
	s.HasCredentials = maskedURL != s.URL
	if s.BoardID != "" && (viewerID == "" || s.CreatedBy == "" || s.CreatedBy != viewerID) {
		s.URL = maskedURL
		s.URLMasked = s.HasCredentials
	}
	return s
}

// maskServiceURL masks credential-bearing parts of a shoutrrr URL:
// userinfo (user:pass@ or token@ -> ***@), sensitive query parameters (?token=***),
// gotify path token (gotify://host/token -> gotify://host/***), and slack webhook path tokens.
func maskServiceURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "***"
	}
	scheme, _, _ := strings.Cut(strings.ToLower(u.Scheme), "+")
	hasUser := u.User != nil
	maskedQuery := maskRawQuery(u.RawQuery, true)

	pathChanged := false
	maskedPath := u.Path
	switch scheme {
	case "gotify":
		if trimmed := strings.TrimRight(u.Path, "/"); trimmed != "" {
			if idx := strings.LastIndex(trimmed, "/"); idx >= 0 {
				maskedPath = trimmed[:idx+1] + "***"
				pathChanged = true
			}
		}
	case "slack":
		if !hasUser && u.Host != "" && u.Path != "" && u.Path != "/" {
			// slack://tokenA/tokenB/tokenC webhook format
			segs := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
			for i := range segs {
				if segs[i] != "" {
					segs[i] = "***"
				}
			}
			out := u.Scheme + "://***/" + strings.Join(segs, "/")
			if maskedQuery != "" {
				out += "?" + maskedQuery
			}
			return out
		}
	}

	if !hasUser && !pathChanged && maskedQuery == u.RawQuery {
		return raw
	}
	var b strings.Builder
	if u.Scheme != "" {
		b.WriteString(u.Scheme)
		b.WriteString("://")
	}
	if hasUser {
		b.WriteString("***@")
	}
	b.WriteString(u.Host)
	if pathChanged {
		b.WriteString(maskedPath)
	} else {
		b.WriteString(u.EscapedPath())
	}
	if maskedQuery != "" {
		b.WriteByte('?')
		b.WriteString(maskedQuery)
	}
	if u.Fragment != "" {
		b.WriteByte('#')
		b.WriteString(u.EscapedFragment())
	}
	return b.String()
}

func init() {
	ops.Register(ops.Op{Name: "notification_service.list", Summary: "List my (or a board's) notification services", Method: "GET", Path: "/notification-services", UI: "GET /notification-services"},
		func(e *ops.Env, in ServiceListIn) (ServiceListOut, error) {
			q, arg := `WHERE user_id=?`, e.User.UserID
			if in.BoardID != "" {
				if err := authz.RequireBoard(e, in.BoardID, authz.Manage); err != nil {
					return ServiceListOut{}, err
				}
				q, arg = `WHERE board_id=?`, in.BoardID
			}
			rows, err := e.DB.QueryContext(e.Ctx, `SELECT id,COALESCE(user_id,''),COALESCE(board_id,''),COALESCE(created_by,''),url,format,created_at FROM notification_services `+q+` ORDER BY created_at`, arg)
			if err != nil {
				return ServiceListOut{}, err
			}
			defer rows.Close()
			out := ServiceListOut{Items: []ServiceOut{}}
			for rows.Next() {
				var s ServiceOut
				_ = rows.Scan(&s.ID, &s.UserID, &s.BoardID, &s.CreatedBy, &s.URL, &s.Format, &s.CreatedAt)
				out.Items = append(out.Items, s.redactedFor(e.User.UserID))
			}
			return out, nil
		})
	ops.Register(ops.Op{Name: "notification_service.create", Summary: "Add a notification service (shoutrrr URL) to me or a board", Method: "POST", Path: "/notification-services", UI: "POST /ui/notification-services"},
		func(e *ops.Env, in ServiceCreateIn) (ServiceOut, error) {
			in.URL = strings.TrimSpace(in.URL)
			if strings.Contains(in.URL, "***") {
				return ServiceOut{}, ops.Invalid("cannot save a masked URL containing '***'; enter the full URL with credentials")
			}
			if in.Format == "" {
				in.Format = "text"
			}
			if err := validService(e.Ctx, in.URL, in.Format); err != nil {
				return ServiceOut{}, err
			}
			s := ServiceOut{ID: db.NewID(), CreatedBy: e.User.UserID, URL: in.URL, Format: in.Format, CreatedAt: db.Now()}
			var user, board any
			if in.BoardID != "" {
				if err := authz.RequireBoard(e, in.BoardID, authz.Manage); err != nil {
					return ServiceOut{}, err
				}
				s.BoardID, board = in.BoardID, in.BoardID
			} else {
				s.UserID = e.User.UserID
				user = s.UserID
			}
			if _, err := e.DB.ExecContext(e.Ctx, `INSERT INTO notification_services(id,user_id,board_id,created_by,url,format,created_at) VALUES(?,?,?,?,?,?,?)`, s.ID, user, board, nullIf(s.CreatedBy), s.URL, s.Format, s.CreatedAt); err != nil {
				return ServiceOut{}, err
			}
			serviceEvent(e, "notificationServiceCreate", "notification_service.created", s)
			return s.redactedFor(e.User.UserID), nil
		})
	ops.Register(ops.Op{Name: "notification_service.update", Summary: "Change a notification service", Method: "PATCH", Path: "/notification-services/{id}", UI: "POST /ui/notification-services/{id}"},
		func(e *ops.Env, in ServiceUpdateIn) (ServiceOut, error) {
			s, err := loadService(e, in.ID)
			if err != nil {
				return ServiceOut{}, err
			}
			if err := authService(e, s); err != nil {
				return ServiceOut{}, err
			}
			if in.URL != nil {
				trimmed := strings.TrimSpace(*in.URL)
				if trimmed != "" {
					if strings.Contains(trimmed, "***") {
						return ServiceOut{}, ops.Invalid("cannot save a masked URL containing '***'; enter the full URL with credentials or leave the URL empty to keep the existing one")
					}
					if trimmed != s.URL {
						s.URL = trimmed
						s.CreatedBy = e.User.UserID
					}
				}
			}
			if in.Format != nil {
				s.Format = *in.Format
			}
			if err := validService(e.Ctx, s.URL, s.Format); err != nil {
				return ServiceOut{}, err
			}
			if _, err := e.DB.ExecContext(e.Ctx, `UPDATE notification_services SET url=?,format=?,created_by=? WHERE id=?`, s.URL, s.Format, nullIf(s.CreatedBy), s.ID); err != nil {
				return ServiceOut{}, err
			}
			serviceEvent(e, "notificationServiceUpdate", "notification_service.updated", s)
			return s.redactedFor(e.User.UserID), nil
		})
	ops.Register(ops.Op{Name: "notification_service.delete", Summary: "Remove a notification service", Method: "DELETE", Path: "/notification-services/{id}", UI: "POST /ui/notification-services/{id}/delete"},
		func(e *ops.Env, in IDIn) (ServiceOut, error) {
			s, err := loadService(e, in.ID)
			if err != nil {
				return ServiceOut{}, err
			}
			if err := authService(e, s); err != nil {
				return ServiceOut{}, err
			}
			if _, err := e.DB.ExecContext(e.Ctx, `DELETE FROM notification_services WHERE id=?`, s.ID); err != nil {
				return ServiceOut{}, err
			}
			serviceEvent(e, "notificationServiceDelete", "notification_service.deleted", s)
			return s.redactedFor(e.User.UserID), nil
		})
	ops.Register(ops.Op{Name: "notification_service.test", Summary: "Send a test message through a notification service", Method: "POST", Path: "/notification-services/{id}/test", UI: "POST /ui/notification-services/{id}/test"},
		func(e *ops.Env, in IDIn) (OKOut, error) {
			s, err := loadService(e, in.ID)
			if err != nil {
				return OKOut{}, err
			}
			if err := authService(e, s); err != nil {
				return OKOut{}, err
			}
			n := NotificationOut{CreatorName: e.User.Name, Type: "commentCard", BoardName: "Test board", CardName: "Test card", CardID: "test", Data: map[string]any{"text": "This is a test notification from Weave."}}
			title, body := Message(n, s.Format)
			if err := deliver(e.Ctx, s.URL, "Test: "+title, body); err != nil {
				return OKOut{}, err
			}
			return OKOut{true}, nil
		})
}
