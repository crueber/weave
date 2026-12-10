package auth

import (
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"net/mail"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/realtime"
)

// User is the public representation of an account. Contact details and
// preferences are only filled for the user themself and admins.
type User struct {
	ID                            string  `json:"id"`
	Email                         string  `json:"email,omitempty"`
	Username                      *string `json:"username"`
	Name                          string  `json:"name"`
	Role                          string  `json:"role"`
	AvatarURL                     string  `json:"avatarUrl,omitempty"`
	Phone                         *string `json:"phone,omitempty"`
	Organization                  *string `json:"organization,omitempty"`
	Language                      *string `json:"language,omitempty"`
	Theme                         *string `json:"theme,omitempty"`
	CardDensity                   *string `json:"cardDensity,omitempty"`
	ColourBlindMode               *string `json:"colourBlindMode,omitempty"`
	AutoLogoutMinutes             *int    `json:"autoLogoutMinutes,omitempty"`
	DefaultEditorMode             string  `json:"defaultEditorMode,omitempty"`
	DefaultHomeView               string  `json:"defaultHomeView,omitempty"`
	DefaultProjectsOrder          string  `json:"defaultProjectsOrder,omitempty"`
	SubscribeOwnCards             bool    `json:"subscribeOwnCards"`
	SubscribeToCardWhenCommenting bool    `json:"subscribeToCardWhenCommenting"`
	TurnOffRecentCardHighlighting bool    `json:"turnOffRecentCardHighlighting"`
	EnableFavoritesByDefault      bool    `json:"enableFavoritesByDefault"`
	IsSSO                         bool    `json:"isSso"`
	IsDeactivated                 bool    `json:"isDeactivated"`
	HasAPIKey                     bool    `json:"hasApiKey" desc:"true when the user holds at least one API key"`
	APIKeyCount                   int     `json:"apiKeyCount" desc:"how many API keys the user holds (apikey.list shows them, for yourself)"`
	APIKeyPrefix                  string  `json:"apiKeyPrefix,omitempty" desc:"prefix of the newest key"`
	APIKeyExpiresAt               *string `json:"apikeyExpiresAt,omitempty" desc:"when the newest API key stops working; absent = never"`
	APIKeyExpired                 bool    `json:"apikeyExpired,omitempty" desc:"true when the newest key has expired"`
	Presence                      string  `json:"presence"`
	TermsAcceptedAt               *string `json:"termsAcceptedAt,omitempty"`
	CreatedAt                     string  `json:"createdAt"`
	IsAgent                       bool    `json:"isAgent"`
	PublicNameMode                string  `json:"publicNameMode,omitempty" desc:"how you appear on public projects and boards: default (name & avatar) | alias (custom public display name) | anonymous (Anonymous, no avatar)"`
	PublicDisplayName             string  `json:"publicDisplayName,omitempty" desc:"custom public display name used when publicNameMode is alias (max 80 characters)"`
	Timezone                      string  `json:"timezone,omitempty" desc:"IANA time zone for calendar & due-date boundaries (e.g. America/Chicago); empty uses server default"`
	LiveToastSeconds              int     `json:"liveToastSeconds,omitempty" desc:"how long project live activity notifications stay on screen in seconds (0 = default 6s; range 3-60)"`
	avatarFile                    string
}

const userCols = `id,email,username,name,role,COALESCE(avatar,''),phone,organization,language,theme,card_density,colour_blind_mode,auto_logout_minutes,
default_editor_mode,default_home_view,default_projects_order,subscribe_own_cards,subscribe_to_card_when_commenting,turn_off_recent_card_highlighting,
enable_favorites_by_default,is_sso,is_deactivated,
(SELECT COUNT(*) FROM api_keys k WHERE k.user_id=users.id),
COALESCE((SELECT prefix FROM api_keys k WHERE k.user_id=users.id ORDER BY k.created_at DESC,k.id DESC LIMIT 1),''),presence,
last_seen_at,terms_accepted_at,created_at,is_agent,
(SELECT expires_at FROM api_keys k WHERE k.user_id=users.id ORDER BY k.created_at DESC,k.id DESC LIMIT 1),
COALESCE(public_name_mode,'default'),COALESCE(public_display_name,''),COALESCE(timezone,''),COALESCE(live_toast_seconds,0)`

// DefaultLocation returns the server's configured timezone (WEAVE_TIMEZONE env var, else time.Local, else UTC).
func DefaultLocation() *time.Location {
	if tz := strings.TrimSpace(os.Getenv("WEAVE_TIMEZONE")); tz != "" {
		if loc, err := time.LoadLocation(tz); err == nil {
			return loc
		}
	}
	if time.Local != nil {
		return time.Local
	}
	return time.UTC
}

// UserLocation returns the viewer's configured IANA timezone, falling back to DefaultLocation().
func UserLocation(ctx context.Context, d *db.DB, userID string) *time.Location {
	if d != nil && userID != "" {
		var tz string
		if err := d.QueryRowContext(ctx, `SELECT COALESCE(timezone,'') FROM users WHERE id=?`, userID).Scan(&tz); err == nil {
			if tz = strings.TrimSpace(tz); tz != "" {
				if loc, err := time.LoadLocation(tz); err == nil {
					return loc
				}
			}
		}
	}
	return DefaultLocation()
}

// UserLiveToastSeconds returns the user's configured live project notification dwell duration in seconds
// (0 means default 6s; non-zero values are clamped to 3..60).
func UserLiveToastSeconds(ctx context.Context, d *db.DB, userID string) int {
	if d == nil || userID == "" {
		return 0
	}
	var sec int
	if err := d.QueryRowContext(ctx, `SELECT COALESCE(live_toast_seconds,0) FROM users WHERE id=?`, userID).Scan(&sec); err != nil {
		return 0
	}
	if sec < 3 {
		return 0
	}
	if sec > 60 {
		return 60
	}
	return sec
}

// PublicIdentity returns the display name and whether the user chose to appear anonymous on public pages.
func PublicIdentity(name, mode, displayName string) (shown string, anonymous bool) {
	switch mode {
	case "anonymous":
		return "Anonymous", true
	case "alias":
		if s := strings.TrimSpace(displayName); s != "" {
			return s, false
		}
	}
	if strings.TrimSpace(name) == "" {
		return "Member", false
	}
	return name, false
}

type rowScanner interface{ Scan(...any) error }

func scanUser(r rowScanner) (*User, error) {
	u := &User{}
	var lastSeen *string
	err := r.Scan(&u.ID, &u.Email, &u.Username, &u.Name, &u.Role, &u.avatarFile, &u.Phone, &u.Organization, &u.Language, &u.Theme, &u.CardDensity, &u.ColourBlindMode,
		&u.AutoLogoutMinutes, &u.DefaultEditorMode, &u.DefaultHomeView, &u.DefaultProjectsOrder, &u.SubscribeOwnCards, &u.SubscribeToCardWhenCommenting,
		&u.TurnOffRecentCardHighlighting, &u.EnableFavoritesByDefault, &u.IsSSO, &u.IsDeactivated, &u.APIKeyCount, &u.APIKeyPrefix,
		&u.Presence, &lastSeen, &u.TermsAcceptedAt, &u.CreatedAt, &u.IsAgent, &u.APIKeyExpiresAt, &u.PublicNameMode, &u.PublicDisplayName, &u.Timezone, &u.LiveToastSeconds)
	if err != nil {
		return nil, err
	}
	if u.PublicNameMode == "" {
		u.PublicNameMode = "default"
	}
	u.HasAPIKey = u.APIKeyCount > 0
	u.APIKeyExpired = keyExpired(u.APIKeyExpiresAt)
	u.Presence = effectivePresence(u.Presence, lastSeen)
	if u.avatarFile != "" {
		u.AvatarURL = "/avatars/" + u.ID + "?v=" + sha(u.avatarFile)[:8]
	}
	return u, nil
}

func scanDirectoryUser(r rowScanner) (*User, error) {
	u := &User{}
	var lastSeen *string
	if err := r.Scan(&u.ID, &u.Username, &u.Name, &u.Role, &u.avatarFile, &u.Presence, &lastSeen, &u.IsDeactivated, &u.IsAgent); err != nil {
		return nil, err
	}
	u.Presence = effectivePresence(u.Presence, lastSeen)
	if u.avatarFile != "" {
		u.AvatarURL = "/avatars/" + u.ID + "?v=" + sha(u.avatarFile)[:8]
	}
	return u, nil
}

func encodeUserCursor(name, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strings.ToLower(name) + "\x00" + id))
}

func decodeUserCursor(cursor string) (string, string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return "", "", ops.Invalid("invalid cursor")
	}
	i := strings.IndexByte(string(raw), 0)
	if i < 0 {
		return "", "", ops.Invalid("invalid cursor")
	}
	return string(raw[:i]), string(raw[i+1:]), nil
}

func loadUser(e *ops.Env, id string) (*User, error) {
	u, err := scanUser(e.DB.QueryRowContext(e.Ctx, `SELECT `+userCols+` FROM users WHERE id=? AND deleted_at IS NULL`, id))
	if err == sql.ErrNoRows {
		return nil, ops.NotFound("user")
	}
	return u, err
}

// isAdmin is authz.SystemAdmin: system administration (users, groups, SSO, agent accounts), never content access.
func isAdmin(e *ops.Env) bool { return authz.SystemAdmin(e) }

// redact removes private details when e is neither the user nor an admin.
func redact(e *ops.Env, u *User) *User {
	if isAdmin(e) || (e.User != nil && e.User.UserID == u.ID) {
		return u
	}
	return &User{ID: u.ID, Username: u.Username, Name: u.Name, Role: u.Role, AvatarURL: u.AvatarURL, Presence: u.Presence, IsDeactivated: u.IsDeactivated, IsAgent: u.IsAgent}
}

// UserBrief returns a user's public fields (nil when the user does not exist).
func UserBrief(e *ops.Env, id string) *User {
	var u User
	if e.DB.QueryRowContext(e.Ctx, `SELECT id,username,name,COALESCE(avatar,''),is_agent FROM users WHERE id=? AND deleted_at IS NULL`, id).
		Scan(&u.ID, &u.Username, &u.Name, &u.avatarFile, &u.IsAgent) != nil {
		return nil
	}
	if u.avatarFile != "" {
		u.AvatarURL = "/avatars/" + u.ID + "?v=" + sha(u.avatarFile)[:8]
	}
	return &u
}

// resolve maps "me" to the caller and enforces self-or-admin access.
func resolve(e *ops.Env, id string, adminOnly bool) (string, error) {
	if e.User == nil {
		return "", ops.Unauthorized()
	}
	if id == "me" {
		id = e.User.UserID
	}
	if adminOnly && !isAdmin(e) {
		return "", ops.Forbidden()
	}
	if id != e.User.UserID && !isAdmin(e) {
		return "", ops.Forbidden()
	}
	return id, nil
}

type rowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func countOtherAdmins(ctx context.Context, q rowQueryer, id string) int {
	var n int
	_ = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role='admin' AND is_agent=0 AND is_deactivated=0 AND deleted_at IS NULL AND id<>?`, id).Scan(&n)
	return n
}

var usernameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{2,31}$`)

func cleanEmail(s string) (string, error) {
	s = strings.TrimSpace(s)
	a, err := mail.ParseAddress(s)
	if err != nil || a.Address != s || !strings.Contains(s, "@") {
		return "", ops.Invalid("invalid email address")
	}
	return strings.ToLower(s), nil
}

func cleanUsername(s string) (any, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	if !usernameRe.MatchString(s) || strings.Contains(s, "@") {
		return nil, ops.Invalid("username must be 3-32 characters: letters, digits, _ . -")
	}
	return s, nil
}

func ptrEmpty(s *string) any {
	if s == nil || strings.TrimSpace(*s) == "" {
		return nil
	}
	return strings.TrimSpace(*s)
}

func publish(e *ops.Env, name, id string) {
	e.Hub.Publish(realtime.Event{Name: name, Room: "global", Data: map[string]any{"id": id}})
}

// ---------------- op inputs ----------------

type NoInput struct{}
type IDIn struct {
	ID string `path:"id" desc:"user id, or \"me\""`
}
type UserList struct {
	Items      []*User `json:"items"`
	NextCursor string  `json:"nextCursor,omitempty"`
}
type ListIn struct {
	Q                  string `query:"q" desc:"filter by name, username or (admin) email"`
	IncludeDeactivated bool   `query:"includeDeactivated" desc:"admin only: include deactivated accounts"`
	Limit              int    `query:"limit" desc:"maximum items to return (default 1000, max 1000)"`
	Cursor             string `query:"cursor" desc:"pagination cursor from previous nextCursor"`
}
type UpdateIn struct {
	ID                string  `path:"id" desc:"user id, or \"me\""`
	Phone             *string `json:"phone"`
	Organization      *string `json:"organization"`
	PublicNameMode    *string `json:"publicNameMode" desc:"default | alias | anonymous"`
	PublicDisplayName *string `json:"publicDisplayName" desc:"custom name shown on public projects and boards when publicNameMode is alias (max 80)"`
}
type PrefsIn struct {
	ID                            string  `path:"id" desc:"user id, or \"me\""`
	Language                      *string `json:"language" desc:"locale tag e.g. en, de"`
	Theme                         *string `json:"theme" desc:"auto|light|dark"`
	CardDensity                   *string `json:"cardDensity" desc:"comfortable|compact"`
	ColourBlindMode               *string `json:"colourBlindMode" desc:"none|protanopia|deuteranopia|tritanopia"`
	AutoLogoutMinutes             *int    `json:"autoLogoutMinutes" desc:"idle minutes before the session ends; 0 disables"`
	DefaultEditorMode             *string `json:"defaultEditorMode" desc:"wysiwyg|markdown"`
	DefaultHomeView               *string `json:"defaultHomeView" desc:"groupedByProject|gridProjects|groupedByList"`
	DefaultProjectsOrder          *string `json:"defaultProjectsOrder" desc:"byDefault|alphabetically|byCreationTime"`
	SubscribeOwnCards             *bool   `json:"subscribeOwnCards"`
	SubscribeToCardWhenCommenting *bool   `json:"subscribeToCardWhenCommenting"`
	TurnOffRecentCardHighlighting *bool   `json:"turnOffRecentCardHighlighting"`
	EnableFavoritesByDefault      *bool   `json:"enableFavoritesByDefault"`
	Timezone                      *string `json:"timezone" desc:"IANA timezone name (e.g. America/Chicago); empty uses server default"`
	LiveToastSeconds              *int    `json:"liveToastSeconds" desc:"project live notification display seconds (0 = default 6s, or 3-60)"`
}
type AvatarIn struct {
	ID   string    `path:"id" desc:"user id, or \"me\""`
	File *ops.File `json:"file" desc:"png, jpeg, gif or webp image (max 5 MB)"`
}

var (
	themes     = []string{"auto", "light", "dark"}
	densities  = []string{"comfortable", "compact"}
	colourMode = []string{"none", "protanopia", "deuteranopia", "tritanopia"}
	editors    = []string{"wysiwyg", "markdown"}
	homeViews  = []string{"groupedByProject", "gridProjects", "groupedByList"}
	orders     = []string{"byDefault", "alphabetically", "byCreationTime"}
)

func oneOf(field string, v *string, allowed []string) error {
	if v == nil {
		return nil
	}
	for _, a := range allowed {
		if a == *v {
			return nil
		}
	}
	return ops.Invalid(fmt.Sprintf("%s must be one of %s", field, strings.Join(allowed, "|")))
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func init() {
	ops.Register(ops.Op{Name: "user.list", Summary: "List users (admins see everything, others a directory of active users; guests and workers only see accounts that share a board with them)", Method: "GET", Path: "/users", UI: "GET /admin/users"},
		func(e *ops.Env, in ListIn) (UserList, error) {
			limit := in.Limit
			if limit <= 0 || limit > 1000 {
				limit = 1000
			}
			cols := `id,username,name,role,COALESCE(avatar,''),presence,last_seen_at,is_deactivated,is_agent`
			admin := isAdmin(e)
			if admin {
				cols = userCols
			}
			q := `SELECT ` + cols + ` FROM users WHERE deleted_at IS NULL`
			var args []any
			if directoryRestricted(e) { // guests/workers only see accounts they share a board with
				sub, subArgs := visibleUsersSQL(e)
				q += ` AND id IN (` + sub + `)`
				args = append(args, subArgs...)
			}
			if !(admin && in.IncludeDeactivated) {
				q += ` AND is_deactivated=0`
			}
			if in.Q != "" {
				like := "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(in.Q) + "%"
				if admin {
					q += ` AND (name LIKE ? ESCAPE '\' OR username LIKE ? ESCAPE '\' OR email LIKE ? ESCAPE '\')`
					args = append(args, like, like, like)
				} else {
					q += ` AND (name LIKE ? ESCAPE '\' OR username LIKE ? ESCAPE '\')`
					args = append(args, like, like)
				}
			}
			if in.Cursor != "" {
				cName, cID, err := decodeUserCursor(in.Cursor)
				if err != nil {
					return UserList{}, err
				}
				q += ` AND (LOWER(name) > ? OR (LOWER(name) = ? AND id > ?))`
				args = append(args, cName, cName, cID)
			}
			args = append(args, limit+1)
			rows, err := e.DB.QueryContext(e.Ctx, q+` ORDER BY LOWER(name), id LIMIT ?`, args...)
			if err != nil {
				return UserList{}, err
			}
			out := UserList{Items: []*User{}}
			for rows.Next() {
				var u *User
				if admin {
					u, err = scanUser(rows)
				} else {
					u, err = scanDirectoryUser(rows)
				}
				if err != nil {
					rows.Close()
					return out, err
				}
				out.Items = append(out.Items, u)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return out, err
			}
			rows.Close()
			if len(out.Items) > limit {
				last := out.Items[limit-1]
				out.NextCursor = encodeUserCursor(last.Name, last.ID)
				out.Items = out.Items[:limit]
			}
			if !admin && e.User != nil {
				for i, u := range out.Items {
					if u.ID == e.User.UserID {
						if full, err := loadUser(e, u.ID); err == nil {
							out.Items[i] = full
						}
					}
				}
			}
			return out, nil
		})

	ops.Register(ops.Op{Name: "user.get", Summary: "Get one user", Method: "GET", Path: "/users/{id}", UI: "GET /admin/users"},
		func(e *ops.Env, in IDIn) (*User, error) {
			if in.ID == "me" && e.User != nil {
				in.ID = e.User.UserID
			}
			u, err := loadUser(e, in.ID)
			if err != nil {
				return nil, err
			}
			if directoryRestricted(e) && !visibleUserIDs(e)[u.ID] {
				return nil, ops.NotFound("user")
			}
			return redact(e, u), nil
		})

	ops.Register(ops.Op{Name: "user.update", Summary: "Update profile fields (phone, organization, public display privacy); name, email and role are managed by the identity provider", Method: "PATCH", Path: "/users/{id}", UI: "POST /ui/settings/profile (self) and POST /ui/admin/users/{id} (admin)"},
		func(e *ops.Env, in UpdateIn) (*User, error) {
			id, err := resolve(e, in.ID, false)
			if err != nil {
				return nil, err
			}
			if in.PublicNameMode != nil {
				switch *in.PublicNameMode {
				case "default", "alias", "anonymous":
				default:
					return nil, ops.Invalid("publicNameMode must be default, alias or anonymous")
				}
			}
			if in.PublicDisplayName != nil {
				if err := ops.CheckLen("publicDisplayName", strings.TrimSpace(*in.PublicDisplayName), 80); err != nil {
					return nil, err
				}
			}
			var sets []string
			var args []any
			if in.Phone != nil {
				sets = append(sets, "phone=?")
				args = append(args, ptrEmpty(in.Phone))
			}
			if in.Organization != nil {
				sets = append(sets, "organization=?")
				args = append(args, ptrEmpty(in.Organization))
			}
			if in.PublicNameMode != nil {
				sets = append(sets, "public_name_mode=?")
				args = append(args, *in.PublicNameMode)
			}
			if in.PublicDisplayName != nil {
				sets = append(sets, "public_display_name=?")
				args = append(args, strings.TrimSpace(*in.PublicDisplayName))
			}
			if len(sets) > 0 {
				sets = append(sets, "updated_at=?")
				args = append(args, db.Now(), id)
				res, err := e.DB.ExecContext(e.Ctx, `UPDATE users SET `+strings.Join(sets, ",")+` WHERE id=? AND deleted_at IS NULL`, args...)
				if err != nil {
					return nil, err
				}
				if n, _ := res.RowsAffected(); n == 0 {
					return nil, ops.NotFound("user")
				}
			}
			u, err := loadUser(e, id)
			if err != nil {
				return nil, err
			}
			publish(e, "user.updated", id)
			return u, nil
		})

	ops.Register(ops.Op{Name: "user.preferences.update", Summary: "Update language, theme, density, colour-blind mode, auto-logout, editor mode, home view, project order and subscription defaults", Method: "PATCH", Path: "/users/{id}/preferences", UI: "POST /ui/settings/preferences"},
		func(e *ops.Env, in PrefsIn) (*User, error) {
			id, err := resolve(e, in.ID, false)
			if err != nil {
				return nil, err
			}
			for _, c := range []error{oneOf("theme", in.Theme, themes), oneOf("cardDensity", in.CardDensity, densities), oneOf("colourBlindMode", in.ColourBlindMode, colourMode),
				oneOf("defaultEditorMode", in.DefaultEditorMode, editors), oneOf("defaultHomeView", in.DefaultHomeView, homeViews), oneOf("defaultProjectsOrder", in.DefaultProjectsOrder, orders)} {
				if c != nil {
					return nil, c
				}
			}
			if in.AutoLogoutMinutes != nil && (*in.AutoLogoutMinutes < 0 || *in.AutoLogoutMinutes > 525600) {
				return nil, ops.Invalid("autoLogoutMinutes out of range")
			}
			if in.LiveToastSeconds != nil && *in.LiveToastSeconds != 0 && (*in.LiveToastSeconds < 3 || *in.LiveToastSeconds > 60) {
				return nil, ops.Invalid("liveToastSeconds must be 0 (default) or between 3 and 60")
			}
			if in.Timezone != nil {
				tz := strings.TrimSpace(*in.Timezone)
				if tz != "" {
					if len(tz) > 64 || strings.EqualFold(tz, "Local") {
						return nil, ops.Invalid("invalid timezone")
					}
					if _, err := time.LoadLocation(tz); err != nil {
						return nil, ops.Invalid("unknown IANA timezone: " + tz)
					}
				}
			}
			sets, args := []string{}, []any{}
			add := func(col string, v any) { sets = append(sets, col+"=?"); args = append(args, v) }
			if in.Language != nil {
				add("language", ptrEmpty(in.Language))
			}
			if in.Theme != nil {
				add("theme", *in.Theme)
			}
			if in.CardDensity != nil {
				add("card_density", *in.CardDensity)
			}
			if in.ColourBlindMode != nil {
				add("colour_blind_mode", *in.ColourBlindMode)
			}
			if in.AutoLogoutMinutes != nil {
				if *in.AutoLogoutMinutes == 0 {
					add("auto_logout_minutes", nil)
				} else {
					add("auto_logout_minutes", *in.AutoLogoutMinutes)
				}
			}
			if in.DefaultEditorMode != nil {
				add("default_editor_mode", *in.DefaultEditorMode)
			}
			if in.DefaultHomeView != nil {
				add("default_home_view", *in.DefaultHomeView)
			}
			if in.DefaultProjectsOrder != nil {
				add("default_projects_order", *in.DefaultProjectsOrder)
			}
			if in.SubscribeOwnCards != nil {
				add("subscribe_own_cards", b2i(*in.SubscribeOwnCards))
			}
			if in.SubscribeToCardWhenCommenting != nil {
				add("subscribe_to_card_when_commenting", b2i(*in.SubscribeToCardWhenCommenting))
			}
			if in.TurnOffRecentCardHighlighting != nil {
				add("turn_off_recent_card_highlighting", b2i(*in.TurnOffRecentCardHighlighting))
			}
			if in.EnableFavoritesByDefault != nil {
				add("enable_favorites_by_default", b2i(*in.EnableFavoritesByDefault))
			}
			if in.Timezone != nil {
				add("timezone", strings.TrimSpace(*in.Timezone))
			}
			if in.LiveToastSeconds != nil {
				add("live_toast_seconds", *in.LiveToastSeconds)
			}
			if len(sets) > 0 {
				add("updated_at", db.Now())
				args = append(args, id)
				if _, err := e.DB.ExecContext(e.Ctx, `UPDATE users SET `+strings.Join(sets, ",")+` WHERE id=?`, args...); err != nil {
					return nil, err
				}
			}
			publish(e, "user.updated", id)
			return loadUser(e, id)
		})

	ops.Register(ops.Op{Name: "user.avatar.update", Summary: "Upload a new avatar (resized to 256px PNG)", Method: "PUT", MaxBody: 6 << 20, Path: "/users/{id}/avatar", UI: "POST /ui/settings/avatar"},
		func(e *ops.Env, in AvatarIn) (*User, error) {
			id, err := resolve(e, in.ID, false)
			if err != nil {
				return nil, err
			}
			var canonID string
			if err := e.DB.QueryRowContext(e.Ctx, `SELECT id FROM users WHERE id=? AND deleted_at IS NULL`, id).Scan(&canonID); err != nil {
				if db.IsNoRows(err) {
					return nil, ops.NotFound("user")
				}
				return nil, err
			}
			if !safeAvatarID(canonID) {
				return nil, ops.Invalid("invalid user id")
			}
			id = canonID
			if in.File == nil {
				return nil, ops.Invalid("file is required")
			}
			avatarBytes, err := in.File.Bytes()
			if err != nil {
				return nil, err
			}
			png, err := normalizeAvatar(avatarBytes)
			if err != nil {
				return nil, ops.Invalid(err.Error())
			}
			dir := filepath.Join(dataDir(e), "files", "avatars")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
			name := id + "-" + db.Token(4) + ".png"
			dest, err := avatarPath(dir, name)
			if err != nil {
				return nil, ops.Invalid("invalid avatar path")
			}
			if err := os.WriteFile(dest, png, 0o644); err != nil {
				return nil, err
			}
			var oldFile string
			err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
				if err := tx.QueryRowContext(e.Ctx, `SELECT COALESCE(avatar,'') FROM users WHERE id=? AND deleted_at IS NULL`, id).Scan(&oldFile); err != nil {
					if db.IsNoRows(err) {
						return ops.NotFound("user")
					}
					return err
				}
				_, err := tx.ExecContext(e.Ctx, `UPDATE users SET avatar=?,updated_at=? WHERE id=?`, name, db.Now(), id)
				return err
			})
			if err != nil {
				_ = os.Remove(dest)
				return nil, err
			}
			removeAvatarFilename(e, oldFile)
			publish(e, "user.updated", id)
			return loadUser(e, id)
		})

	ops.Register(ops.Op{Name: "user.avatar.delete", Summary: "Remove a user's avatar", Method: "DELETE", Path: "/users/{id}/avatar", UI: "POST /ui/settings/avatar/delete"},
		func(e *ops.Env, in IDIn) (*User, error) {
			id, err := resolve(e, in.ID, false)
			if err != nil {
				return nil, err
			}
			var oldFile string
			err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
				if err := tx.QueryRowContext(e.Ctx, `SELECT COALESCE(avatar,'') FROM users WHERE id=? AND deleted_at IS NULL`, id).Scan(&oldFile); err != nil {
					if db.IsNoRows(err) {
						return ops.NotFound("user")
					}
					return err
				}
				_, err := tx.ExecContext(e.Ctx, `UPDATE users SET avatar=NULL,updated_at=? WHERE id=?`, db.Now(), id)
				return err
			})
			if err != nil {
				return nil, err
			}
			removeAvatarFilename(e, oldFile)
			publish(e, "user.updated", id)
			return loadUser(e, id)
		})

	ops.Register(ops.Op{Name: "user.avatar.get", Summary: "Download a user's avatar image", Method: "GET", Path: "/users/{id}/avatar", Binary: true, UI: "GET /avatars/{id}"},
		func(e *ops.Env, in IDIn) (*ops.Stream, error) {
			if in.ID == "me" && e.User != nil {
				in.ID = e.User.UserID
			}
			var f string
			if e.DB.QueryRowContext(e.Ctx, `SELECT COALESCE(avatar,'') FROM users WHERE id=? AND deleted_at IS NULL`, in.ID).Scan(&f) != nil || f == "" {
				return nil, ops.NotFound("avatar")
			}
			base := filepath.Base(f)
			dest, err := avatarPath(filepath.Join(dataDir(e), "files", "avatars"), base)
			if err != nil {
				return nil, ops.NotFound("avatar")
			}
			b, err := os.ReadFile(dest)
			if err != nil {
				return nil, ops.NotFound("avatar")
			}
			return &ops.Stream{Name: base, ContentType: "image/png", Data: b}, nil
		})

	// Deactivation is a reversible account pause: active sessions are deleted and
	// authenticate() rejects API keys while is_deactivated=1, but API key rows are
	// intentionally preserved so user.activate restores access without re-minting
	// (see TestDeactivatedUsersKeysStop). For permanent credential revocation
	// (offboarding or identity handover), use apikey.revoke (all=true), user.relink,
	// or user.delete.
	ops.Register(ops.Op{Name: "user.deactivate", Summary: "Deactivate a user (reversible pause: ends sessions and blocks login and API key auth while deactivated; keys are preserved for user.activate — use apikey.revoke or user.relink to permanently revoke keys)", Method: "POST", Path: "/users/{id}/deactivate", Auth: ops.AuthAdmin, Destructive: true, UI: "POST /ui/admin/users/{id}/deactivate"},
		func(e *ops.Env, in IDIn) (*User, error) {
			u, err := loadUser(e, in.ID)
			if err != nil {
				return nil, err
			}
			if u.ID == e.User.UserID {
				return nil, ops.Conflict("you cannot deactivate yourself")
			}
			var au AuditEntry
			err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
				var name, email, role string
				var isAgent bool
				if err := tx.QueryRowContext(e.Ctx, `SELECT name,email,role,is_agent FROM users WHERE id=? AND deleted_at IS NULL`, u.ID).Scan(&name, &email, &role, &isAgent); err != nil {
					if db.IsNoRows(err) {
						return ops.NotFound("user")
					}
					return err
				}
				if role == "admin" && !isAgent && countOtherAdmins(e.Ctx, tx, u.ID) == 0 {
					return ops.Conflict("cannot deactivate the last administrator")
				}
				if _, err := tx.ExecContext(e.Ctx, `UPDATE users SET is_deactivated=1,presence='offline',updated_at=? WHERE id=?`, db.Now(), u.ID); err != nil {
					return err
				}
				r, err := tx.ExecContext(e.Ctx, `DELETE FROM sessions WHERE user_id=?`, u.ID)
				if err != nil {
					return err
				}
				n, _ := r.RowsAffected()
				kind := "user"
				if isAgent {
					kind = "agent"
				}
				au = AuditEntry{Action: AuditUserDeactivate, TargetKind: kind, TargetID: u.ID, TargetName: name, TargetEmail: email,
					Details: map[string]any{"sessionsEnded": n}, Source: auditSource(e)}
				auditActor(e.Ctx, tx, e.User, &au)
				return writeAudit(e.Ctx, tx, &au)
			})
			if err != nil {
				return nil, err
			}
			logAudit(au)
			publish(e, "user.updated", u.ID)
			return loadUser(e, u.ID)
		})

	ops.Register(ops.Op{Name: "user.activate", Summary: "Re-activate a deactivated user", Method: "POST", Path: "/users/{id}/activate", Auth: ops.AuthAdmin, Destructive: true, UI: "POST /ui/admin/users/{id}/activate"},
		func(e *ops.Env, in IDIn) (*User, error) {
			u, err := loadUser(e, in.ID)
			if err != nil {
				return nil, err
			}
			var au AuditEntry
			err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
				var name, email string
				var isAgent bool
				if err := tx.QueryRowContext(e.Ctx, `SELECT name,email,is_agent FROM users WHERE id=? AND deleted_at IS NULL`, u.ID).Scan(&name, &email, &isAgent); err != nil {
					if db.IsNoRows(err) {
						return ops.NotFound("user")
					}
					return err
				}
				if _, err := tx.ExecContext(e.Ctx, `UPDATE users SET is_deactivated=0,updated_at=? WHERE id=?`, db.Now(), u.ID); err != nil {
					return err
				}
				kind := "user"
				if isAgent {
					kind = "agent"
				}
				au = AuditEntry{Action: AuditUserActivate, TargetKind: kind, TargetID: u.ID, TargetName: name, TargetEmail: email,
					Details: map[string]any{}, Source: auditSource(e)}
				auditActor(e.Ctx, tx, e.User, &au)
				return writeAudit(e.Ctx, tx, &au)
			})
			if err != nil {
				return nil, err
			}
			logAudit(au)
			publish(e, "user.updated", u.ID)
			return loadUser(e, u.ID)
		})

	ops.Register(ops.Op{Name: "user.delete", Summary: "Permanently delete a user", Method: "DELETE", Path: "/users/{id}", Auth: ops.AuthAdmin, UI: "POST /ui/admin/users/{id}/delete"},
		func(e *ops.Env, in IDIn) (*User, error) {
			u, err := loadUser(e, in.ID)
			if err != nil {
				return nil, err
			}
			if u.ID == e.User.UserID {
				return nil, ops.Conflict("you cannot delete yourself")
			}
			var avatarFile string
			var au AuditEntry
			err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
				var name, email, role string
				var isAgent bool
				if err := tx.QueryRowContext(e.Ctx, `SELECT name,email,role,is_agent,COALESCE(avatar,'') FROM users WHERE id=? AND deleted_at IS NULL`, u.ID).Scan(&name, &email, &role, &isAgent, &avatarFile); err != nil {
					if db.IsNoRows(err) {
						return ops.NotFound("user")
					}
					return err
				}
				if role == "admin" && !isAgent && countOtherAdmins(e.Ctx, tx, u.ID) == 0 {
					return ops.Conflict("cannot delete the last administrator")
				}
				kind := "user"
				if isAgent {
					kind = "agent"
				}
				au = AuditEntry{Action: AuditUserDelete, TargetKind: kind, TargetID: u.ID, TargetName: name, TargetEmail: email,
					Details: map[string]any{"role": role}, Source: auditSource(e)}
				auditActor(e.Ctx, tx, e.User, &au)
				if _, err := tx.ExecContext(e.Ctx, `DELETE FROM users WHERE id=?`, u.ID); err != nil {
					return err
				}
				return writeAudit(e.Ctx, tx, &au)
			})
			if err != nil {
				return nil, err
			}
			logAudit(au)
			removeAvatarFilename(e, avatarFile)
			publish(e, "user.deleted", u.ID)
			return u, nil
		})
}
