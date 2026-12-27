// Live stopwatch display for the card time-tracking fragment.
// Only runs a 1s interval while a running .x-clock[data-started] is in the DOM; skips ticks while hidden.
(function () {
  if (window._xClockInit) return;
  window._xClockInit = true;
  var timer = null;
  function tick() {
    if (document.hidden) return;
    var clocks = document.querySelectorAll('.x-clock[data-started]');
    if (!clocks.length) { clearInterval(timer); timer = null; return; }
    clocks.forEach(function (el) {
      var t = Date.parse(el.dataset.started);
      if (isNaN(t)) return;
      var s = Math.max(0, Math.floor((Date.now() - t) / 1000)) + (parseInt(el.dataset.base, 10) || 0);
      var h = Math.floor(s / 3600), m = Math.floor(s % 3600 / 60), sec = s % 60, p = function (n) { return String(n).padStart(2, '0'); };
      el.textContent = h > 0 ? h + 'h ' + p(m) + 'm ' + p(sec) + 's' : m > 0 ? m + 'm ' + p(sec) + 's' : sec + 's';
    });
  }
  function sync() {
    var has = !!document.querySelector('.x-clock[data-started]');
    if (has && !timer) { tick(); timer = setInterval(tick, 1000); }
    else if (!has && timer) { clearInterval(timer); timer = null; }
  }
  document.addEventListener('htmx:afterSwap', sync);
  document.addEventListener('close', sync, true);
  document.addEventListener('visibilitychange', function () { if (!document.hidden) sync(); });
  if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', sync);
  else sync();
})();

// Inline task rename: the checklist name is a button (data-task-edit); a click swaps it for an input in the same box,
// Enter/blur saves it with a name-only task.update (POST /ui/tasks/{id}, the op's pointer fields keep assignee, link
// and completion), Esc cancels. htmx re-renders #x-tasks (the section's own target/swap) so the list state stays right.
(function () {
  if (window.__xTaskEdit) return;
  window.__xTaskEdit = true;

  var active = null;   // {input, btn} of the one open editor
  var saving = null;   // {id, btn} of the save in flight: the swap replaces it, a failure shows it again

  function toast(msg) {
    var W = window.Weave;
    if (W && W.toast) W.toast(msg, { error: true });
  }
  function sheetBoard() {
    var cm = document.getElementById('card-modal');
    return cm && cm.dataset.board ? cm.dataset.board : '';
  }
  function editor(id) {
    return document.querySelector('[data-task-edit="' + id + '"]');
  }

  function finish(input, save) {
    if (!active || active.input !== input || input.dataset.done) return;
    input.dataset.done = '1';
    var btn = active.btn, li = active.li, id = btn.dataset.taskEdit, old = btn.textContent;
    active = null;
    var name = input.value.trim();
    input.remove();
    if (!save || !name || name === old || !window.htmx) {
      btn.hidden = false;
      if (li && li.isConnected) li.draggable = true;
      btn.focus({ preventScroll: true });
      return;
    }
    var values = { name: name };
    var board = sheetBoard();
    if (board) values.board = board;
    saving = { id: id, btn: btn, li: li };
    htmx.ajax('POST', '/ui/tasks/' + encodeURIComponent(id), {
      source: document.getElementById('x-tasks'),
      target: '#x-tasks',
      swap: 'outerHTML',
      values: values
    });
  }

  function start(btn) {
    var id = btn.dataset.taskEdit;
    if (!id || btn.hidden) return;
    if (active && active.input.isConnected) active.input.blur();   // one editor at a time: commit the other
    var input = document.createElement('input');
    input.type = 'text';
    input.className = 'x-grow x-ttext x-ttext-input';
    input.value = btn.textContent;
    input.maxLength = 255;
    input.autocomplete = 'off';
    input.setAttribute('aria-label', 'Task name');
    btn.hidden = true;
    btn.after(input);
    // the row is draggable (sortable): suspend that while editing so a mouse drag selects text instead of moving the row
    var li = btn.closest('.x-task');
    if (li) li.draggable = false;
    active = { input: input, btn: btn, li: li };
    input.focus();
    input.select();
    input.addEventListener('blur', function () { finish(input, true); });
  }

  document.addEventListener('click', function (e) {
    var btn = e.target.closest && e.target.closest('[data-task-edit]');
    if (!btn || btn.hidden || e.button !== 0 || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
    // the name click only starts the edit: never the card, another menu or the row's drag handle
    e.preventDefault();
    e.stopPropagation();
    start(btn);
  });

  // Enter saves, Esc restores. Captured on window so the sheet's Esc layer (cards_ui.js, document capture) and the
  // modal dialog's own Esc-close never see it: Esc must cancel the edit, not the card sheet.
  window.addEventListener('keydown', function (e) {
    if (!active || e.target !== active.input || e.isComposing) return;
    if (e.key === 'Enter') { e.preventDefault(); e.stopPropagation(); finish(active.input, true); }
    else if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); finish(active.input, false); }
  }, true);

  // focus the re-rendered name after a successful save (the section swap replaces the input's row)
  document.addEventListener('htmx:afterSettle', function () {
    if (!saving) return;
    var b = editor(saving.id);
    if (!b || b.hidden) return;
    saving = null;
    b.focus({ preventScroll: true });
  });

  // a failed save leaves the row as it was: show the old name again (and say so) instead of a lost edit
  document.addEventListener('htmx:responseError', failed);
  document.addEventListener('htmx:sendError', failed);
  function failed() {
    if (!saving) return;
    var b = saving.btn, li = saving.li;
    saving = null;
    if (b.isConnected) {
      b.hidden = false;
      if (li && li.isConnected) li.draggable = true;
      b.focus({ preventScroll: true });
    }
    toast('Could not rename the task');
  }
})();

// Inline comment edit: click directly on an editable comment body to open the markdown editor inline (leaving the ... menu
// for Delete only). Clicking links/controls or selecting text does not open the editor; Ctrl+Enter saves, Esc cancels.
(function () {
  if (window.__xCommentEdit) return;
  window.__xCommentEdit = true;

  var active = null; // {form, view, ta} of the single open comment editor

  function grow(ta) {
    var W = window.Weave;
    if (W && W.grow) W.grow(ta, Math.round(window.innerHeight * 0.4));
  }

  function close(restore) {
    if (!active) return;
    var cur = active;
    active = null;
    if (cur.ta && cur.ta.isConnected && restore) cur.ta.value = cur.ta.defaultValue;
    if (cur.form && cur.form.isConnected) cur.form.hidden = true;
    if (cur.view && cur.view.isConnected) cur.view.hidden = false;
  }

  function open(view) {
    var article = view.closest('.x-comment');
    var form = article && article.querySelector('[data-comment-form]');
    var ta = form && form.querySelector('[data-comment-edit-input]');
    if (!form || !ta) return;
    if (active && active.form !== form) close(true);
    var list = document.getElementById('x-comments');
    if (list) list.querySelectorAll('details.x-cmenu[open]').forEach(function (d) { d.removeAttribute('open'); });
    view.hidden = true;
    form.hidden = false;
    active = { form: form, view: view, ta: ta };
    grow(ta);
    form.scrollIntoView({ block: 'nearest' });
    ta.focus();
    ta.selectionStart = ta.selectionEnd = ta.value.length;
  }

  document.addEventListener('click', function (e) {
    var t = e.target;
    if (!t || !t.closest) return;
    if (t.closest('[data-comment-cancel]')) {
      e.preventDefault();
      close(true);
      return;
    }
    var view = t.closest('[data-comment-click]');
    if (!view || view.hidden) return;
    if (e.button !== 0 || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
    if (t.closest('a, button, input, summary, details')) return;
    if (window.getSelection && String(window.getSelection())) return;
    open(view);
  });

  document.addEventListener('input', function (e) {
    if (e.target && e.target.matches && e.target.matches('[data-comment-edit-input]')) grow(e.target);
  });

  // Esc cancels comment edit without closing the card modal; Ctrl/Cmd+Enter saves.
  window.addEventListener('keydown', function (e) {
    if (!active || !active.form.isConnected || active.form.hidden || !active.form.contains(e.target) || e.isComposing) return;
    if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) {
      if (e.target.matches && e.target.matches('[data-comment-edit-input]')) {
        e.preventDefault();
        e.stopPropagation();
        active.form.requestSubmit();
      }
    } else if (e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      close(true);
    }
  }, true);

  document.addEventListener('htmx:afterSwap', function () {
    if (active && !active.form.isConnected) active = null;
  });
})();
