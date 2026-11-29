package cardextras

import (
	"database/sql"
	"strings"

	"github.com/crueber/weave/internal/authz"
	"github.com/crueber/weave/internal/db"
	"github.com/crueber/weave/internal/ops"
)

type TaskItem struct {
	ID               string  `json:"id"`
	TaskListID       string  `json:"taskListId"`
	CardID           string  `json:"cardId"`
	Name             string  `json:"name"`
	IsCompleted      bool    `json:"isCompleted"`
	Position         float64 `json:"position"`
	AssigneeUserID   *string `json:"assigneeUserId"`
	AssigneeName     *string `json:"assigneeName"`
	LinkedCardID     *string `json:"linkedCardId"`
	LinkedCardName   *string `json:"linkedCardName"`
	LinkedCardClosed bool    `json:"linkedCardIsClosed"`
	CreatedAt        string  `json:"createdAt"`
}

type TaskListItem struct {
	ID                 string     `json:"id"`
	CardID             string     `json:"cardId"`
	Name               string     `json:"name"`
	Position           float64    `json:"position"`
	ShowOnFrontOfCard  bool       `json:"showOnFrontOfCard"`
	HideCompletedTasks bool       `json:"hideCompletedTasks"`
	TasksTotal         int        `json:"tasksTotal"`
	TasksCompleted     int        `json:"tasksCompleted"`
	Tasks              []TaskItem `json:"tasks"`
	CreatedAt          string     `json:"createdAt"`
}

const taskSelect = `SELECT t.id,t.task_list_id,tl.card_id,t.name,t.is_completed,t.position,t.assignee_user_id,u.name,
	COALESCE(u.is_agent,0),COALESCE(u.public_name_mode,'default'),COALESCE(u.public_display_name,''),
	t.linked_card_id,lc.name,COALESCE(lc.is_closed,0),t.created_at
	FROM tasks t JOIN task_lists tl ON tl.id=t.task_list_id LEFT JOIN users u ON u.id=t.assignee_user_id LEFT JOIN cards lc ON lc.id=t.linked_card_id`

func taskScanner(redactPublic bool) func(*sql.Rows) (TaskItem, error) {
	return func(r *sql.Rows) (TaskItem, error) {
		var t TaskItem
		var as, an, lc, ln sql.NullString
		var done, closed, isAgent int
		var mode, alias string
		err := r.Scan(&t.ID, &t.TaskListID, &t.CardID, &t.Name, &done, &t.Position, &as, &an, &isAgent, &mode, &alias, &lc, &ln, &closed, &t.CreatedAt)
		t.IsCompleted, t.LinkedCardClosed = done != 0, closed != 0
		t.AssigneeUserID, t.AssigneeName = publicUserIdentity(redactPublic, as, an, isAgent, mode, alias)
		t.LinkedCardID, t.LinkedCardName = strp(lc), strp(ln)
		return t, err
	}
}

const opaqueLinkedCardLabel = "Linked card"

func redactLinkedTasks(e *ops.Env, tasks []TaskItem) {
	seen := map[string]bool{}
	var ids []string
	for _, t := range tasks {
		if t.LinkedCardID != nil && *t.LinkedCardID != "" && !seen[*t.LinkedCardID] {
			seen[*t.LinkedCardID] = true
			ids = append(ids, *t.LinkedCardID)
		}
	}
	if len(ids) == 0 {
		return
	}
	vis := authz.CardAccesses(e, ids, "")
	for i := range tasks {
		if tasks[i].LinkedCardID == nil || *tasks[i].LinkedCardID == "" {
			continue
		}
		if a, ok := vis[*tasks[i].LinkedCardID]; ok && a.Level >= authz.View {
			continue
		}
		// Decide redaction solely from linked_card_id + viewer placement access (no title-equality heuristic),
		// so unplacing and renaming a previously-linked card can never re-expose its old title snapshot.
		tasks[i].Name = opaqueLinkedCardLabel
		lbl := opaqueLinkedCardLabel
		tasks[i].LinkedCardName = &lbl
		tasks[i].LinkedCardClosed = false
	}
}

func getTask(e *ops.Env, q querier, id string) (TaskItem, error) {
	ts, err := query(e.Ctx, q, taskScanner(false), taskSelect+` WHERE t.id=?`, id)
	if err != nil {
		return TaskItem{}, err
	}
	if len(ts) == 0 {
		return TaskItem{}, ops.NotFound("task")
	}
	redactLinkedTasks(e, ts)
	return ts[0], nil
}

// taskListCard resolves a task list to (cardID, boardID) and checks the level.
func taskListCard(e *ops.Env, listID string, min authz.Level) (cardID, boardID string, err error) {
	if e.DB.QueryRowContext(e.Ctx, `SELECT card_id FROM task_lists WHERE id=?`, listID).Scan(&cardID) != nil {
		return "", "", ops.NotFound("task list")
	}
	boardID, err = authz.RequireCard(e, cardID, min) // any placement of the card (the context board is returned)
	return cardID, boardID, err
}

func taskCard(e *ops.Env, taskID string, min authz.Level) (listID, cardID, boardID string, err error) {
	if e.DB.QueryRowContext(e.Ctx, `SELECT t.task_list_id,tl.card_id FROM tasks t JOIN task_lists tl ON tl.id=t.task_list_id WHERE t.id=?`, taskID).Scan(&listID, &cardID) != nil {
		return "", "", "", ops.NotFound("task")
	}
	boardID, err = authz.RequireCard(e, cardID, min)
	return listID, cardID, boardID, err
}

func getTaskList(e *ops.Env, q querier, id string) (TaskListItem, error) {
	var l TaskListItem
	var front, hide int
	if q.QueryRowContext(e.Ctx, `SELECT id,card_id,name,position,show_on_front_of_card,hide_completed_tasks,created_at FROM task_lists WHERE id=?`, id).
		Scan(&l.ID, &l.CardID, &l.Name, &l.Position, &front, &hide, &l.CreatedAt) != nil {
		return l, ops.NotFound("task list")
	}
	l.ShowOnFrontOfCard, l.HideCompletedTasks = front != 0, hide != 0
	ts, err := query(e.Ctx, q, taskScanner(false), taskSelect+` WHERE t.task_list_id=? ORDER BY t.position`, id)
	if err != nil {
		return l, err
	}
	redactLinkedTasks(e, ts)
	l.Tasks = ts
	for _, t := range ts {
		l.TasksTotal++
		if t.IsCompleted {
			l.TasksCompleted++
		}
	}
	return l, nil
}

func checkAssignee(e *ops.Env, cardID, userID string) error {
	a, err := authz.CardAccessFor(e, cardID, "")
	if err != nil {
		return ops.Invalid("assignee not found")
	}
	for _, b := range authz.CardViewers(e, cardID, []string{userID})[userID] {
		if a.Boards[b] >= authz.View {
			return nil
		}
	}
	return ops.Invalid("assignee does not have access to this card")
}

func checkLinkedCard(e *ops.Env, linkedID, ownCardID string) error {
	if linkedID == ownCardID {
		return ops.Invalid("a task cannot link to its own card")
	}
	if a, err := authz.CardAccessFor(e, linkedID, ""); err != nil || a.Level < authz.View {
		return ops.NotFound("linked card")
	}
	return nil
}

// ---- inputs ----

type TaskListsIn struct {
	CardID string `path:"cardId" desc:"Card id"`
}
type TaskListCreateIn struct {
	CardID             string `path:"cardId" desc:"Card id"`
	Name               string `json:"name" required:"true" desc:"Task list name"`
	ShowOnFrontOfCard  bool   `json:"showOnFrontOfCard" desc:"Show progress on the card face"`
	HideCompletedTasks bool   `json:"hideCompletedTasks" desc:"Hide completed tasks"`
}
type TaskListUpdateIn struct {
	ID                 string   `path:"id" desc:"Task list id"`
	Name               *string  `json:"name"`
	ShowOnFrontOfCard  *bool    `json:"showOnFrontOfCard"`
	HideCompletedTasks *bool    `json:"hideCompletedTasks"`
	Position           *float64 `json:"position" desc:"Explicit position"`
	AfterID            string   `json:"afterId" desc:"Place after this task list"`
	BeforeID           string   `json:"beforeId" desc:"Place before this task list"`
}
type IDIn struct {
	ID string `path:"id"`
}
type TaskCreateIn struct {
	TaskListID     string  `path:"taskListId" desc:"Task list id"`
	Name           string  `json:"name" desc:"Task text (optional when linkedCardId is given: defaults to the card name)"`
	AssigneeUserID *string `json:"assigneeUserId"`
	LinkedCardID   *string `json:"linkedCardId" desc:"Link this task to another card"`
	IsCompleted    bool    `json:"isCompleted"`
}
type TaskUpdateIn struct {
	ID             string   `path:"id" desc:"Task id"`
	Name           *string  `json:"name"`
	IsCompleted    *bool    `json:"isCompleted"`
	AssigneeUserID *string  `json:"assigneeUserId" desc:"User id; empty string clears"`
	LinkedCardID   *string  `json:"linkedCardId" desc:"Card id; empty string unlinks"`
	TaskListID     string   `json:"taskListId" desc:"Move the task to another task list of the same card"`
	Position       *float64 `json:"position"`
	AfterID        string   `json:"afterId"`
	BeforeID       string   `json:"beforeId"`
}

func init() {
	ops.Register(ops.Op{Name: "tasklist.list", Summary: "List a card's task lists with their tasks", Method: "GET", Path: "/cards/{cardId}/task-lists",
		Auth: ops.AuthPublic, UI: "GET /ui/cards/{id}/tasks"}, func(e *ops.Env, in TaskListsIn) ([]TaskListItem, error) {
		boardID, err := authz.RequireCard(e, in.CardID, authz.View)
		if err != nil {
			return nil, err
		}
		if hiddenToViewer(e, in.CardID, boardID) {
			return nil, ops.NotFound("card")
		}
		out, err := query(e.Ctx, e.DB, func(r *sql.Rows) (TaskListItem, error) {
			var l TaskListItem
			var front, hide int
			err := r.Scan(&l.ID, &l.CardID, &l.Name, &l.Position, &front, &hide, &l.CreatedAt)
			l.ShowOnFrontOfCard, l.HideCompletedTasks = front != 0, hide != 0
			l.Tasks = []TaskItem{}
			return l, err
		}, `SELECT id,card_id,name,position,show_on_front_of_card,hide_completed_tasks,created_at FROM task_lists WHERE card_id=? ORDER BY position,id`, in.CardID)
		if err != nil || len(out) == 0 {
			return out, err
		}
		idx := make(map[string]int, len(out))
		for i := range out {
			idx[out[i].ID] = i
		}
		tasks, err := query(e.Ctx, e.DB, taskScanner(!isCardMemberID(e, in.CardID, boardID)), taskSelect+` WHERE tl.card_id=? ORDER BY t.position,t.id`, in.CardID)
		if err != nil {
			return nil, err
		}
		redactLinkedTasks(e, tasks)
		for _, t := range tasks {
			i, ok := idx[t.TaskListID]
			if !ok {
				continue
			}
			out[i].Tasks = append(out[i].Tasks, t)
			out[i].TasksTotal++
			if t.IsCompleted {
				out[i].TasksCompleted++
			}
		}
		return out, nil
	})

	ops.Register(ops.Op{Name: "tasklist.create", Summary: "Add a task list to a card", Method: "POST", Path: "/cards/{cardId}/task-lists",
		UI: "POST /ui/cards/{cardId}/task-lists"}, func(e *ops.Env, in TaskListCreateIn) (TaskListItem, error) {
		board, err := authz.RequireCard(e, in.CardID, authz.Edit)
		if err != nil {
			return TaskListItem{}, err
		}
		name := strings.TrimSpace(in.Name)
		if name == "" {
			return TaskListItem{}, ops.Invalid("name is required")
		}
		if err := ops.CheckLen("name", name, ops.MaxNameLen); err != nil {
			return TaskListItem{}, err
		}
		id := db.NewID()
		err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(e.Ctx, `INSERT INTO task_lists(id,card_id,position,name,show_on_front_of_card,hide_completed_tasks,created_at) VALUES(?,?,?,?,?,?,?)`,
				id, in.CardID, endPosition(e.Ctx, tx, "task_lists", "card_id=?", in.CardID), name, b2i(in.ShowOnFrontOfCard), b2i(in.HideCompletedTasks), db.Now())
			return err
		})
		if err != nil {
			return TaskListItem{}, err
		}
		l, err := getTaskList(e, e.DB, id)
		if err == nil {
			emit(e, "taskListCreate", board, in.CardID, "tasklist.created", map[string]any{"taskListId": id, "name": name})
		}
		return l, err
	})

	ops.Register(ops.Op{Name: "tasklist.update", Summary: "Rename, reposition or change display flags of a task list", Method: "PATCH", Path: "/task-lists/{id}",
		UI: "POST /ui/task-lists/{id}"}, func(e *ops.Env, in TaskListUpdateIn) (TaskListItem, error) {
		cardID, board, err := taskListCard(e, in.ID, authz.Edit)
		if err != nil {
			return TaskListItem{}, err
		}
		err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
			var sets []string
			var args []any
			if in.Name != nil {
				n := strings.TrimSpace(*in.Name)
				if n == "" {
					return ops.Invalid("name cannot be empty")
				}
				if err := ops.CheckLen("name", n, ops.MaxNameLen); err != nil {
					return err
				}
				sets, args = append(sets, "name=?"), append(args, n)
			}
			if in.ShowOnFrontOfCard != nil {
				sets, args = append(sets, "show_on_front_of_card=?"), append(args, b2i(*in.ShowOnFrontOfCard))
			}
			if in.HideCompletedTasks != nil {
				sets, args = append(sets, "hide_completed_tasks=?"), append(args, b2i(*in.HideCompletedTasks))
			}
			pos, ok, err := place(e.Ctx, tx, "task_lists", "card_id=?", []any{cardID}, in.ID, in.AfterID, in.BeforeID, in.Position)
			if err != nil {
				return err
			}
			if ok {
				sets, args = append(sets, "position=?"), append(args, pos)
			}
			if len(sets) == 0 {
				return nil
			}
			args = append(args, in.ID)
			_, err = tx.ExecContext(e.Ctx, `UPDATE task_lists SET `+strings.Join(sets, ",")+` WHERE id=?`, args...)
			return err
		})
		if err != nil {
			return TaskListItem{}, err
		}
		emit(e, "taskListUpdate", board, cardID, "tasklist.updated", map[string]any{"taskListId": in.ID})
		return getTaskList(e, e.DB, in.ID)
	})

	ops.Register(ops.Op{Name: "tasklist.delete", Summary: "Delete a task list and its tasks", Method: "DELETE", Path: "/task-lists/{id}",
		UI: "POST /ui/task-lists/{id}/delete"}, func(e *ops.Env, in IDIn) (DeletedOut, error) {
		cardID, board, err := taskListCard(e, in.ID, authz.Edit)
		if err != nil {
			return DeletedOut{}, err
		}
		if _, err := e.DB.ExecContext(e.Ctx, `DELETE FROM task_lists WHERE id=?`, in.ID); err != nil {
			return DeletedOut{}, err
		}
		emit(e, "taskListDelete", board, cardID, "tasklist.deleted", map[string]any{"taskListId": in.ID})
		return DeletedOut{in.ID, cardID}, nil
	})

	ops.Register(ops.Op{Name: "task.create", Summary: "Add a task (optionally linked to another card) to a task list", Method: "POST", Path: "/task-lists/{taskListId}/tasks",
		UI: "POST /ui/task-lists/{taskListId}/tasks"}, func(e *ops.Env, in TaskCreateIn) (TaskItem, error) {
		cardID, board, err := taskListCard(e, in.TaskListID, authz.Edit)
		if err != nil {
			return TaskItem{}, err
		}
		explicitName := strings.TrimSpace(in.Name)
		name := explicitName
		if name != "" {
			if err := ops.CheckLen("name", name, ops.MaxNameLen); err != nil {
				return TaskItem{}, err
			}
		}
		eventName := explicitName
		var linked any
		if in.LinkedCardID != nil && *in.LinkedCardID != "" {
			if err := checkLinkedCard(e, *in.LinkedCardID, cardID); err != nil {
				return TaskItem{}, err
			}
			linked = *in.LinkedCardID
			if name == "" {
				var shared int
				_ = e.DB.QueryRowContext(e.Ctx, `SELECT EXISTS(SELECT 1 FROM card_placements p1 JOIN card_placements p2 ON p2.board_id=p1.board_id WHERE p1.card_id=? AND p2.card_id=?)`, cardID, *in.LinkedCardID).Scan(&shared)
				if shared != 0 {
					_ = e.DB.QueryRowContext(e.Ctx, `SELECT name FROM cards WHERE id=?`, *in.LinkedCardID).Scan(&name)
					name = clip(strings.TrimSpace(name), ops.MaxNameLen)
				}
				if name == "" {
					name = opaqueLinkedCardLabel
				}
			}
			eventName = opaqueLinkedCardLabel
		}
		if name == "" {
			return TaskItem{}, ops.Invalid("name or linkedCardId is required")
		}
		var assignee any
		if in.AssigneeUserID != nil && *in.AssigneeUserID != "" {
			if err := checkAssignee(e, cardID, *in.AssigneeUserID); err != nil {
				return TaskItem{}, err
			}
			assignee = *in.AssigneeUserID
		}
		id := db.NewID()
		err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(e.Ctx, `INSERT INTO tasks(id,task_list_id,linked_card_id,assignee_user_id,position,name,is_completed,created_at) VALUES(?,?,?,?,?,?,?,?)`,
				id, in.TaskListID, linked, assignee, endPosition(e.Ctx, tx, "tasks", "task_list_id=?", in.TaskListID), name, b2i(in.IsCompleted), db.Now())
			return err
		})
		if err != nil {
			return TaskItem{}, err
		}
		emit(e, "taskCreate", board, cardID, "task.created", map[string]any{"taskId": id, "taskListId": in.TaskListID, "name": eventName})
		return getTask(e, e.DB, id)
	})

	ops.Register(ops.Op{Name: "task.update", Summary: "Edit, complete, assign, link, move or reorder a task", Method: "PATCH", Path: "/tasks/{id}",
		UI: "POST /ui/tasks/{id}"}, func(e *ops.Env, in TaskUpdateIn) (TaskItem, error) {
		listID, cardID, board, err := taskCard(e, in.ID, authz.Edit)
		if err != nil {
			return TaskItem{}, err
		}
		if in.AssigneeUserID != nil && *in.AssigneeUserID != "" {
			if err := checkAssignee(e, cardID, *in.AssigneeUserID); err != nil {
				return TaskItem{}, err
			}
		}
		if in.LinkedCardID != nil && *in.LinkedCardID != "" {
			if err := checkLinkedCard(e, *in.LinkedCardID, cardID); err != nil {
				return TaskItem{}, err
			}
		}
		if in.TaskListID != "" && in.TaskListID != listID {
			var c string
			if e.DB.QueryRowContext(e.Ctx, `SELECT card_id FROM task_lists WHERE id=?`, in.TaskListID).Scan(&c) != nil || c != cardID {
				return TaskItem{}, ops.Invalid("target task list must belong to the same card")
			}
		}
		wasDone := false
		_ = e.DB.QueryRowContext(e.Ctx, `SELECT is_completed FROM tasks WHERE id=?`, in.ID).Scan(&wasDone)
		err = e.DB.Tx(e.Ctx, func(tx *sql.Tx) error {
			var sets []string
			var args []any
			if in.Name != nil {
				n := strings.TrimSpace(*in.Name)
				if n == "" {
					return ops.Invalid("name cannot be empty")
				}
				if err := ops.CheckLen("name", n, ops.MaxNameLen); err != nil {
					return err
				}
				sets, args = append(sets, "name=?"), append(args, n)
			}
			if in.IsCompleted != nil {
				sets, args = append(sets, "is_completed=?"), append(args, b2i(*in.IsCompleted))
			}
			if in.AssigneeUserID != nil {
				sets, args = append(sets, "assignee_user_id=?"), append(args, nz(*in.AssigneeUserID))
			}
			if in.LinkedCardID != nil {
				sets, args = append(sets, "linked_card_id=?"), append(args, nz(*in.LinkedCardID))
			}
			target := listID
			moved := in.TaskListID != "" && in.TaskListID != listID
			if moved {
				target = in.TaskListID
				sets, args = append(sets, "task_list_id=?"), append(args, target)
			}
			pos, ok, err := place(e.Ctx, tx, "tasks", "task_list_id=?", []any{target}, in.ID, in.AfterID, in.BeforeID, in.Position)
			if err != nil {
				return err
			}
			if !ok && moved {
				pos, ok = endPosition(e.Ctx, tx, "tasks", "task_list_id=?", target), true
			}
			if ok {
				sets, args = append(sets, "position=?"), append(args, pos)
			}
			if len(sets) == 0 {
				return nil
			}
			args = append(args, in.ID)
			_, err = tx.ExecContext(e.Ctx, `UPDATE tasks SET `+strings.Join(sets, ",")+` WHERE id=?`, args...)
			return err
		})
		if err != nil {
			return TaskItem{}, err
		}
		t, err := getTask(e, e.DB, in.ID)
		if err != nil {
			return t, err
		}
		typ := "taskUpdate"
		if in.IsCompleted != nil && *in.IsCompleted != wasDone {
			typ = "taskComplete"
			if !*in.IsCompleted {
				typ = "taskReopen"
			}
		}
		eventName := t.Name
		if t.LinkedCardID != nil && *t.LinkedCardID != "" {
			eventName = opaqueLinkedCardLabel
		}
		emit(e, typ, board, cardID, "task.updated", map[string]any{"taskId": in.ID, "name": eventName, "isCompleted": t.IsCompleted})
		return t, nil
	})

	ops.Register(ops.Op{Name: "task.delete", Summary: "Delete a task", Method: "DELETE", Path: "/tasks/{id}",
		UI: "POST /ui/tasks/{id}/delete"}, func(e *ops.Env, in IDIn) (DeletedOut, error) {
		_, cardID, board, err := taskCard(e, in.ID, authz.Edit)
		if err != nil {
			return DeletedOut{}, err
		}
		if _, err := e.DB.ExecContext(e.Ctx, `DELETE FROM tasks WHERE id=?`, in.ID); err != nil {
			return DeletedOut{}, err
		}
		emit(e, "taskDelete", board, cardID, "task.deleted", map[string]any{"taskId": in.ID})
		return DeletedOut{in.ID, cardID}, nil
	})
}
