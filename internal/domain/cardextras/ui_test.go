package cardextras_test

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/crueber/weave/internal/domain/cardextras"
	"github.com/crueber/weave/internal/ops"
	"github.com/crueber/weave/internal/testutil"
	"github.com/crueber/weave/internal/web"
)

type uiClient struct {
	t    *testing.T
	h    http.Handler
	user *ops.Principal
	base *ops.Env
}

func newUI(t *testing.T) *uiClient {
	e := fixture(t)
	c := &uiClient{t: t, base: e, user: editor}
	mux := http.NewServeMux()
	web.Mount(mux, func(r *http.Request) *ops.Env {
		env := testutil.As(e, c.user)
		env.Ctx, env.Req = r.Context(), r
		return env
	})
	c.h = mux
	return c
}

func (c *uiClient) do(method, path string, form url.Values) *httptest.ResponseRecorder {
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	r := httptest.NewRequest(method, path, body)
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	r.Header.Set("HX-Request", "true")
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	return w
}

func (c *uiClient) ok(method, path string, form url.Values, want ...string) string {
	c.t.Helper()
	w := c.do(method, path, form)
	if w.Code != 200 {
		c.t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
	}
	for _, s := range want {
		if !strings.Contains(w.Body.String(), s) {
			c.t.Fatalf("%s %s: missing %q in\n%s", method, path, s, w.Body.String())
		}
	}
	return w.Body.String()
}

func TestUIFragments(t *testing.T) {
	c := newUI(t)

	// tasks
	c.ok("GET", "/ui/cards/c1/tasks", nil, `id="x-tasks"`, "New task list")
	body := c.ok("POST", "/ui/cards/c1/task-lists", url.Values{"name": {"Checklist"}}, "Checklist")
	tl := between(body, `data-id="`, `"`, 0)
	c.ok("POST", "/ui/task-lists/"+tl+"/tasks", url.Values{"name": {"Write tests"}, "assigneeUserId": {"uview"}, "linkedCardId": {""}}, "Write tests", "Vic")
	body = c.ok("POST", "/ui/task-lists/"+tl+"/tasks", url.Values{"name": {"Second"}}, "Second")
	tasks := call[[]cardextras.TaskListItem](t, c.base, "tasklist.list", cardextras.TaskListsIn{CardID: "c1"})[0].Tasks
	c.ok("POST", "/ui/tasks/"+tasks[0].ID, url.Values{"isCompleted": {"true"}}, "done")
	c.ok("POST", "/ui/tasks/reorder", url.Values{"id": {tasks[1].ID}, "container": {tl}, "beforeId": {tasks[0].ID}}, "Second")
	w := c.do("POST", "/ui/tasks/reorder?_card=c1", url.Values{"id": {tasks[1].ID}, "container": {tl}, "afterId": {tasks[0].ID}})
	if w.Header().Get("HX-Retarget") != "#x-tasks" || w.Header().Get("HX-Reswap") != "outerHTML" {
		t.Fatalf("reorder headers: %v", w.Header())
	}
	c.ok("POST", "/ui/task-lists/"+tl+"", url.Values{"hideCompletedTasks": {"true"}}, "completed hidden")
	c.ok("POST", "/ui/tasks/"+tasks[1].ID+"/delete", nil)
	c.ok("POST", "/ui/task-lists/"+tl+"/delete", nil, "No task lists yet")

	// comments render markdown, while the edit form keeps the raw source so editing round-trips
	c.ok("GET", "/ui/cards/c1/comments", nil, "Comments", "No comments yet")
	body = c.ok("POST", "/ui/cards/c1/comments", url.Values{"text": {"**bold** and [link](https://a.io)\n\n- one\n\n`code`\n\n> quoted"}}, "(1)")
	rendered := commentBody(t, body)
	for _, want := range []string{"<strong>bold</strong>", `href="https://a.io"`, "<li>one</li>", "<code>code</code>", "<blockquote>quoted</blockquote>"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("comment markdown: missing %q in %s", want, rendered)
		}
	}
	if strings.Contains(rendered, "**bold**") {
		t.Fatalf("comment markdown not rendered: %s", rendered)
	}
	if !strings.Contains(body, ">**bold** and [link](https://a.io)") {
		t.Fatalf("edit form lost the raw markdown:\n%s", body)
	}

	// hostile bodies stay literal text (escaped, and the link scheme is not honoured)
	body = c.ok("POST", "/ui/cards/c1/comments", url.Values{"text": {"<b>hi</b> <script>alert(1)</script> [x](javascript:alert(1))"}}, "(2)")
	rendered = commentBody(t, body)
	if !strings.Contains(rendered, "&lt;b&gt;hi&lt;/b&gt;") || !strings.Contains(rendered, "&lt;script&gt;") {
		t.Fatalf("hostile comment not escaped: %s", rendered)
	}
	if strings.Contains(rendered, "<script") || strings.Contains(rendered, `<a href="javascript`) {
		t.Fatalf("hostile comment became markup: %s", rendered)
	}
	hostile := call[cardextras.CommentsOut](t, c.base, "comment.list", cardextras.CommentsIn{CardID: "c1"}).Items[0]
	if hostile.Text != "<b>hi</b> <script>alert(1)</script> [x](javascript:alert(1))" {
		t.Fatalf("comment text stored rendered? %q", hostile.Text)
	}
	c.ok("POST", "/ui/comments/"+hostile.ID+"/delete", nil, "(1)")

	cm := call[cardextras.CommentsOut](t, c.base, "comment.list", cardextras.CommentsIn{CardID: "c1"}).Items[0]
	c.ok("POST", "/ui/comments/"+cm.ID, url.Values{"text": {"changed"}}, "changed", "(edited)")
	c.user = viewer
	c.ok("GET", "/ui/cards/c1/comments", nil, "do not have permission")
	if w := c.do("POST", "/ui/cards/c1/comments", url.Values{"text": {"x"}}); w.Code != 403 {
		t.Fatalf("viewer comment: %d", w.Code)
	}
	c.user = outsider
	if w := c.do("GET", "/ui/cards/c1/comments", nil); w.Code != 404 {
		t.Fatalf("outsider: %d", w.Code)
	}
	c.user = editor
	c.ok("POST", "/ui/comments/"+cm.ID+"/delete", nil, "(0)")

	// attachments: multipart upload, link, thumbnail + download routes, media page
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "pic.png")
	_, _ = fw.Write(pngBytes(500, 300))
	_ = mw.Close()
	r := httptest.NewRequest("POST", "/ui/cards/c1/attachments", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, r)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "pic.png") || !strings.Contains(rec.Body.String(), "cover") {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	c.ok("POST", "/ui/cards/c1/attachments", url.Values{"url": {"https://example.org/doc"}}, "example.org")
	atts := call[[]cardextras.AttachmentItem](t, c.base, "attachment.list", cardextras.CardIDIn{CardID: "c1"})
	img := atts[0]
	dl := c.do("GET", img.DownloadURL, nil)
	if dl.Code != 200 || dl.Header().Get("Content-Type") != "image/png" || !strings.HasPrefix(dl.Header().Get("Content-Disposition"), "inline") {
		t.Fatalf("download: %d %v", dl.Code, dl.Header())
	}
	th := c.do("GET", img.ThumbnailURL, nil)
	if th.Code != 200 || th.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("thumb: %d", th.Code)
	}
	c.user = outsider
	if w := c.do("GET", img.DownloadURL, nil); w.Code != 404 {
		t.Fatalf("outsider download: %d", w.Code)
	}
	c.user = editor
	c.ok("GET", "/boards/b1/media?type=image", nil, "pic.png", "Images")
	if strings.Contains(c.ok("GET", "/boards/b1/media?type=image", nil), "example.org") {
		t.Fatal("link shown in image filter")
	}
	c.ok("GET", "/boards/b1/media?type=doc", nil, "example.org")
	c.ok("POST", "/ui/attachments/"+img.ID+"/cover", url.Values{"unset": {"true"}}, "Make cover")
	c.ok("POST", "/ui/attachments/"+img.ID+"/delete", nil)

	// custom fields: card modal empty state (link to Board settings, no + Group), Board settings UI, and repeatable + standalone values
	emptyModal := c.ok("GET", "/ui/cards/c1/fields", nil, "No custom fields yet", "Configure in Board settings", "/boards/b1/settings?section=fields")
	if strings.Contains(emptyModal, "+ Group") || strings.Contains(emptyModal, "addgroup") || strings.Contains(emptyModal, "board-wide") {
		t.Fatalf("card modal still contains schema editing UI: %s", emptyModal)
	}
	// Read-only viewer sees nothing when empty
	c.user = viewer
	if w := c.do("GET", "/ui/cards/c1/fields", nil); w.Code != 200 || strings.TrimSpace(w.Body.String()) != "" {
		t.Fatalf("viewer empty fields should render empty, got %d %q", w.Code, w.Body.String())
	}
	c.user = editor

	// Board settings UI: standalone field + repeatable group + drop + move
	c.ok("GET", "/ui/boards/b1/custom-fields", nil, "New standalone field", "New field group")
	c.ok("POST", "/ui/custom-fields", url.Values{"_ctx": {"settings"}, "_board": {"b1"}, "boardId": {"b1"}, "name": {"Priority"}, "type": {"text"}}, "Priority")
	c.ok("POST", "/ui/custom-field-groups", url.Values{"_ctx": {"settings"}, "_board": {"b1"}, "boardId": {"b1"}, "name": {"Parts"}, "repeatable": {"on"}}, "Parts")
	bf := call[cardextras.BoardFieldsOut](t, c.base, "customfield.list", cardextras.BoardFieldsIn{BoardID: "b1"})
	g := bf.Groups[0]
	sf := bf.Fields[0]
	c.ok("POST", "/ui/custom-fields", url.Values{"_ctx": {"settings"}, "_board": {"b1"}, "groupId": {g.ID}, "name": {"Kind"}, "type": {"select"}, "options": {"gear, cog\nwheel"}}, "Kind", "gear, cog, wheel")
	c.ok("POST", "/ui/custom-fields", url.Values{"_ctx": {"settings"}, "_board": {"b1"}, "groupId": {g.ID}, "name": {"Qty"}, "type": {"number"}}, "Qty")
	c.ok("POST", "/ui/boards/b1/custom-field-groups/"+g.ID+"/move", url.Values{}, "Parts")
	c.ok("POST", "/ui/boards/b1/custom-fields/drop", url.Values{"id": {sf.ID}, "container": {""}}, "Priority")

	// Card modal renders standalone field without group header + repeatable group table
	cardHTML := c.ok("GET", "/ui/cards/c1/fields", nil, "Priority", "Parts", "table")
	if strings.Contains(cardHTML, "+ Group") || strings.Contains(cardHTML, "x-fg-menu") || strings.Contains(cardHTML, "board-wide") {
		t.Fatalf("card modal must not contain group edit menus or board-wide chip: %s", cardHTML)
	}
	c.ok("POST", "/ui/cards/c1/custom-field-values", url.Values{"groupId": {""}, "fieldId": {sf.ID}, "content": {"P1"}}, `value="P1"`)
	c.ok("POST", "/ui/cards/c1/custom-field-groups/"+g.ID+"/rows", nil, "Remove")
	c.ok("POST", "/ui/cards/c1/custom-field-groups/"+g.ID+"/rows", nil)
	cgs := call[[]cardextras.GroupItem](t, c.base, "customfieldgroup.list", cardextras.GroupListIn{CardID: "c1"})
	var repG cardextras.GroupItem
	for _, x := range cgs {
		if x.ID == g.ID {
			repG = x
		}
	}
	c.ok("POST", "/ui/cards/c1/custom-field-values", url.Values{"groupId": {repG.ID}, "fieldId": {repG.Fields[1].ID}, "rowId": {repG.Rows[0].ID}, "content": {"12"}}, `value="12"`)
	if w := c.do("POST", "/ui/cards/c1/custom-field-values", url.Values{"groupId": {repG.ID}, "fieldId": {repG.Fields[1].ID}, "rowId": {repG.Rows[0].ID}, "content": {"abc"}}); w.Code != 422 {
		t.Fatalf("invalid number: %d", w.Code)
	}
	c.ok("POST", "/ui/custom-field-rows/reorder?_card=c1", url.Values{"id": {repG.Rows[1].ID}, "container": {repG.ID}, "beforeId": {repG.Rows[0].ID}}, "Remove")

	// time
	c.ok("GET", "/ui/cards/c1/time", nil, "Time tracking", "Start")
	c.ok("POST", "/ui/cards/c1/time/start", nil, "running", "Stop")
	c.ok("POST", "/ui/cards/c1/time/stop", nil, "Start")
	c.ok("POST", "/ui/cards/c1/time-entries", url.Values{"hours": {"1"}, "minutes": {"5"}, "note": {"fixing"}}, "1h 05m 00s", "fixing")

	// activity
	c.ok("GET", "/ui/cards/c1/activity", nil, "Activity", "commented")
	c.ok("GET", "/ui/boards/b1/activity", nil, "Board activity", "Card one")
	c.user = outsider
	if w := c.do("GET", "/ui/boards/b1/activity", nil); w.Code != 404 {
		t.Fatalf("outsider board activity: %d", w.Code)
	}
}

// TestTasksInlineRename covers the checklist name's in-place editor: editors get a data-task-edit hook, read-only
// viewers get a plain span, and the name-only POST the editor sends keeps the task's assignee (task.update pointers).
func TestTasksInlineRename(t *testing.T) {
	c := newUI(t)
	c.ok("POST", "/ui/cards/c1/task-lists", url.Values{"name": {"Checklist"}}, "Checklist")
	tl := call[[]cardextras.TaskListItem](t, c.base, "tasklist.list", cardextras.TaskListsIn{CardID: "c1"})[0]
	c.ok("POST", "/ui/task-lists/"+tl.ID+"/tasks", url.Values{"name": {"Rename me"}, "assigneeUserId": {"uview"}}, "Rename me")
	tasks := call[[]cardextras.TaskListItem](t, c.base, "tasklist.list", cardextras.TaskListsIn{CardID: "c1"})[0].Tasks
	if len(tasks) != 1 {
		t.Fatalf("tasks: %+v", tasks)
	}
	id := tasks[0].ID

	c.ok("GET", "/ui/cards/c1/tasks", nil, `data-task-edit="`+id+`"`, `aria-label="Edit task: Rename me"`)
	// what the inline editor posts: name only, so the assignee survives
	body := c.ok("POST", "/ui/tasks/"+id, url.Values{"name": {"Renamed"}}, "Renamed", "Vic")
	if strings.Contains(body, `aria-label="Edit task: Rename me"`) {
		t.Fatalf("stale task name after rename:\n%s", body)
	}
	got := call[[]cardextras.TaskListItem](t, c.base, "tasklist.list", cardextras.TaskListsIn{CardID: "c1"})[0].Tasks[0]
	if got.Name != "Renamed" || got.AssigneeUserID == nil || *got.AssigneeUserID != "uview" {
		t.Fatalf("name-only update changed more than the name: %+v", got)
	}

	c.user = viewer
	body = c.ok("GET", "/ui/cards/c1/tasks", nil, "Renamed")
	if strings.Contains(body, "data-task-edit") {
		t.Fatalf("read-only viewer got an edit hook:\n%s", body)
	}
	if !strings.Contains(body, `<span class="x-grow x-ttext">Renamed</span>`) {
		t.Fatalf("read-only task name is not a plain span:\n%s", body)
	}
}

// commentBody returns the rendered body of the first comment in a comments fragment.
func commentBody(t *testing.T, frag string) string {
	t.Helper()
	const prefix = `<div class="x-text cards-md`
	i := strings.Index(frag, prefix)
	if i < 0 {
		t.Fatalf("no rendered comment body in\n%s", frag)
	}
	rest := frag[i+len(prefix):]
	gt := strings.IndexByte(rest, '>')
	if gt < 0 {
		t.Fatalf("malformed comment body tag in\n%s", frag)
	}
	rest = rest[gt+1:]
	end := strings.Index(rest, "</div>")
	if end < 0 {
		t.Fatalf("unclosed comment body tag in\n%s", frag)
	}
	return rest[:end]
}

func TestCommentClickToEditUI(t *testing.T) {
	c := newUI(t)
	c.ok("POST", "/ui/cards/c1/comments", url.Values{"text": {"Hello **markdown** [site](https://example.com)"}}, "(1)")
	cm := call[cardextras.CommentsOut](t, c.base, "comment.list", cardextras.CommentsIn{CardID: "c1"}).Items[0]

	// Author: click-to-edit on body + inline hidden editor + delete-only menu (no edit form in ... menu)
	authorHTML := c.ok("GET", "/ui/cards/c1/comments", nil,
		`data-comment="`+cm.ID+`"`,
		`class="x-text cards-md is-editable"`,
		`data-comment-click="`+cm.ID+`"`,
		`data-comment-form="`+cm.ID+`"`,
		`hx-post="/ui/comments/`+cm.ID+`"`,
		`hx-post="/ui/comments/`+cm.ID+`/delete"`,
		`data-comment-cancel`,
		`>Hello **markdown** [site](https://example.com)</textarea>`,
	)
	menuBody := between(authorHTML, `class="x-menu x-pop x-cmenu"`, `</details>`, 0)
	if menuBody == "" || strings.Contains(menuBody, "<form") || strings.Contains(menuBody, "<textarea") || strings.Contains(menuBody, "Edit comment") || !strings.Contains(menuBody, "Delete") {
		t.Fatalf("comment menu should contain delete only, got:\n%s", menuBody)
	}

	// Manager viewing someone else's comment: delete-only ... menu, NO click-to-edit or inline form
	c.user = admin
	mgrHTML := c.ok("GET", "/ui/cards/c1/comments", nil, `class="x-text cards-md"`, `hx-post="/ui/comments/`+cm.ID+`/delete"`)
	for _, forbid := range []string{"is-editable", "data-comment-click", "data-comment-form"} {
		if strings.Contains(mgrHTML, forbid) {
			t.Fatalf("manager viewing another's comment unexpectedly got %q:\n%s", forbid, mgrHTML)
		}
	}

	// Non-author commenter or viewer: no ... menu, no click-to-edit, no inline form
	for _, p := range []*ops.Principal{commenter, viewer} {
		c.user = p
		roHTML := c.ok("GET", "/ui/cards/c1/comments", nil, `class="x-text cards-md"`)
		for _, forbid := range []string{"x-cmenu", "is-editable", "data-comment-click", "data-comment-form", "/delete"} {
			if strings.Contains(roHTML, forbid) {
				t.Fatalf("user %s unexpectedly got %q:\n%s", p.UserID, forbid, roHTML)
			}
		}
	}
}

// between returns the nth (0-based) substring between start and end.
func between(s, start, end string, n int) string {
	for i := 0; ; i++ {
		a := strings.Index(s, start)
		if a < 0 {
			return ""
		}
		s = s[a+len(start):]
		b := strings.Index(s, end)
		if i == n {
			return s[:b]
		}
	}
}
