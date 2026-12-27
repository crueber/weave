package db

import (
	"context"
	"database/sql"
	"encoding/json"
)

// MaxProjectChain bounds ancestor recursive CTE walks (exceeds HardMaxProjectDepth=20).
const MaxProjectChain = 22

// ProjectQuerier matches *db.DB and *sql.Tx for inheritance helpers.
type ProjectQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// EffectiveBool describes a boolean project setting resolved across ancestor overrides.
type EffectiveBool struct {
	Value      bool
	Inherited  bool
	Override   bool
	SourceID   string
	SourceName string
}

// EffectivePrompt describes an agent_prompt setting resolved across ancestor overrides.
type EffectivePrompt struct {
	Prompt     string
	Inherited  bool
	Override   bool
	SourceID   string
	SourceName string
}

// EffectiveBackground describes background settings resolved across ancestor overrides.
type EffectiveBackground struct {
	Type       string
	Color      string
	Gradient   string
	ImageID    string
	Inherited  bool
	Override   bool
	SourceID   string
	SourceName string
}

// EffectiveStringList describes a string-slice project setting resolved across ancestor overrides.
type EffectiveStringList struct {
	Values     []string
	Inherited  bool
	Override   bool
	SourceID   string
	SourceName string
}

// EffectiveString describes a nullable text project setting resolved across ancestor overrides.
type EffectiveString struct {
	Value      string
	Inherited  bool
	Override   bool
	SourceID   string
	SourceName string
}

// EffectiveInt describes an integer project setting resolved across ancestor overrides (with a built-in default).
type EffectiveInt struct {
	Value      int
	Inherited  bool
	Override   bool
	SourceID   string
	SourceName string
}

const (
	// DefaultPublicInboxCooldownSec is the default per-IP cooldown (1 submission every 30s) for public inbox forms.
	DefaultPublicInboxCooldownSec = 30
	// DefaultPublicInboxHourlyLimit is the default per-IP hourly submission cap for public inbox forms.
	DefaultPublicInboxHourlyLimit = 5
)

// ProjectAncestorIDs returns projectID followed by its parent, grandparent, etc.
func ProjectAncestorIDs(ctx context.Context, q ProjectQuerier, projectID string) ([]string, error) {
	if projectID == "" {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx, `WITH RECURSIVE anc(id, parent_id, d) AS (
		SELECT id, parent_id, 0 FROM projects WHERE id=?
		UNION ALL
		SELECT p.id, p.parent_id, anc.d+1 FROM projects p JOIN anc ON p.id=anc.parent_id WHERE anc.d<?
	) SELECT id FROM anc ORDER BY d`, projectID, MaxProjectChain)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

// EffectiveUseProjectLabels resolves use_project_labels across projectID's ancestor chain.
func EffectiveUseProjectLabels(ctx context.Context, q ProjectQuerier, projectID string) EffectiveBool {
	var out EffectiveBool
	if projectID == "" {
		return out
	}
	rows, err := q.QueryContext(ctx, `WITH RECURSIVE anc(id, name, parent_id, val, ovr, d) AS (
		SELECT id, name, parent_id, COALESCE(use_project_labels,0), COALESCE(use_project_labels_override,0), 0 FROM projects WHERE id=?
		UNION ALL
		SELECT p.id, p.name, p.parent_id, COALESCE(p.use_project_labels,0), COALESCE(p.use_project_labels_override,0), anc.d+1
		FROM projects p JOIN anc ON p.id=anc.parent_id WHERE anc.d<?
	) SELECT id, name, parent_id, val, ovr, d FROM anc ORDER BY d`, projectID, MaxProjectChain)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		var parent sql.NullString
		var val, ovr bool
		var d int
		if rows.Scan(&id, &name, &parent, &val, &ovr, &d) != nil {
			continue
		}
		if d == 0 {
			out.Override = ovr
		}
		if ovr || !parent.Valid {
			out.Value = val
			out.Inherited = d > 0
			out.SourceID = id
			out.SourceName = name
			return out
		}
	}
	return out
}

// EffectiveAgentPrompt resolves agent_prompt across projectID's ancestor chain.
func EffectiveAgentPrompt(ctx context.Context, q ProjectQuerier, projectID string) EffectivePrompt {
	var out EffectivePrompt
	if projectID == "" {
		return out
	}
	rows, err := q.QueryContext(ctx, `WITH RECURSIVE anc(id, name, parent_id, val, ovr, d) AS (
		SELECT id, name, parent_id, COALESCE(agent_prompt,''), COALESCE(agent_prompt_override,0), 0 FROM projects WHERE id=?
		UNION ALL
		SELECT p.id, p.name, p.parent_id, COALESCE(p.agent_prompt,''), COALESCE(p.agent_prompt_override,0), anc.d+1
		FROM projects p JOIN anc ON p.id=anc.parent_id WHERE anc.d<?
	) SELECT id, name, parent_id, val, ovr, d FROM anc ORDER BY d`, projectID, MaxProjectChain)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, val string
		var parent sql.NullString
		var ovr bool
		var d int
		if rows.Scan(&id, &name, &parent, &val, &ovr, &d) != nil {
			continue
		}
		if d == 0 {
			out.Override = ovr
		}
		if ovr || !parent.Valid {
			out.Prompt = val
			out.Inherited = d > 0 && val != ""
			out.SourceID = id
			out.SourceName = name
			return out
		}
	}
	return out
}

// EffectiveBackgroundOf resolves background_* across projectID's ancestor chain.
func EffectiveBackgroundOf(ctx context.Context, q ProjectQuerier, projectID string) EffectiveBackground {
	var out EffectiveBackground
	if projectID == "" {
		return out
	}
	rows, err := q.QueryContext(ctx, `WITH RECURSIVE anc(id, name, parent_id, btype, bcol, bgrad, bimg, ovr, d) AS (
		SELECT id, name, parent_id, COALESCE(background_type,''), COALESCE(background_color,''), COALESCE(background_gradient,''), COALESCE(background_image_id,''), COALESCE(background_override,0), 0 FROM projects WHERE id=?
		UNION ALL
		SELECT p.id, p.name, p.parent_id, COALESCE(p.background_type,''), COALESCE(p.background_color,''), COALESCE(p.background_gradient,''), COALESCE(p.background_image_id,''), COALESCE(p.background_override,0), anc.d+1
		FROM projects p JOIN anc ON p.id=anc.parent_id WHERE anc.d<?
	) SELECT id, name, parent_id, btype, bcol, bgrad, bimg, ovr, d FROM anc ORDER BY d`, projectID, MaxProjectChain)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, btype, bcol, bgrad, bimg string
		var parent sql.NullString
		var ovr bool
		var d int
		if rows.Scan(&id, &name, &parent, &btype, &bcol, &bgrad, &bimg, &ovr, &d) != nil {
			continue
		}
		if d == 0 {
			out.Override = ovr
		}
		if ovr || !parent.Valid {
			out.Type = btype
			out.Color = bcol
			out.Gradient = bgrad
			out.ImageID = bimg
			out.Inherited = d > 0 && btype != "" && btype != "none"
			out.SourceID = id
			out.SourceName = name
			return out
		}
	}
	return out
}

// EffectiveLabelIconCategories resolves enabled label_icon_categories across projectID's ancestor chain.
// An explicit override stores a JSON array of category ids (possibly empty); un-overridden roots return defaults.
func EffectiveLabelIconCategories(ctx context.Context, q ProjectQuerier, projectID string, defaults []string) EffectiveStringList {
	var out EffectiveStringList
	copyDefaults := func() []string {
		c := make([]string, len(defaults))
		copy(c, defaults)
		return c
	}
	if projectID == "" {
		out.Values = copyDefaults()
		return out
	}
	rows, err := q.QueryContext(ctx, `WITH RECURSIVE anc(id, name, parent_id, val, ovr, d) AS (
		SELECT id, name, parent_id, COALESCE(label_icon_categories,''), COALESCE(label_icon_categories_override,0), 0 FROM projects WHERE id=?
		UNION ALL
		SELECT p.id, p.name, p.parent_id, COALESCE(p.label_icon_categories,''), COALESCE(p.label_icon_categories_override,0), anc.d+1
		FROM projects p JOIN anc ON p.id=anc.parent_id WHERE anc.d<?
	) SELECT id, name, parent_id, val, ovr, d FROM anc ORDER BY d`, projectID, MaxProjectChain)
	if err != nil {
		out.Values = copyDefaults()
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, val string
		var parent sql.NullString
		var ovr bool
		var d int
		if rows.Scan(&id, &name, &parent, &val, &ovr, &d) != nil {
			continue
		}
		if d == 0 {
			out.Override = ovr
		}
		if ovr || !parent.Valid {
			if ovr && val != "" {
				var vals []string
				if json.Unmarshal([]byte(val), &vals) == nil {
					if vals == nil {
						vals = []string{}
					}
					out.Values = vals
				} else {
					out.Values = copyDefaults()
				}
			} else if val != "" {
				var vals []string
				if json.Unmarshal([]byte(val), &vals) == nil && vals != nil {
					out.Values = vals
				} else {
					out.Values = copyDefaults()
				}
			} else {
				out.Values = copyDefaults()
			}
			out.Inherited = d > 0
			out.SourceID = id
			out.SourceName = name
			return out
		}
	}
	out.Values = copyDefaults()
	return out
}

// EffectivePublicInboxRules resolves public_inbox_rules across projectID's ancestor chain.
func EffectivePublicInboxRules(ctx context.Context, q ProjectQuerier, projectID string) EffectiveString {
	var out EffectiveString
	if projectID == "" {
		return out
	}
	rows, err := q.QueryContext(ctx, `WITH RECURSIVE anc(id, name, parent_id, val, ovr, d) AS (
		SELECT id, name, parent_id, COALESCE(public_inbox_rules,''), COALESCE(public_inbox_rules_override,0), 0 FROM projects WHERE id=?
		UNION ALL
		SELECT p.id, p.name, p.parent_id, COALESCE(p.public_inbox_rules,''), COALESCE(p.public_inbox_rules_override,0), anc.d+1
		FROM projects p JOIN anc ON p.id=anc.parent_id WHERE anc.d<?
	) SELECT id, name, parent_id, val, ovr, d FROM anc ORDER BY d`, projectID, MaxProjectChain)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, val string
		var parent sql.NullString
		var ovr bool
		var d int
		if rows.Scan(&id, &name, &parent, &val, &ovr, &d) != nil {
			continue
		}
		if d == 0 {
			out.Override = ovr
		}
		if ovr || !parent.Valid {
			out.Value = val
			out.Inherited = d > 0 && val != ""
			out.SourceID = id
			out.SourceName = name
			return out
		}
	}
	return out
}

// effectiveProjectInt resolves an integer column + override flag across projectID's ancestor chain.
func effectiveProjectInt(ctx context.Context, q ProjectQuerier, projectID, valCol, ovrCol string, defVal int) EffectiveInt {
	out := EffectiveInt{Value: defVal}
	if projectID == "" {
		return out
	}
	rows, err := q.QueryContext(ctx, `WITH RECURSIVE anc(id, name, parent_id, val, ovr, d) AS (
		SELECT id, name, parent_id, `+valCol+`, COALESCE(`+ovrCol+`,0), 0 FROM projects WHERE id=?
		UNION ALL
		SELECT p.id, p.name, p.parent_id, p.`+valCol+`, COALESCE(p.`+ovrCol+`,0), anc.d+1
		FROM projects p JOIN anc ON p.id=anc.parent_id WHERE anc.d<?
	) SELECT id, name, parent_id, val, ovr, d FROM anc ORDER BY d`, projectID, MaxProjectChain)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		var parent sql.NullString
		var val sql.NullInt64
		var ovr bool
		var d int
		if rows.Scan(&id, &name, &parent, &val, &ovr, &d) != nil {
			continue
		}
		if d == 0 {
			out.Override = ovr
		}
		if ovr || !parent.Valid {
			if val.Valid && val.Int64 > 0 {
				out.Value = int(val.Int64)
			}
			out.Inherited = d > 0
			out.SourceID = id
			out.SourceName = name
			return out
		}
	}
	return out
}

// EffectivePublicInboxCooldown resolves public_inbox_cooldown_sec across projectID's ancestor chain.
func EffectivePublicInboxCooldown(ctx context.Context, q ProjectQuerier, projectID string) EffectiveInt {
	return effectiveProjectInt(ctx, q, projectID, "public_inbox_cooldown_sec", "public_inbox_cooldown_override", DefaultPublicInboxCooldownSec)
}

// EffectivePublicInboxHourlyLimit resolves public_inbox_hourly_limit across projectID's ancestor chain.
func EffectivePublicInboxHourlyLimit(ctx context.Context, q ProjectQuerier, projectID string) EffectiveInt {
	return effectiveProjectInt(ctx, q, projectID, "public_inbox_hourly_limit", "public_inbox_hourly_override", DefaultPublicInboxHourlyLimit)
}
