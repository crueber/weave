package cardextras

import (
	"database/sql"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"

	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/domain/cards"
	"github.com/crueber/weave/internal/ops"
)

func init() {
	cards.DuplicateHooks = append(cards.DuplicateHooks, cloneCardExtras)
}

// cloneCardExtras copies a card's cardextras data (task lists and tasks, attachments + disk files + cover,
// custom field groups/fields/rows/values, and for plain duplicates comments + time entries) inside cloneCard's
// transaction. Returning any error rolls back the transaction and removes any files copied on disk.
func cloneCardExtras(e *ops.Env, tx *sql.Tx, srcID, dstID string) (retErr error) {
	var createdDirs []string
	var cleaned bool
	cleanup := func() {
		if cleaned {
			return
		}
		cleaned = true
		for _, d := range createdDirs {
			_ = os.RemoveAll(d)
		}
	}
	cards.RegisterCloneRollback(e.Ctx, cleanup)
	defer func() {
		if retErr != nil {
			cleanup()
		}
	}()

	var srcTpl, dstTpl bool
	var srcDue, dstDue, srcCover sql.NullString
	var srcBoard, dstBoard string
	if err := tx.QueryRowContext(e.Ctx, `SELECT is_template,due_date,cover_attachment_id,board_id FROM cards WHERE id=?`, srcID).
		Scan(&srcTpl, &srcDue, &srcCover, &srcBoard); err != nil {
		return err
	}
	if err := tx.QueryRowContext(e.Ctx, `SELECT is_template,due_date,board_id FROM cards WHERE id=?`, dstID).
		Scan(&dstTpl, &dstDue, &dstBoard); err != nil {
		return err
	}

	// Templates (save or instantiate) and recurring cycles start with fresh checklists and no old discussion/time.
	// Plain card.duplicate preserves task completion, comments, and time entries.
	isTemplate := srcTpl || dstTpl
	isRecurrence := !srcTpl && !dstTpl && srcDue.Valid && dstDue.Valid && srcDue.String != dstDue.String
	resetTasks := isTemplate || isRecurrence
	copyHistory := !isTemplate && !isRecurrence

	// Placements of dstID (already inserted by cloneCard before DuplicateHooks run).
	dstBoards, err := query(e.Ctx, tx, scanString, `SELECT board_id FROM card_placements WHERE card_id=?`, dstID)
	if err != nil {
		return err
	}
	sameProject := srcBoard == dstBoard
	if !sameProject && srcBoard != "" && dstBoard != "" {
		var sp, dp string
		if tx.QueryRowContext(e.Ctx, `SELECT project_id FROM boards WHERE id=?`, srcBoard).Scan(&sp) == nil &&
			tx.QueryRowContext(e.Ctx, `SELECT project_id FROM boards WHERE id=?`, dstBoard).Scan(&dp) == nil {
			sameProject = sp != "" && sp == dp
		}
	}

	now := db.Now()

	// 1. Task lists + tasks
	if err := cloneTasks(e, tx, srcID, dstID, dstBoards, resetTasks, now); err != nil {
		return err
	}

	// 2. Attachments (+ disk files + storage usage + cover attachment)
	if err := cloneAttachments(e, tx, srcID, dstID, srcCover, now, &createdDirs); err != nil {
		return err
	}

	// 3. Custom field groups (card-owned), fields, repeatable rows, and values (card-owned + dst boards' board-wide)
	if err := cloneCustomFields(e, tx, srcID, dstID, dstBoards, sameProject, now); err != nil {
		return err
	}

	// 4. Comments & time entries (plain duplicate only)
	if copyHistory {
		if err := cloneComments(e, tx, srcID, dstID); err != nil {
			return err
		}
		if err := cloneTimeEntries(e, tx, srcID, dstID); err != nil {
			return err
		}
	}
	return nil
}

func cloneTasks(e *ops.Env, tx *sql.Tx, srcID, dstID string, dstBoards []string, resetTasks bool, now string) error {
	type tlRow struct {
		id, name    string
		pos         float64
		front, hide int
	}
	tls, err := query(e.Ctx, tx, func(r *sql.Rows) (tlRow, error) {
		var x tlRow
		return x, r.Scan(&x.id, &x.name, &x.pos, &x.front, &x.hide)
	}, `SELECT id,name,position,show_on_front_of_card,hide_completed_tasks FROM task_lists WHERE card_id=? ORDER BY position,id`, srcID)
	if err != nil {
		return err
	}
	if len(tls) == 0 {
		return nil
	}
	tlMap := make(map[string]string, len(tls))
	for _, tl := range tls {
		nid := db.NewID()
		if _, err := tx.ExecContext(e.Ctx, `INSERT INTO task_lists(id,card_id,position,name,show_on_front_of_card,hide_completed_tasks,created_at) VALUES(?,?,?,?,?,?,?)`,
			nid, dstID, tl.pos, tl.name, tl.front, tl.hide, now); err != nil {
			return err
		}
		tlMap[tl.id] = nid
	}

	type tRow struct {
		listID, name     string
		linked, assignee sql.NullString
		pos              float64
		done             int
	}
	tasks, err := query(e.Ctx, tx, func(r *sql.Rows) (tRow, error) {
		var x tRow
		return x, r.Scan(&x.listID, &x.linked, &x.assignee, &x.pos, &x.name, &x.done)
	}, `SELECT t.task_list_id,t.linked_card_id,t.assignee_user_id,t.position,t.name,t.is_completed
		FROM tasks t JOIN task_lists tl ON tl.id=t.task_list_id WHERE tl.card_id=? ORDER BY t.position,t.id`, srcID)
	if err != nil {
		return err
	}
	if len(tasks) == 0 {
		return nil
	}

	// Keep task assignees who still have access to at least one destination board.
	allowedAssignee := map[string]bool{}
	var checkUsers []string
	seenUser := map[string]bool{}
	for _, t := range tasks {
		if t.assignee.Valid && t.assignee.String != "" && !seenUser[t.assignee.String] {
			seenUser[t.assignee.String] = true
			checkUsers = append(checkUsers, t.assignee.String)
		}
	}
	if len(checkUsers) > 0 && len(dstBoards) > 0 {
		uPh := inPlaceholders(len(checkUsers))
		bPh := inPlaceholders(len(dstBoards))
		args := make([]any, 0, len(dstBoards)+len(checkUsers))
		for _, b := range dstBoards {
			args = append(args, b)
		}
		for _, u := range checkUsers {
			args = append(args, u)
		}
		okUsers, err := query(e.Ctx, tx, scanString, `SELECT DISTINCT u.id FROM users u JOIN boards b ON b.id IN (`+bPh+`)
			WHERE u.id IN (`+uPh+`) AND u.deleted_at IS NULL AND u.is_deactivated=0 AND (
				b.is_public=1 OR
				EXISTS(SELECT 1 FROM project_managers pm WHERE pm.project_id=b.project_id AND pm.user_id=u.id) OR
				EXISTS(SELECT 1 FROM board_memberships m WHERE m.board_id=b.id AND
					(m.user_id=u.id OR m.group_id IN (SELECT group_id FROM user_group_members g WHERE g.user_id=u.id))))`, args...)
		if err != nil {
			return err
		}
		for _, u := range okUsers {
			allowedAssignee[u] = true
		}
	}

	for _, t := range tasks {
		newTL, ok := tlMap[t.listID]
		if !ok {
			continue
		}
		var assignee any
		if t.assignee.Valid && allowedAssignee[t.assignee.String] {
			assignee = t.assignee.String
		}
		var linked any
		if t.linked.Valid && t.linked.String != "" && t.linked.String != dstID {
			linked = t.linked.String
		}
		done := t.done
		if resetTasks {
			done = 0
		}
		if _, err := tx.ExecContext(e.Ctx, `INSERT INTO tasks(id,task_list_id,linked_card_id,assignee_user_id,position,name,is_completed,created_at) VALUES(?,?,?,?,?,?,?,?)`,
			db.NewID(), newTL, linked, assignee, t.pos, t.name, done, now); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dst string) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, err
	}
	n, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return 0, copyErr
	}
	if closeErr != nil {
		return 0, closeErr
	}
	return n, nil
}

func cloneAttachments(e *ops.Env, tx *sql.Tx, srcID, dstID string, srcCover sql.NullString, now string, createdDirs *[]string) error {
	type attRow struct {
		id, typ, name         string
		creator, file, u, mim sql.NullString
		size, w, h            sql.NullInt64
		isImg, hasThumb       int
	}
	atts, err := query(e.Ctx, tx, func(r *sql.Rows) (attRow, error) {
		var x attRow
		return x, r.Scan(&x.id, &x.creator, &x.typ, &x.name, &x.file, &x.u, &x.mim, &x.size, &x.isImg, &x.w, &x.h, &x.hasThumb)
	}, `SELECT id,creator_user_id,type,name,file,url,mime,size,is_image,width,height,has_thumb FROM attachments WHERE card_id=? ORDER BY created_at,id`, srcID)
	if err != nil || len(atts) == 0 {
		return err
	}

	var copiedBytes int64
	var newCoverID string
	for _, a := range atts {
		nid := db.NewID()
		var newFile any
		hasThumb := a.hasThumb
		if a.typ == "file" && a.file.Valid && a.file.String != "" {
			if srcPath, ok := attachmentPath(e, a.file.String); ok {
				fname := safeName(path.Base(a.file.String))
				rel := "attachments/" + nid + "/" + fname
				dstDir := filepath.Join(dataDir(e), "files", "attachments", nid)
				if _, serr := os.Stat(srcPath); serr == nil {
					if err := os.MkdirAll(dstDir, 0o755); err != nil {
						return err
					}
					*createdDirs = append(*createdDirs, dstDir)
					n, cerr := copyFile(srcPath, filepath.Join(dstDir, fname))
					if cerr != nil {
						return cerr
					}
					copiedBytes += n
					thumbSrc := filepath.Join(filepath.Dir(srcPath), "thumb.jpg")
					if tn, terr := copyFile(thumbSrc, filepath.Join(dstDir, "thumb.jpg")); terr == nil {
						copiedBytes += tn
						hasThumb = 1
					} else if errors.Is(terr, os.ErrNotExist) {
						hasThumb = 0
					} else {
						return terr
					}
					newFile = rel
				} else if !errors.Is(serr, os.ErrNotExist) {
					return serr
				}
			}
		}
		if _, err := tx.ExecContext(e.Ctx, `INSERT INTO attachments(id,card_id,creator_user_id,type,name,file,url,mime,size,is_image,width,height,has_thumb,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			nid, dstID, a.creator, a.typ, a.name, newFile, a.u, a.mim, a.size, a.isImg, a.w, a.h, hasThumb, now); err != nil {
			return err
		}
		if srcCover.Valid && srcCover.String == a.id {
			newCoverID = nid
		}
	}
	if newCoverID != "" {
		if _, err := tx.ExecContext(e.Ctx, `UPDATE cards SET cover_attachment_id=? WHERE id=?`, newCoverID, dstID); err != nil {
			return err
		}
	}
	if copiedBytes > 0 {
		if err := addStorage(tx, e, copiedBytes); err != nil {
			return err
		}
	}
	return nil
}

func cloneCustomFields(e *ops.Env, tx *sql.Tx, srcID, dstID string, dstBoards []string, sameProject bool, now string) error {
	groupMap := map[string]string{}
	fieldMap := map[string]string{}
	standaloneFields := map[string]bool{}

	// Board-wide groups and standalone board fields on any board dstID is placed on stay shared.
	if len(dstBoards) > 0 {
		bArgs := make([]any, len(dstBoards))
		for i, b := range dstBoards {
			bArgs[i] = b
		}
		bgIDs, err := query(e.Ctx, tx, scanString, `SELECT id FROM custom_field_groups WHERE board_id IN (`+inPlaceholders(len(dstBoards))+`)`, bArgs...)
		if err != nil {
			return err
		}
		for _, gid := range bgIDs {
			groupMap[gid] = gid
		}
		sfIDs, err := query(e.Ctx, tx, scanString, `SELECT id FROM custom_fields WHERE board_id IN (`+inPlaceholders(len(dstBoards))+`) AND group_id IS NULL`, bArgs...)
		if err != nil {
			return err
		}
		for _, fid := range sfIDs {
			standaloneFields[fid] = true
		}
	}

	// Card-owned custom field groups + their fields.
	type grpRow struct {
		id         string
		base, name sql.NullString
		rep        int
		pos        float64
	}
	cGroups, err := query(e.Ctx, tx, func(r *sql.Rows) (grpRow, error) {
		var x grpRow
		return x, r.Scan(&x.id, &x.base, &x.name, &x.rep, &x.pos)
	}, `SELECT id,base_group_id,name,repeatable,position FROM custom_field_groups WHERE card_id=? ORDER BY position,id`, srcID)
	if err != nil {
		return err
	}
	type fldRow struct {
		id, name, typ string
		opts          sql.NullString
		pos           float64
		front         int
	}
	dstAncSet := map[string]bool{}
	if len(dstBoards) > 0 {
		var dstProj string
		if tx.QueryRowContext(e.Ctx, `SELECT project_id FROM boards WHERE id=?`, dstBoards[0]).Scan(&dstProj) == nil && dstProj != "" {
			if anc, err := db.ProjectAncestorIDs(e.Ctx, tx, dstProj); err == nil {
				for _, a := range anc {
					dstAncSet[a] = true
				}
			}
		}
	}
	for _, g := range cGroups {
		ngid := db.NewID()
		var base any
		if g.base.Valid {
			if sameProject {
				base = g.base.String
			} else if len(dstAncSet) > 0 {
				var bProj string
				if tx.QueryRowContext(e.Ctx, `SELECT project_id FROM base_custom_field_groups WHERE id=?`, g.base.String).Scan(&bProj) == nil && dstAncSet[bProj] {
					base = g.base.String
				}
			}
		}
		if _, err := tx.ExecContext(e.Ctx, `INSERT INTO custom_field_groups(id,board_id,card_id,base_group_id,name,repeatable,position,created_at) VALUES(?,NULL,?,?,?,?,?,?)`,
			ngid, dstID, base, g.name, g.rep, g.pos, now); err != nil {
			return err
		}
		groupMap[g.id] = ngid

		flds, err := query(e.Ctx, tx, func(r *sql.Rows) (fldRow, error) {
			var x fldRow
			return x, r.Scan(&x.id, &x.name, &x.typ, &x.opts, &x.pos, &x.front)
		}, `SELECT id,name,type,options,position,show_on_front_of_card FROM custom_fields WHERE group_id=? ORDER BY position,id`, g.id)
		if err != nil {
			return err
		}
		for _, f := range flds {
			nfid := db.NewID()
			if _, err := tx.ExecContext(e.Ctx, `INSERT INTO custom_fields(id,group_id,base_group_id,name,type,options,position,show_on_front_of_card) VALUES(?,?,NULL,?,?,?,?,?)`,
				nfid, ngid, f.name, f.typ, f.opts, f.pos, f.front); err != nil {
				return err
			}
			fieldMap[f.id] = nfid
		}
	}

	if len(groupMap) == 0 && len(standaloneFields) == 0 {
		return nil
	}

	// Repeatable rows for mapped groups.
	rowMap := map[string]string{}
	if len(groupMap) > 0 {
		type rRow struct {
			id, gid string
			pos     float64
		}
		rRows, err := query(e.Ctx, tx, func(r *sql.Rows) (rRow, error) {
			var x rRow
			return x, r.Scan(&x.id, &x.gid, &x.pos)
		}, `SELECT id,group_id,position FROM custom_field_rows WHERE card_id=? ORDER BY position,id`, srcID)
		if err != nil {
			return err
		}
		rowMap = make(map[string]string, len(rRows))
		for _, rr := range rRows {
			ngid, ok := groupMap[rr.gid]
			if !ok {
				continue
			}
			nrid := db.NewID()
			if _, err := tx.ExecContext(e.Ctx, `INSERT INTO custom_field_rows(id,card_id,group_id,position,created_at) VALUES(?,?,?,?,?)`,
				nrid, dstID, ngid, rr.pos, now); err != nil {
				return err
			}
			rowMap[rr.id] = nrid
		}
	}

	// Custom field values for mapped groups and standalone board fields.
	type vRow struct {
		gid     sql.NullString
		fid, rid string
		content sql.NullString
	}
	vRows, err := query(e.Ctx, tx, func(r *sql.Rows) (vRow, error) {
		var x vRow
		return x, r.Scan(&x.gid, &x.fid, &x.rid, &x.content)
	}, `SELECT group_id,field_id,row_id,content FROM custom_field_values WHERE card_id=?`, srcID)
	if err != nil {
		return err
	}
	for _, v := range vRows {
		if !v.gid.Valid {
			if !standaloneFields[v.fid] || v.rid != "" {
				continue
			}
			if _, err := tx.ExecContext(e.Ctx, `INSERT INTO custom_field_values(id,card_id,group_id,field_id,row_id,content) VALUES(?,?,NULL,?,?,?)`,
				db.NewID(), dstID, v.fid, "", v.content); err != nil {
				return err
			}
			continue
		}
		ngid, ok := groupMap[v.gid.String]
		if !ok {
			continue
		}
		nfid := v.fid
		if mapped, ok := fieldMap[v.fid]; ok {
			nfid = mapped
		}
		nrid := ""
		if v.rid != "" {
			mapped, ok := rowMap[v.rid]
			if !ok {
				continue
			}
			nrid = mapped
		}
		if _, err := tx.ExecContext(e.Ctx, `INSERT INTO custom_field_values(id,card_id,group_id,field_id,row_id,content) VALUES(?,?,?,?,?,?)`,
			db.NewID(), dstID, ngid, nfid, nrid, v.content); err != nil {
			return err
		}
	}
	return nil
}

func cloneComments(e *ops.Env, tx *sql.Tx, srcID, dstID string) error {
	type cRow struct {
		user, updated sql.NullString
		text, created string
	}
	cs, err := query(e.Ctx, tx, func(r *sql.Rows) (cRow, error) {
		var x cRow
		return x, r.Scan(&x.user, &x.text, &x.created, &x.updated)
	}, `SELECT user_id,text,created_at,updated_at FROM comments WHERE card_id=? ORDER BY created_at,id`, srcID)
	if err != nil || len(cs) == 0 {
		return err
	}
	for _, c := range cs {
		if _, err := tx.ExecContext(e.Ctx, `INSERT INTO comments(id,card_id,user_id,text,created_at,updated_at) VALUES(?,?,?,?,?,?)`,
			db.NewID(), dstID, c.user, c.text, c.created, c.updated); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(e.Ctx, `UPDATE cards SET comments_total=? WHERE id=?`, len(cs), dstID)
	return err
}

func cloneTimeEntries(e *ops.Env, tx *sql.Tx, srcID, dstID string) error {
	type teRow struct {
		user, note sql.NullString
		started    string
		seconds    int
	}
	tes, err := query(e.Ctx, tx, func(r *sql.Rows) (teRow, error) {
		var x teRow
		return x, r.Scan(&x.user, &x.started, &x.seconds, &x.note)
	}, `SELECT user_id,started_at,seconds,note FROM time_entries WHERE card_id=? ORDER BY started_at,id`, srcID)
	if err != nil || len(tes) == 0 {
		return err
	}
	for _, te := range tes {
		if _, err := tx.ExecContext(e.Ctx, `INSERT INTO time_entries(id,card_id,user_id,started_at,seconds,note) VALUES(?,?,?,?,?,?)`,
			db.NewID(), dstID, te.user, te.started, te.seconds, te.note); err != nil {
			return err
		}
	}
	return syncTotal(e, tx, dstID)
}
