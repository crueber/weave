package cardextras

import (
	"database/sql"
	"strings"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/auth"
	"github.com/crueber/weave/internal/domain/cards"
	"github.com/crueber/weave/internal/ops"
)

type CommentItem struct {
	ID        string  `json:"id"`
	CardID    string  `json:"cardId"`
	UserID    *string `json:"userId"`
	UserName  *string `json:"userName"`
	Text      string  `json:"text"`
	CreatedAt string  `json:"createdAt"`
	UpdatedAt *string `json:"updatedAt"`
	CanEdit   bool    `json:"canEdit"`
	CanDelete bool    `json:"canDelete"`
}

// CommentsOut is the comment.list result.
type CommentsOut struct {
	CanComment bool          `json:"canComment"`
	Total      int           `json:"total"`
	Items      []CommentItem `json:"items"`
}

type CommentsIn struct {
	CardID string `path:"cardId"`
	Before string `query:"before" desc:"Comment id cursor: return comments older than this one"`
	Limit  int    `query:"limit" desc:"Page size (default 50, max 200)"`
}
type CommentCreateIn struct {
	CardID string `path:"cardId"`
	Text   string `json:"text" required:"true" desc:"Comment text (markdown)"`
}
type CommentUpdateIn struct {
	ID   string `path:"id"`
	Text string `json:"text" required:"true"`
}

const commentSelect = `SELECT c.id,c.card_id,c.user_id,u.name,COALESCE(u.is_agent,0),COALESCE(u.public_name_mode,'default'),COALESCE(u.public_display_name,''),c.text,c.created_at,c.updated_at FROM comments c LEFT JOIN users u ON u.id=c.user_id`

// publicUserIdentity redacts non-agent user identities for public (non-member) viewers
// according to each user's public_name_mode and public_display_name.
func publicUserIdentity(redactPublic bool, uid, name sql.NullString, isAgent int, mode, alias string) (*string, *string) {
	if !redactPublic || !uid.Valid {
		return strp(uid), strp(name)
	}
	if !name.Valid {
		return nil, nil
	}
	if isAgent != 0 {
		return strp(uid), strp(name)
	}
	shown, anon := auth.PublicIdentity(name.String, mode, alias)
	if anon {
		return nil, &shown
	}
	return strp(uid), &shown
}

// isCardMember reports whether the caller is a real member of at least one viewable
// board placement of the card (as opposed to only viewing it via a public board).
func isCardMember(e *ops.Env, a authz.CardAccess) bool {
	if e.User == nil {
		return false
	}
	if authz.IsBoardMember(e, a.BoardID) {
		return true
	}
	for b := range a.Boards {
		if b != a.BoardID && authz.IsBoardMember(e, b) {
			return true
		}
	}
	return false
}

// isCardMemberID reports whether the caller is a real member of boardID or any other
// viewable board placement of cardID.
func isCardMemberID(e *ops.Env, cardID, boardID string) bool {
	if e.User == nil {
		return false
	}
	if authz.IsBoardMember(e, boardID) {
		return true
	}
	if a, err := authz.CardAccessFor(e, cardID, boardID); err == nil {
		return isCardMember(e, a)
	}
	return false
}

// hiddenToViewer reports whether cardID is a board inbox draft or a card template that the caller sees only through
// a public board, not as a member. Those cards behave like missing ones (card.get's rule), so their extras must not
// be readable by id either.
func hiddenToViewer(e *ops.Env, cardID, boardID string) bool {
	if isCardMemberID(e, cardID, boardID) {
		return false
	}
	var draft, tmpl bool
	if err := e.DB.QueryRowContext(e.Ctx, `SELECT is_draft,is_template FROM cards WHERE id=?`, cardID).Scan(&draft, &tmpl); err != nil {
		return false
	}
	return draft || tmpl
}

func commentScanner(e *ops.Env, level authz.Level, redactPublic bool) func(*sql.Rows) (CommentItem, error) {
	return func(r *sql.Rows) (CommentItem, error) {
		var c CommentItem
		var uid, un, up sql.NullString
		var isAgent int
		var mode, alias string
		err := r.Scan(&c.ID, &c.CardID, &uid, &un, &isAgent, &mode, &alias, &c.Text, &c.CreatedAt, &up)
		c.UserID, c.UserName = publicUserIdentity(redactPublic, uid, un, isAgent, mode, alias)
		c.UpdatedAt = strp(up)
		mine := e.User != nil && c.UserID != nil && *c.UserID == e.User.UserID
		c.CanEdit = mine && level >= authz.Comment
		c.CanDelete = (mine && level >= authz.Comment) || level >= authz.Manage
		return c, err
	}
}

// commentRef loads a comment's card, author and the caller's card access (authz.CardAccessFor: the level is the
// maximum over the placements the caller can view, boardID the context board) for permission checks.
func commentRef(e *ops.Env, id string) (cardID, boardID string, level authz.Level, author sql.NullString, err error) {
	if e.DB.QueryRowContext(e.Ctx, `SELECT card_id,user_id FROM comments WHERE id=?`, id).Scan(&cardID, &author) != nil {
		return "", "", authz.None, author, ops.NotFound("comment")
	}
	a, err := authz.CardAccessFor(e, cardID, "")
	if err != nil {
		return "", "", authz.None, author, ops.NotFound("comment")
	}
	return cardID, a.BoardID, a.Level, author, nil
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func init() {
	ops.Register(ops.Op{Name: "comment.list", Summary: "List a card's comments, newest first", Method: "GET", Path: "/cards/{cardId}/comments",
		Auth: ops.AuthPublic, UI: "GET /ui/cards/{id}/comments"}, func(e *ops.Env, in CommentsIn) (CommentsOut, error) {
		a, err := authz.CardAccessFor(e, in.CardID, "")
		if err != nil {
			return CommentsOut{}, err
		}
		if hiddenToViewer(e, in.CardID, a.BoardID) {
			return CommentsOut{}, ops.NotFound("card")
		}
		level := a.Level
		limit := in.Limit
		if limit <= 0 || limit > 200 {
			limit = 50
		}
		q, args := commentSelect+` WHERE c.card_id=?`, []any{in.CardID}
		if in.Before != "" {
			q += ` AND (c.created_at,c.id) < (SELECT created_at,id FROM comments WHERE id=? AND card_id=?)`
			args = append(args, in.Before, in.CardID)
		}
		q += ` ORDER BY c.created_at DESC, c.id DESC LIMIT ?`
		args = append(args, limit)
		items, err := query(e.Ctx, e.DB, commentScanner(e, level, !isCardMember(e, a)), q, args...)
		if err != nil {
			return CommentsOut{}, err
		}
		out := CommentsOut{CanComment: e.User != nil && level >= authz.Comment, Items: items}
		_ = e.DB.QueryRowContext(e.Ctx, `SELECT comments_total FROM cards WHERE id=?`, in.CardID).Scan(&out.Total)
		return out, nil
	})

	ops.Register(ops.Op{Name: "comment.create", Summary: "Comment on a card (requires comment permission)", Method: "POST", Path: "/cards/{cardId}/comments",
		UI: "POST /ui/cards/{cardId}/comments"}, func(e *ops.Env, in CommentCreateIn) (CommentItem, error) {
		a, err := authz.CardAccessFor(e, in.CardID, "")
		if err != nil {
			return CommentItem{}, err
		}
		if a.Level < authz.Comment {
			return CommentItem{}, ops.Forbidden()
		}
		board := a.BoardID
		text := strings.TrimSpace(in.Text)
		if text == "" {
			return CommentItem{}, ops.Invalid("text is required")
		}
		if len(text) > 1<<20 {
			return CommentItem{}, ops.Invalid("text too long")
		}
		id := db.NewID()
		err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(e.Ctx, `INSERT INTO comments(id,card_id,user_id,text,created_at) VALUES(?,?,?,?,?)`, id, in.CardID, e.User.UserID, text, db.Now()); err != nil {
				return err
			}
			_, err := tx.ExecContext(e.Ctx, `UPDATE cards SET comments_total=(SELECT COUNT(*) FROM comments WHERE card_id=?) WHERE id=?`, in.CardID, in.CardID)
			return err
		})
		if err != nil {
			return CommentItem{}, err
		}
		cards.AutoWatchComment(e, in.CardID, e.User.UserID) // "Watch when I comment" (never over a mute)
		emit(e, "commentCreate", board, in.CardID, "comment.created", map[string]any{"commentId": id, "text": clip(text, 2000)})
		items, err := query(e.Ctx, e.DB, commentScanner(e, a.Level, false), commentSelect+` WHERE c.id=?`, id)
		if err != nil || len(items) == 0 {
			return CommentItem{}, err
		}
		return items[0], nil
	})

	ops.Register(ops.Op{Name: "comment.update", Summary: "Edit a comment (author only)", Method: "PATCH", Path: "/comments/{id}",
		UI: "POST /ui/comments/{id}"}, func(e *ops.Env, in CommentUpdateIn) (CommentItem, error) {
		cardID, board, level, author, err := commentRef(e, in.ID)
		if err != nil {
			return CommentItem{}, err
		}
		if !author.Valid || author.String != e.User.UserID {
			return CommentItem{}, ops.Forbidden()
		}
		if level < authz.Comment {
			return CommentItem{}, ops.Forbidden()
		}
		text := strings.TrimSpace(in.Text)
		if text == "" {
			return CommentItem{}, ops.Invalid("text is required")
		}
		if len(text) > 1<<20 {
			return CommentItem{}, ops.Invalid("text too long")
		}
		if _, err := e.DB.ExecContext(e.Ctx, `UPDATE comments SET text=?,updated_at=? WHERE id=?`, text, db.Now(), in.ID); err != nil {
			return CommentItem{}, err
		}
		emit(e, "commentUpdate", board, cardID, "comment.updated", map[string]any{"commentId": in.ID, "text": clip(text, 2000)})
		items, err := query(e.Ctx, e.DB, commentScanner(e, level, false), commentSelect+` WHERE c.id=?`, in.ID)
		if err != nil || len(items) == 0 {
			return CommentItem{}, err
		}
		return items[0], nil
	})

	ops.Register(ops.Op{Name: "comment.delete", Summary: "Delete a comment (author, or a project manager/admin)", Method: "DELETE", Path: "/comments/{id}",
		UI: "POST /ui/comments/{id}/delete"}, func(e *ops.Env, in IDIn) (DeletedOut, error) {
		cardID, board, level, author, err := commentRef(e, in.ID)
		if err != nil {
			return DeletedOut{}, err
		}
		mine := author.Valid && author.String == e.User.UserID && level >= authz.Comment
		if !mine && level < authz.Manage {
			return DeletedOut{}, ops.Forbidden()
		}
		err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(e.Ctx, `DELETE FROM comments WHERE id=?`, in.ID); err != nil {
				return err
			}
			_, err := tx.ExecContext(e.Ctx, `UPDATE cards SET comments_total=(SELECT COUNT(*) FROM comments WHERE card_id=?) WHERE id=?`, cardID, cardID)
			return err
		})
		if err != nil {
			return DeletedOut{}, err
		}
		emit(e, "commentDelete", board, cardID, "comment.deleted", map[string]any{"commentId": in.ID})
		return DeletedOut{in.ID, cardID}, nil
	})
}
