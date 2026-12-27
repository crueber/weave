package boards

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/config"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/realtime"
)

const (
	maxPublicInboxRulesLen   = 4000
	maxPublicInboxNameLen    = 120
	maxPublicInboxContactLen = 200
	publicInboxFooterReserve = 512
)

// PublicInboxConfig holds a board manager's view of public inbox settings, including inheritance.
type PublicInboxConfig struct {
	BoardID           string `json:"boardId"`
	Enabled           bool   `json:"enabled"`
	Token             string `json:"token,omitempty"`
	HasInbox          bool   `json:"hasInbox"`
	Rules             string `json:"rules,omitempty"`
	RulesOverride     bool   `json:"rulesOverride,omitempty"`
	RulesInherited    bool   `json:"rulesInherited,omitempty"`
	RulesSource       string `json:"rulesSource,omitempty"`
	CooldownSec       int    `json:"cooldownSec"`
	CooldownOverride  bool   `json:"cooldownOverride,omitempty"`
	CooldownInherited bool   `json:"cooldownInherited,omitempty"`
	CooldownSource    string `json:"cooldownSource,omitempty"`
	HourlyLimit       int    `json:"hourlyLimit"`
	HourlyOverride    bool   `json:"hourlyOverride,omitempty"`
	HourlyInherited   bool   `json:"hourlyInherited,omitempty"`
	HourlySource      string `json:"hourlySource,omitempty"`
}

// PublicInboxPageInfo is the public-safe metadata returned for /public/inbox/{token} and /submit/{token}.
type PublicInboxPageInfo struct {
	BoardName   string `json:"boardName"`
	Rules       string `json:"rules,omitempty"`
	CooldownSec int    `json:"cooldownSec"`
	HourlyLimit int    `json:"hourlyLimit"`
}

type PublicInboxSetIn struct {
	ID              string  `path:"id" required:"true"`
	Enabled         *bool   `json:"enabled,omitempty" desc:"enable or disable the board's standalone public submission page (auto-enables board Inbox when turned on)"`
	Rotate          bool    `json:"rotate,omitempty" desc:"rotate the secret submission link token while keeping the public inbox enabled"`
	Rules           *string `json:"rules,omitempty" desc:"optional Markdown submission rules for visitors (max 4000 chars); blank hides custom rules when overridden"`
	InheritRules    *bool   `json:"inheritRules,omitempty" desc:"set true to clear this board's rules override and inherit from the parent project"`
	CooldownSec     *int    `json:"cooldownSec,omitempty" desc:"per-visitor cooldown in seconds (5..3600)"`
	InheritCooldown *bool   `json:"inheritCooldown,omitempty" desc:"set true to clear this board's cooldown override and inherit from the parent project"`
	HourlyLimit     *int    `json:"hourlyLimit,omitempty" desc:"per-visitor hourly submission limit (1..120)"`
	InheritHourly   *bool   `json:"inheritHourly,omitempty" desc:"set true to clear this board's hourly limit override and inherit from the parent project"`
}

type PublicInboxGetIn struct {
	Token string `path:"token" required:"true"`
}

type PublicInboxSubmitIn struct {
	Token            string `path:"token" required:"true"`
	Title            string `json:"title" required:"true" desc:"submission title"`
	Description      string `json:"description,omitempty" desc:"optional Markdown details"`
	SubmitterName    string `json:"submitterName,omitempty" desc:"optional visitor name"`
	SubmitterContact string `json:"submitterContact,omitempty" desc:"optional contact info (email, handle, etc.)"`
	Website          string `json:"website,omitempty" desc:"honeypot field (leave empty)"`
}

type PublicInboxSubmitOut struct {
	Accepted bool `json:"accepted"`
}

func registerPublicInboxOps() {
	ops.Register(ops.Op{
		Name:    "board.publicInbox.set",
		Summary: "Configure a board's public inbox submission link, rules, and throttling overrides",
		Method:  "POST",
		Path:    "/boards/{id}/public-inbox",
		UI:      "POST /ui/boards/{id}/public-inbox",
	}, boardPublicInboxSet)

	ops.Register(ops.Op{
		Name:    "board.publicInbox.get",
		Summary: "Read public metadata for a board's anonymous inbox submission page",
		Method:  "GET",
		Path:    "/public/inbox/{token}",
		Auth:    ops.AuthPublic,
		UI:      "GET /submit/{token}",
	}, boardPublicInboxGet)

	ops.Register(ops.Op{
		Name:    "board.publicInbox.submit",
		Summary: "Submit an anonymous draft card to a board's public inbox",
		Method:  "POST",
		Path:    "/public/inbox/{token}",
		Auth:    ops.AuthPublic,
		MaxBody: 64 << 10,
		UI:      "POST /submit/{token}",
	}, boardPublicInboxSubmit)
}

func loadPublicInboxConfig(ctx context.Context, d *db.DB, boardID string) (PublicInboxConfig, error) {
	var (
		projectID                   string
		enabled, hasInbox           bool
		token                       string
		rulesNS                     sql.NullString
		rulesOvr                    bool
		cdNI                        sql.NullInt64
		cdOvr                       bool
		hrNI                        sql.NullInt64
		hrOvr                       bool
	)
	err := d.QueryRowContext(ctx, `SELECT project_id, COALESCE(public_inbox_enabled,0), COALESCE(public_inbox_token,''),
		COALESCE(has_inbox,0), public_inbox_rules, COALESCE(public_inbox_rules_override,0),
		public_inbox_cooldown_sec, COALESCE(public_inbox_cooldown_override,0),
		public_inbox_hourly_limit, COALESCE(public_inbox_hourly_override,0)
		FROM boards WHERE id=?`, boardID).Scan(
		&projectID, &enabled, &token, &hasInbox,
		&rulesNS, &rulesOvr, &cdNI, &cdOvr, &hrNI, &hrOvr,
	)
	if err == sql.ErrNoRows {
		return PublicInboxConfig{}, ops.NotFound("board")
	}
	if err != nil {
		return PublicInboxConfig{}, err
	}

	cfg := PublicInboxConfig{
		BoardID:  boardID,
		Enabled:  enabled,
		Token:    token,
		HasInbox: hasInbox,
	}

	// Rules: board explicit override wins, else inherit from project chain.
	if rulesOvr {
		cfg.Rules = rulesNS.String
		cfg.RulesOverride = true
	} else {
		eff := db.EffectivePublicInboxRules(ctx, d, projectID)
		cfg.Rules = eff.Value
		cfg.RulesInherited = eff.Value != ""
		cfg.RulesSource = eff.SourceName
	}

	// Cooldown seconds: board explicit override wins, else inherit from project chain (default 30s).
	if cdOvr && cdNI.Valid && cdNI.Int64 > 0 {
		cfg.CooldownSec = int(cdNI.Int64)
		cfg.CooldownOverride = true
	} else {
		eff := db.EffectivePublicInboxCooldown(ctx, d, projectID)
		cfg.CooldownSec = eff.Value
		cfg.CooldownInherited = true
		cfg.CooldownSource = eff.SourceName
	}

	// Hourly limit: board explicit override wins, else inherit from project chain (default 5/hr).
	if hrOvr && hrNI.Valid && hrNI.Int64 > 0 {
		cfg.HourlyLimit = int(hrNI.Int64)
		cfg.HourlyOverride = true
	} else {
		eff := db.EffectivePublicInboxHourlyLimit(ctx, d, projectID)
		cfg.HourlyLimit = eff.Value
		cfg.HourlyInherited = true
		cfg.HourlySource = eff.SourceName
	}

	return cfg, nil
}

func boardPublicInboxSet(e *ops.Env, in PublicInboxSetIn) (PublicInboxConfig, error) {
	if err := authz.RequireBoard(e, in.ID, authz.Manage); err != nil {
		return PublicInboxConfig{}, err
	}
	if in.Rules != nil {
		trimmed := strings.TrimSpace(*in.Rules)
		if utf8.RuneCountInString(trimmed) > maxPublicInboxRulesLen {
			return PublicInboxConfig{}, ops.Invalid(fmt.Sprintf("rules cannot exceed %d characters", maxPublicInboxRulesLen))
		}
		in.Rules = &trimmed
	}
	if in.CooldownSec != nil && (*in.CooldownSec < 5 || *in.CooldownSec > 3600) {
		return PublicInboxConfig{}, ops.Invalid("cooldown must be between 5 and 3600 seconds")
	}
	if in.HourlyLimit != nil && (*in.HourlyLimit < 1 || *in.HourlyLimit > 120) {
		return PublicInboxConfig{}, ops.Invalid("hourly limit must be between 1 and 120 submissions")
	}

	var (
		projectID              string
		isTpl, wasEnabled      bool
		hasInbox               bool
		curTok                 sql.NullString
		curRules               sql.NullString
		curRulesOvr            bool
		curCD                  sql.NullInt64
		curCDOvr               bool
		curHR                  sql.NullInt64
		curHROvr               bool
	)
	err := e.DB.QueryRowContext(e.Ctx, `SELECT project_id, is_template, COALESCE(public_inbox_enabled,0),
		COALESCE(has_inbox,0), public_inbox_token,
		public_inbox_rules, COALESCE(public_inbox_rules_override,0),
		public_inbox_cooldown_sec, COALESCE(public_inbox_cooldown_override,0),
		public_inbox_hourly_limit, COALESCE(public_inbox_hourly_override,0)
		FROM boards WHERE id=?`, in.ID).Scan(
		&projectID, &isTpl, &wasEnabled, &hasInbox, &curTok,
		&curRules, &curRulesOvr, &curCD, &curCDOvr, &curHR, &curHROvr,
	)
	if err == sql.ErrNoRows {
		return PublicInboxConfig{}, ops.NotFound("board")
	}
	if err != nil {
		return PublicInboxConfig{}, err
	}
	if isTpl {
		return PublicInboxConfig{}, ops.Invalid("template boards cannot have a public inbox link")
	}

	nextEnabled := wasEnabled
	if in.Enabled != nil {
		nextEnabled = *in.Enabled
	}
	nextHasInbox := hasInbox
	var nextTok any
	if curTok.Valid && curTok.String != "" {
		nextTok = curTok.String
	}
	if nextEnabled {
		if !wasEnabled || !curTok.Valid || curTok.String == "" || in.Rotate {
			nextTok = db.Token(16)
		}
		if !wasEnabled && in.Enabled != nil && *in.Enabled {
			nextHasInbox = true
		}
	} else {
		nextTok = nil
	}

	var nextRules any
	nextRulesOvr := curRulesOvr
	if curRules.Valid {
		nextRules = curRules.String
	}
	if in.InheritRules != nil && *in.InheritRules {
		nextRules, nextRulesOvr = nil, false
	} else if in.Rules != nil {
		if *in.Rules == "" {
			nextRules = nil
		} else {
			nextRules = *in.Rules
		}
		nextRulesOvr = true
	}

	var nextCD any
	nextCDOvr := curCDOvr
	if curCD.Valid {
		nextCD = curCD.Int64
	}
	if in.InheritCooldown != nil && *in.InheritCooldown {
		nextCD, nextCDOvr = nil, false
	} else if in.CooldownSec != nil {
		nextCD, nextCDOvr = *in.CooldownSec, true
	}

	var nextHR any
	nextHROvr := curHROvr
	if curHR.Valid {
		nextHR = curHR.Int64
	}
	if in.InheritHourly != nil && *in.InheritHourly {
		nextHR, nextHROvr = nil, false
	} else if in.HourlyLimit != nil {
		nextHR, nextHROvr = *in.HourlyLimit, true
	}

	_, err = e.DB.ExecContext(e.Ctx, `UPDATE boards SET
		public_inbox_enabled=?, public_inbox_token=?, has_inbox=?,
		public_inbox_rules=?, public_inbox_rules_override=?,
		public_inbox_cooldown_sec=?, public_inbox_cooldown_override=?,
		public_inbox_hourly_limit=?, public_inbox_hourly_override=?,
		updated_at=? WHERE id=?`,
		nextEnabled, nextTok, nextHasInbox,
		nextRules, nextRulesOvr,
		nextCD, nextCDOvr,
		nextHR, nextHROvr,
		db.Now(), in.ID,
	)
	if err != nil {
		return PublicInboxConfig{}, err
	}

	// Never put publicInboxToken in events.
	emit(e, "boardUpdate", "board.updated", in.ID, map[string]any{
		"id":                 in.ID,
		"publicInboxEnabled": nextEnabled,
		"hasInbox":           nextHasInbox,
	})
	if e.Hub != nil && projectID != "" {
		e.Hub.Publish(projectEvent("board.updated", projectID, in.ID))
	}
	return loadPublicInboxConfig(e.Ctx, e.DB, in.ID)
}

func resolvePublicInboxBoard(ctx context.Context, d *db.DB, token string) (boardID, boardName string, cfg PublicInboxConfig, err error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return "", "", PublicInboxConfig{}, ops.NotFound("board")
	}
	err = d.QueryRowContext(ctx, `SELECT id, name FROM boards WHERE public_inbox_token=? AND COALESCE(public_inbox_enabled,0)=1 AND is_template=0`, token).
		Scan(&boardID, &boardName)
	if err != nil {
		return "", "", PublicInboxConfig{}, ops.NotFound("board")
	}
	cfg, err = loadPublicInboxConfig(ctx, d, boardID)
	if err != nil {
		return "", "", PublicInboxConfig{}, err
	}
	return boardID, boardName, cfg, nil
}

func boardPublicInboxGet(e *ops.Env, in PublicInboxGetIn) (PublicInboxPageInfo, error) {
	_, name, cfg, err := resolvePublicInboxBoard(e.Ctx, e.DB, in.Token)
	if err != nil {
		return PublicInboxPageInfo{}, err
	}
	return PublicInboxPageInfo{
		BoardName:   name,
		Rules:       cfg.Rules,
		CooldownSec: cfg.CooldownSec,
		HourlyLimit: cfg.HourlyLimit,
	}, nil
}

func publicInboxConfig(e *ops.Env) config.Config {
	if c, ok := e.Svc["config"].(config.Config); ok {
		return c
	}
	if cp, ok := e.Svc["config"].(*config.Config); ok && cp != nil {
		return *cp
	}
	return config.Load()
}

func publicInboxClientIP(r *http.Request, trustProxy bool) string {
	if r == nil {
		return "unknown"
	}
	if trustProxy {
		if f := r.Header.Get("X-Forwarded-For"); f != "" {
			first, _, _ := strings.Cut(f, ",")
			if ip := strings.TrimSpace(first); ip != "" {
				return ip
			}
		}
	}
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && h != "" {
		return h
	}
	if strings.TrimSpace(r.RemoteAddr) != "" {
		return strings.TrimSpace(r.RemoteAddr)
	}
	return "unknown"
}

func hashPublicInboxIP(ip, secret string) string {
	key := []byte(secret)
	if len(key) == 0 {
		key = []byte("weave-public-inbox-default")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("public-inbox:" + ip))
	return hex.EncodeToString(mac.Sum(nil))
}

func boardPublicInboxSubmit(e *ops.Env, in PublicInboxSubmitIn) (PublicInboxSubmitOut, error) {
	boardID, _, cfg, err := resolvePublicInboxBoard(e.Ctx, e.DB, in.Token)
	if err != nil {
		return PublicInboxSubmitOut{}, err
	}

	// Honeypot trap: bots fill hidden "website" fields. Silently succeed with no draft created.
	if strings.TrimSpace(in.Website) != "" {
		return PublicInboxSubmitOut{Accepted: true}, nil
	}

	title := strings.TrimSpace(in.Title)
	if title == "" {
		return PublicInboxSubmitOut{}, ops.Invalid("title is required")
	}
	if err := ops.CheckLen("title", title, ops.MaxCardNameLen); err != nil {
		return PublicInboxSubmitOut{}, err
	}
	desc := strings.TrimSpace(in.Description)
	if len(desc) > ops.MaxDescBytes-publicInboxFooterReserve {
		return PublicInboxSubmitOut{}, ops.Invalid("details too long")
	}
	name := strings.TrimSpace(in.SubmitterName)
	if utf8.RuneCountInString(name) > maxPublicInboxNameLen {
		return PublicInboxSubmitOut{}, ops.Invalid(fmt.Sprintf("name cannot exceed %d characters", maxPublicInboxNameLen))
	}
	contact := strings.TrimSpace(in.SubmitterContact)
	if utf8.RuneCountInString(contact) > maxPublicInboxContactLen {
		return PublicInboxSubmitOut{}, ops.Invalid(fmt.Sprintf("contact cannot exceed %d characters", maxPublicInboxContactLen))
	}

	// Auto-ensure has_inbox=1 on active submission if an external action cleared it while enabled.
	appCfg := publicInboxConfig(e)
	ipHash := hashPublicInboxIP(publicInboxClientIP(e.Req, appCfg.TrustProxy), appCfg.SecretKey)
	nowT := time.Now().UTC()
	nowStr := nowT.Format(time.RFC3339)
	hourAgoStr := nowT.Add(-time.Hour).Format(time.RFC3339)
	pruneBeforeStr := nowT.Add(-2 * time.Hour).Format(time.RFC3339)
	subID := db.NewID()

	err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
		if appCfg.PublicInboxMaxDrafts > 0 {
			var openDrafts int
			if err := tx.QueryRowContext(e.Ctx, `SELECT COUNT(*) FROM cards WHERE board_id=? AND is_draft=1 AND is_template=0`, boardID).Scan(&openDrafts); err != nil {
				return err
			}
			if openDrafts >= appCfg.PublicInboxMaxDrafts {
				return ops.TooManyRequests("This board's inbox is currently full. Please try again later.", 60)
			}
		}

		// 1. Per-IP cooldown check.
		if cfg.CooldownSec > 0 {
			var lastCreated string
			err := tx.QueryRowContext(e.Ctx, `SELECT created_at FROM public_inbox_submissions WHERE board_id=? AND ip_hash=? ORDER BY created_at DESC, id DESC LIMIT 1`, boardID, ipHash).Scan(&lastCreated)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			if err == nil {
				if lastT, perr := time.Parse(time.RFC3339, lastCreated); perr == nil {
					elapsed := nowT.Sub(lastT)
					cd := time.Duration(cfg.CooldownSec) * time.Second
					if elapsed < cd {
						retry := int((cd - elapsed + time.Second - 1) / time.Second)
						if retry < 1 {
							retry = 1
						}
						return ops.TooManyRequests(fmt.Sprintf("Please wait %d seconds before submitting again.", retry), retry)
					}
				}
			}
		}

		// 2. Per-IP hourly limit check.
		if cfg.HourlyLimit > 0 {
			var ipHourCount int
			var oldestStr sql.NullString
			if err := tx.QueryRowContext(e.Ctx, `SELECT COUNT(*), MIN(created_at) FROM public_inbox_submissions WHERE board_id=? AND ip_hash=? AND created_at>=?`, boardID, ipHash, hourAgoStr).Scan(&ipHourCount, &oldestStr); err != nil {
				return err
			}
			if ipHourCount >= cfg.HourlyLimit {
				retry := 60
				if oldestStr.Valid {
					if oldT, perr := time.Parse(time.RFC3339, oldestStr.String); perr == nil {
						rem := int((oldT.Add(time.Hour).Sub(nowT) + time.Second - 1) / time.Second)
						if rem > retry {
							retry = rem
						}
					}
				}
				return ops.TooManyRequests("You have reached the hourly submission limit for this board. Please try again later.", retry)
			}
		}

		// 3. Per-board hourly flood cap check.
		if appCfg.PublicInboxBoardHourlyCap > 0 {
			var boardHourCount int
			if err := tx.QueryRowContext(e.Ctx, `SELECT COUNT(*) FROM public_inbox_submissions WHERE board_id=? AND created_at>=?`, boardID, hourAgoStr).Scan(&boardHourCount); err != nil {
				return err
			}
			if boardHourCount >= appCfg.PublicInboxBoardHourlyCap {
				return ops.TooManyRequests("This board has received too many submissions this hour. Please try again later.", 60)
			}
		}

		if _, err := tx.ExecContext(e.Ctx, `INSERT INTO public_inbox_submissions(id,board_id,ip_hash,created_at) VALUES(?,?,?,?)`, subID, boardID, ipHash, nowStr); err != nil {
			return err
		}
		_, _ = tx.ExecContext(e.Ctx, `DELETE FROM public_inbox_submissions WHERE board_id=? AND created_at<?`, boardID, pruneBeforeStr)
		return nil
	})
	if err != nil {
		return PublicInboxSubmitOut{}, err
	}

	fullDesc := desc
	if name != "" || contact != "" {
		var footer []string
		if name != "" {
			footer = append(footer, "Submitted by: "+name)
		}
		if contact != "" {
			footer = append(footer, "Contact: "+contact)
		}
		if fullDesc != "" {
			fullDesc += "\n\n---\n\n" + strings.Join(footer, "  \n")
		} else {
			fullDesc = strings.Join(footer, "  \n")
		}
	}

	if CreatePublicDraft == nil {
		_, _ = e.DB.ExecContext(e.Ctx, `DELETE FROM public_inbox_submissions WHERE id=?`, subID)
		return PublicInboxSubmitOut{}, fmt.Errorf("CreatePublicDraft hook is not registered")
	}
	if err := CreatePublicDraft(e, boardID, title, fullDesc, appCfg.PublicInboxMaxDrafts); err != nil {
		_, _ = e.DB.ExecContext(e.Ctx, `DELETE FROM public_inbox_submissions WHERE id=?`, subID)
		return PublicInboxSubmitOut{}, err
	}

	// Best-effort publish inbox update for signed-in board viewers watching Inbox count live.
	if e.Hub != nil {
		e.Hub.Publish(realtime.Event{Name: "board.updated", Room: "board:" + boardID, Data: map[string]any{"id": boardID}})
	}
	return PublicInboxSubmitOut{Accepted: true}, nil
}
