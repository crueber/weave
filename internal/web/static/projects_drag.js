// Project page: drag a board tile you manage onto a sub-project tile to move the board into it.
// Delegated listeners only so HTMX refreshes of #projects-boards-grid and #projects-children stay wired.
(function () {
  if (window._projDragInit) return;
  window._projDragInit = true;
  var dragging = null; // { id, name, el }

  function pageEl() { return document.querySelector('.projects-page[data-project-id]'); }
  function clearDrag() {
    if (dragging && dragging.el) dragging.el.classList.remove('is-dragging');
    var p = pageEl();
    if (p) p.classList.remove('is-board-dragging');
    document.querySelectorAll('.psub.is-drop-over').forEach(function (el) { el.classList.remove('is-drop-over'); });
    dragging = null;
  }
  function toast(msg) {
    document.body.dispatchEvent(new CustomEvent('toast', { detail: { value: msg } }));
  }

  document.addEventListener('dragstart', function (e) {
    var tile = e.target.closest && e.target.closest('.projects-page .projects-board.pb[data-board-movable="1"]');
    if (!tile) return;
    var p = pageEl();
    if (!p || !p.querySelector('.psub[data-board-drop="1"]')) {
      e.preventDefault();
      return;
    }
    dragging = { id: tile.dataset.boardId, name: tile.dataset.boardName || '', el: tile };
    if (e.dataTransfer) {
      e.dataTransfer.effectAllowed = 'move';
      e.dataTransfer.setData('text/plain', tile.dataset.boardId);
    }
    tile.classList.add('is-dragging');
    p.classList.add('is-board-dragging');
  });

  document.addEventListener('dragend', clearDrag);

  document.addEventListener('dragover', function (e) {
    if (!dragging) return;
    var target = e.target.closest && e.target.closest('.psub[data-board-drop="1"]');
    if (!target) return;
    e.preventDefault();
    if (e.dataTransfer) e.dataTransfer.dropEffect = 'move';
    if (!target.classList.contains('is-drop-over')) target.classList.add('is-drop-over');
  });

  document.addEventListener('dragenter', function (e) {
    if (!dragging) return;
    var target = e.target.closest && e.target.closest('.psub[data-board-drop="1"]');
    if (!target) return;
    e.preventDefault();
    target.classList.add('is-drop-over');
  });

  document.addEventListener('dragleave', function (e) {
    var target = e.target.closest && e.target.closest('.psub[data-board-drop="1"]');
    if (!target || target.contains(e.relatedTarget)) return;
    target.classList.remove('is-drop-over');
  });

  document.addEventListener('drop', function (e) {
    if (!dragging) return;
    var target = e.target.closest && e.target.closest('.psub[data-board-drop="1"]');
    if (!target) return;
    e.preventDefault();
    var board = dragging;
    var destId = target.dataset.subprojectId;
    var destName = target.dataset.subprojectName || '';
    var p = pageEl();
    var projectId = p ? p.dataset.projectId : '';
    var wasLast = p ? p.querySelectorAll('#projects-boards-grid .projects-board.pb').length <= 1 : false;
    clearDrag();
    if (!board.id || !destId) return;

    var body = new URLSearchParams({ _from: 'project', projectId: destId });
    fetch('/ui/boards/' + encodeURIComponent(board.id) + '/move', {
      method: 'POST',
      credentials: 'same-origin',
      headers: { 'HX-Request': 'true', 'Content-Type': 'application/x-www-form-urlencoded' },
      body: body.toString()
    }).then(function (r) {
      if (!r.ok) {
        return r.text().then(function (txt) {
          throw new Error((txt && txt.trim()) || 'Could not move board');
        });
      }
      var msg = destName ? ('Moved ' + (board.name || 'board') + ' to ' + destName) : 'Board moved';
      if (wasLast) {
        try { sessionStorage.setItem('weave-toast', msg); } catch (x) { /* storage off */ }
        location.reload();
        return;
      }
      toast(msg);
      if (window.htmx && projectId) {
        window.htmx.ajax('GET', '/ui/projects/' + encodeURIComponent(projectId) + '/tiles', { target: '#projects-boards-grid', swap: 'outerHTML' });
        window.htmx.ajax('GET', '/ui/projects/' + encodeURIComponent(projectId) + '/children', { target: '#projects-children', swap: 'outerHTML' });
      } else {
        location.reload();
      }
    }).catch(function (err) {
      toast(err && err.message ? err.message : 'Could not move board');
    });
  });
})();
