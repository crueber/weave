package boards

import (
	"context"
	"database/sql"
	"strings"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/ops"
)

// BoardMoveHooks run inside the transaction of a cross-project board.move after boards.project_id is updated.
// Registered by cards (template_project_id) and cardextras (detaching source-project base_custom_field_groups).
var BoardMoveHooks []func(e *ops.Env, tx *sql.Tx, boardID, oldProjectID, newProjectID string) error

// ProjectMoveHooks run inside the transaction of project.move after projects.parent_id is updated.
var ProjectMoveHooks []func(e *ops.Env, tx *sql.Tx, projectID string) error

// MoveTargetsIn is board.move.targets's input.
type MoveTargetsIn struct {
	ID    string `path:"id" desc:"board id"`
	Q     string `query:"q" desc:"substring match on project name (empty returns the first eligible projects)"`
	Limit int    `query:"limit" desc:"maximum results (default 10, max 25)"`
}

// MoveTarget is one destination project returned by board.move.targets.
type MoveTarget struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Path     string `json:"path,omitempty" desc:"visible ancestor path (e.g. 'Parent / Child') when nested"`
	IsPublic bool   `json:"isPublic,omitempty" desc:"true when the destination project has an active public link"`
}

// MoveTargetsOut is board.move.targets's output.
type MoveTargetsOut struct {
	Items []MoveTarget `json:"items"`
}

func registerBoardMoveOps() {
	ops.Register(ops.Op{
		Name:    "board.move.targets",
		Summary: "Find projects this board can be moved to (name search across projects where you can create boards, excluding its current project)",
		Method:  "GET",
		Path:    "/boards/{id}/move-targets",
		UI:      ui("GET", "/boards/{id}/move-targets"),
	}, boardMoveTargets)
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(s)
}

func boardMoveTargets(e *ops.Env, in MoveTargetsIn) (MoveTargetsOut, error) {
	if err := authz.RequireBoard(e, in.ID, authz.Manage); err != nil {
		return MoveTargetsOut{}, err
	}
	b, err := GetBoard(e.Ctx, e.DB, in.ID)
	if err != nil {
		return MoveTargetsOut{}, err
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 10
	}
	limit = min(limit, 25)
	q := strings.TrimSpace(in.Q)
	if len(q) > 200 {
		q = q[:200]
	}
	esc := escapeLike(q)
	pfx := esc + "%"
	out := MoveTargetsOut{Items: []MoveTarget{}}
	if e.User == nil {
		return out, nil
	}
	// Pre-filter in SQL to projects the caller manages or (when they can create projects) is a member of with
	// board_creation='members', then verify every row through authz.ProjectLevels + authz.CanCreateBoardWith.
	var rows *sql.Rows
	if authz.CanCreateProject(e) {
		rows, err = e.DB.QueryContext(e.Ctx, `SELECT p.id, p.name, COALESCE(p.board_creation,'owners'), COALESCE(p.is_public,0)
			FROM projects p
			WHERE p.id <> ?1
			  AND (?2 = '' OR p.name LIKE '%'||?2||'%' ESCAPE '\')
			  AND (
			    EXISTS(SELECT 1 FROM project_managers pm WHERE pm.project_id=p.id AND pm.user_id=?4)
			    OR (COALESCE(p.board_creation,'owners')='members' AND EXISTS(
			      SELECT 1 FROM boards mb JOIN board_memberships m ON m.board_id=mb.id
			      WHERE mb.project_id=p.id AND (m.user_id=?4 OR m.group_id IN (SELECT group_id FROM user_group_members WHERE user_id=?4))
			    ))
			  )
			ORDER BY p.is_hidden, p.name LIKE ?3 ESCAPE '\' DESC, p.name COLLATE NOCASE, p.id
			LIMIT 200`, b.ProjectID, esc, pfx, e.User.UserID)
	} else {
		rows, err = e.DB.QueryContext(e.Ctx, `SELECT p.id, p.name, COALESCE(p.board_creation,'owners'), COALESCE(p.is_public,0)
			FROM projects p
			WHERE p.id <> ?1
			  AND (?2 = '' OR p.name LIKE '%'||?2||'%' ESCAPE '\')
			  AND EXISTS(SELECT 1 FROM project_managers pm WHERE pm.project_id=p.id AND pm.user_id=?4)
			ORDER BY p.is_hidden, p.name LIKE ?3 ESCAPE '\' DESC, p.name COLLATE NOCASE, p.id
			LIMIT 200`, b.ProjectID, esc, pfx, e.User.UserID)
	}
	if err != nil {
		return MoveTargetsOut{}, err
	}
	type cand struct {
		id, name, policy string
		isPublic         bool
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.name, &c.policy, &c.isPublic); err != nil {
			rows.Close()
			return MoveTargetsOut{}, err
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return MoveTargetsOut{}, err
	}
	if len(cands) == 0 {
		return out, nil
	}
	ids := make([]string, len(cands))
	for i, c := range cands {
		ids[i] = c.id
	}
	levels := authz.ProjectLevels(e, ids)
	for _, c := range cands {
		if !authz.CanCreateBoardWith(e, levels[c.id], c.policy) {
			continue
		}
		var ancParts []string
		for _, a := range authz.VisibleAncestors(e, c.id) {
			ancParts = append(ancParts, a.Name)
		}
		out.Items = append(out.Items, MoveTarget{
			ID:       c.id,
			Name:     c.name,
			Path:     strings.Join(ancParts, " / "),
			IsPublic: c.isPublic,
		})
		if len(out.Items) >= limit {
			break
		}
	}
	return out, nil
}

func moveBoardToProject(e *ops.Env, b Board, in BoardMoveIn) (Board, error) {
	dst := strings.TrimSpace(in.ProjectID)
	if dst == "" {
		return Board{}, ops.Invalid("projectId is required")
	}
	if dst == b.ProjectID {
		return Board{}, ops.Invalid("board is already in this project")
	}
	if err := authz.RequireCreateBoard(e, dst); err != nil {
		return Board{}, err
	}
	hasOrder := in.Position != nil || in.AfterID != "" || in.BeforeID != ""
	dstLevel := authz.ProjectLevel(e, dst)
	if hasOrder && dstLevel < authz.Manage {
		return Board{}, ops.Forbidden()
	}

	var oldProjectID string
	var pos float64
	now := db.Now()
	err := e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(e.Ctx, `SELECT project_id FROM boards WHERE id=?`, b.ID).Scan(&oldProjectID); err != nil {
			return ops.NotFound("board")
		}
		if oldProjectID == dst {
			return ops.Invalid("board is already in this project")
		}
		switch {
		case in.Position != nil:
			pos = *in.Position
		case in.AfterID != "" || in.BeforeID != "":
			pos = PlaceBetween(e.Ctx, tx, "boards", "project_id=? AND id<>?", []any{dst, b.ID}, in.AfterID, in.BeforeID)
		default:
			pos = appendPos(e.Ctx, tx, "boards", "project_id=?", dst)
		}
		if _, err := tx.ExecContext(e.Ctx, `UPDATE boards SET project_id=?,position=?,updated_at=? WHERE id=?`, dst, pos, now, b.ID); err != nil {
			return err
		}
		// Keep the mover in control of the board when they do not manage the destination project
		// (board_creation='members'): mirrors insertBoard's board-owner rule.
		if e.User != nil && dstLevel < authz.Manage {
			var mid, role string
			err := tx.QueryRowContext(e.Ctx, `SELECT id, role FROM board_memberships WHERE board_id=? AND user_id=?`, b.ID, e.User.UserID).Scan(&mid, &role)
			switch err {
			case sql.ErrNoRows:
				if _, err := tx.ExecContext(e.Ctx, `INSERT INTO board_memberships(id,board_id,user_id,role,created_at) VALUES(?,?,?,?,?)`,
					db.NewID(), b.ID, e.User.UserID, authz.RoleOwner, now); err != nil {
					return err
				}
			case nil:
				if role != authz.RoleOwner {
					if _, err := tx.ExecContext(e.Ctx, `UPDATE board_memberships SET role=?,can_comment=NULL WHERE id=?`, authz.RoleOwner, mid); err != nil {
						return err
					}
				}
			default:
				return err
			}
		}
		if err := migrateProjectLabelsOnMove(e.Ctx, tx, b.ID, oldProjectID, dst, now); err != nil {
			return err
		}
		for _, h := range BoardMoveHooks {
			if err := h(e, tx, b.ID, oldProjectID, dst); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Board{}, err
	}
	emit(e, "boardUpdate", "board.updated", b.ID, map[string]any{"id": b.ID, "projectId": dst, "position": pos})
	if e.Hub != nil {
		e.Hub.Publish(projectEvent("board.updated", oldProjectID, b.ID))
		e.Hub.Publish(projectEvent("board.updated", dst, b.ID))
	}
	return GetBoard(e.Ctx, e.DB, b.ID)
}

// migrateProjectLabelsOnMove preserves source project-wide labels used by cards on boardID when the board moves to
// newProjectID. If newProjectID uses project-wide labels and already has a matching label (same name + color), it
// reuses it; otherwise it reuses or creates a board-scoped label (and group) on boardID. Old project-label links are
// only removed from cards that have no remaining placement in oldProjectID.
func migrateProjectLabelsOnMove(ctx context.Context, tx *sql.Tx, boardID, oldProjectID, newProjectID, now string) error {
	type srcLabel struct {
		id      string
		groupID sql.NullString
		name    sql.NullString
		color   string
		pattern string
		icon    string
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT l.id, l.group_id, l.name, l.color, l.pattern, l.icon
		FROM card_labels cl
		JOIN card_placements p ON p.card_id=cl.card_id AND p.board_id=?1
		JOIN labels l ON l.id=cl.label_id
		WHERE l.project_id=?2 AND l.board_id IS NULL
		ORDER BY l.position, l.id`, boardID, oldProjectID)
	if err != nil {
		return err
	}
	var used []srcLabel
	for rows.Next() {
		var l srcLabel
		if err := rows.Scan(&l.id, &l.groupID, &l.name, &l.color, &l.pattern, &l.icon); err != nil {
			rows.Close()
			return err
		}
		used = append(used, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(used) == 0 {
		return err
	}

	dstUsesProjectLabels := db.EffectiveUseProjectLabels(ctx, tx, newProjectID).Value

	groupMap := map[string]string{}
	groupPos := maxPos(ctx, tx, "label_groups", "board_id=?", boardID)
	ensureBoardGroup := func(oldGroupID string) (any, error) {
		if oldGroupID == "" {
			return nil, nil
		}
		if id, ok := groupMap[oldGroupID]; ok {
			return id, nil
		}
		var name string
		var singleSelect bool
		if err := tx.QueryRowContext(ctx, `SELECT name, single_select FROM label_groups WHERE id=? AND project_id=? AND board_id IS NULL`, oldGroupID, oldProjectID).Scan(&name, &singleSelect); err != nil {
			return nil, nil
		}
		var existing string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM label_groups WHERE board_id=? AND name=?`, boardID, name).Scan(&existing); err == nil {
			groupMap[oldGroupID] = existing
			return existing, nil
		}
		id := db.NewID()
		groupPos += db.PositionGap
		if _, err := tx.ExecContext(ctx, `INSERT INTO label_groups(id,board_id,name,single_select,position) VALUES(?,?,?,?,?)`,
			id, boardID, name, boolInt(singleSelect), groupPos); err != nil {
			return nil, err
		}
		groupMap[oldGroupID] = id
		return id, nil
	}

	labelPos := maxPos(ctx, tx, "labels", "board_id=?", boardID)
	labelMap := make(map[string]string, len(used))
	for _, src := range used {
		nameStr := src.name.String
		if dstUsesProjectLabels {
			var existing string
			if err := tx.QueryRowContext(ctx, `SELECT id FROM labels WHERE project_id=? AND board_id IS NULL AND COALESCE(name,'')=? AND color=? AND pattern=? AND icon=?`,
				newProjectID, nameStr, src.color, src.pattern, src.icon).Scan(&existing); err == nil {
				labelMap[src.id] = existing
				continue
			}
		}
		var existing string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM labels WHERE board_id=? AND COALESCE(name,'')=? AND color=? AND pattern=? AND icon=?`,
			boardID, nameStr, src.color, src.pattern, src.icon).Scan(&existing); err == nil {
			labelMap[src.id] = existing
			continue
		}
		gid, err := ensureBoardGroup(src.groupID.String)
		if err != nil {
			return err
		}
		id := db.NewID()
		labelPos += db.PositionGap
		if _, err := tx.ExecContext(ctx, `INSERT INTO labels(id,board_id,group_id,name,color,pattern,icon,position,created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
			id, boardID, gid, src.name, src.color, src.pattern, src.icon, labelPos, now); err != nil {
			return err
		}
		labelMap[src.id] = id
	}

	type cardLabelPair struct{ cardID, labelID string }
	pairRows, err := tx.QueryContext(ctx, `SELECT cl.card_id, cl.label_id
		FROM card_labels cl
		JOIN card_placements p ON p.card_id=cl.card_id AND p.board_id=?1
		JOIN labels l ON l.id=cl.label_id
		WHERE l.project_id=?2 AND l.board_id IS NULL`, boardID, oldProjectID)
	if err != nil {
		return err
	}
	var pairs []cardLabelPair
	for pairRows.Next() {
		var p cardLabelPair
		if err := pairRows.Scan(&p.cardID, &p.labelID); err != nil {
			pairRows.Close()
			return err
		}
		pairs = append(pairs, p)
	}
	pairRows.Close()
	if err := pairRows.Err(); err != nil {
		return err
	}
	stillInOld := map[string]bool{}
	for _, p := range pairs {
		newLabelID, ok := labelMap[p.labelID]
		if !ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO card_labels(card_id,label_id) VALUES(?,?)`, p.cardID, newLabelID); err != nil {
			return err
		}
		inOld, checked := stillInOld[p.cardID]
		if !checked {
			var n int
			_ = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM card_placements cp JOIN boards ob ON ob.id=cp.board_id WHERE cp.card_id=? AND ob.project_id=?`, p.cardID, oldProjectID).Scan(&n)
			inOld = n > 0
			stillInOld[p.cardID] = inOld
		}
		if !inOld {
			if _, err := tx.ExecContext(ctx, `DELETE FROM card_labels WHERE card_id=? AND label_id=?`, p.cardID, p.labelID); err != nil {
				return err
			}
		}
	}
	return nil
}
