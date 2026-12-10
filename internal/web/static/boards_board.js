// Boards core: shared helpers (window.Boards), live refresh over SSE that never clobbers
// what the user is doing (per-column merge), toasts with Undo, collapse state.
(function () {
  if (window.Boards) { window.Boards.setup && window.Boards.setup(); return; }
  var W = window.Weave;
  var B = window.Boards = { dragging: false };
  var esc = W.esc;
  B.esc = esc;

  B.body = function () { return document.getElementById('board-body'); };
  B.lists = function () { return document.getElementById('board-lists'); };
  B.boardId = function () { var el = document.getElementById('board-live'); return (el && el.dataset.board) || ''; };
  // ?board= for the card fragments of this page: a card on several boards renders as it is on THIS board
  B.boardQ = function () { var b = B.boardId(); return b ? '?board=' + encodeURIComponent(b) : ''; };
  B.canEdit = function () { var l = B.lists(); return !!(l && l.dataset.canEdit); };
  B.reduced = function () { return window.matchMedia && matchMedia('(prefers-reduced-motion: reduce)').matches; };

  // Track the board's active query string so refreshes and closing sheets never drop active filters (?q=...&view=list).
  function queryOf(u) { if (!u) return ''; var i = u.indexOf('?'); return i >= 0 ? u.slice(i) : ''; }
  var boardSearch = location.search;
  function syncBoardSearch() {
    if (/^\/boards\/[^/]+$/.test(location.pathname)) { boardSearch = location.search; return; }
    var b = B.body(), bu = b && b.dataset && b.dataset.bodyUrl;
    if (bu && !/\/archive(?:[?]|$)/.test(bu)) boardSearch = queryOf(bu);
  }
  syncBoardSearch();
  B.search = function () {
    if (/^\/boards\/[^/]+$/.test(location.pathname)) boardSearch = location.search;
    return boardSearch;
  };

  // ---- announcements + toasts ----
  B.announce = function (msg) {
    var r = document.getElementById('boards-announce'); if (!r) return;
    r.textContent = ''; setTimeout(function () { r.textContent = msg; }, 30);
  };
  B.toast = function (msg, o) {
    var opts = { board: true };
    if (o) for (var k in o) opts[k] = o[k];
    return W.toast(msg, opts);
  };

  // ---- tiny fetch helper that speaks htmx (so handlers answer with fragments) ----
  B.post = W.post;
  B.fragment = function (html) { var t = document.createElement('template'); t.innerHTML = html.trim(); return t.content; };
  // refetch one tile (after quick edit / closing the card sheet) and put focus back on it when asked
  B.refreshTile = function (id, focus) {
    return fetch('/ui/cards/' + id + '/tile' + B.boardQ(), { credentials: 'same-origin', headers: { 'HX-Request': 'true', 'X-Requested-With': 'weave' } })
      .then(function (r) { if (!r.ok) { B.refresh(true); return null; } return r.text(); })
      .then(function (html) {
        var cur = document.getElementById('tile-' + id); if (!cur) return;
        if (html) { var t = B.fragment(html).firstElementChild; if (t) { cur.replaceWith(t); B.process(t); cur = t; } }
        if (focus) { var l = cur.querySelector('.boards-tile-link'); if (l) l.focus({ preventScroll: true }); }
      });
  };
  B.process = function (el) { if (window.htmx && el) htmx.process(el); };

  // ---- collapse state (per browser; falls back to the column's data-collapsed-default) ----
  var collapsed = W.ls.getJSON('weave.boards.collapsed') || {};
  function isColCollapsed(col) {
    var id = col.dataset.id;
    if (Object.prototype.hasOwnProperty.call(collapsed, id)) return !!collapsed[id];
    return col.dataset.collapsedDefault === '1';
  }
  B.setCollapsed = function (col, on) {
    col.classList.toggle('is-collapsed', on);
    var b = col.querySelector('[data-collapse]'); if (b) { b.setAttribute('aria-expanded', on ? 'false' : 'true'); b.setAttribute('aria-label', (on ? 'Expand' : 'Collapse') + ' list'); }
    var def = col.dataset.collapsedDefault === '1';
    if (on === def) delete collapsed[col.dataset.id];
    else collapsed[col.dataset.id] = on ? 1 : 0;
    W.ls.setJSON('weave.boards.collapsed', collapsed);
  };
  B.initCol = function (col) {
    var on = isColCollapsed(col);
    col.classList.toggle('is-collapsed', on);
    var b = col.querySelector('[data-collapse]');
    if (b) {
      b.setAttribute('aria-expanded', on ? 'false' : 'true');
      if (on) b.setAttribute('aria-label', 'Expand list');
    }
    col.__sig = col.__sig || null;
  };
  B.recount = function (col) {
    var n = col.querySelectorAll('.boards-tile:not(.is-pending)').length, c = col.querySelector('[data-count]');
    if (c) c.textContent = n;
    var w = col.querySelector('[data-wip]');
    if (w) { // soft WIP badge: total = cards in the column (unfiltered); n is the number shown
      var tot = Math.max(0, (parseInt(w.dataset.total, 10) || 0) + n - (parseInt(w.dataset.visible, 10) || 0));
      w.dataset.total = tot; w.dataset.visible = n;
      var lim = parseInt(w.dataset.wip, 10) || 0, over = tot > lim, wn = w.querySelector('[data-wip-n]');
      if (wn) wn.textContent = tot;
      var flag = w.querySelector('.boards-wip-flag');
      if (over && !flag) { flag = document.createElement('b'); flag.className = 'boards-wip-flag'; flag.setAttribute('aria-hidden', 'true'); flag.textContent = '!'; w.insertBefore(flag, w.firstChild); }
      else if (!over && flag) flag.remove();
      w.classList.toggle('is-over', over);
      var txt = tot + ' of ' + lim + ' cards, soft WIP limit' + (over ? ', over the limit' : '');
      w.setAttribute('aria-label', txt); w.title = txt;
    }
  };

  // ---- applying server state without clobbering the user ----
  function busyCol(col) {
    // the Inbox (boards_inbox.js) never re-renders under a capture in progress, not even with the caret carried over
    if (col.classList.contains('boards-inbox') && activeComposer(col)) return true;
    // an open list menu lives in #popover-root while open: it is keyed by list id (WeavePop registry), not by DOM position
    return !!col.querySelector('.boards-col-title-input, .boards-menu[open], .boards-tile.is-pending, .boards-tile.is-grabbed, [data-busy]') || col.classList.contains('is-origin') ||
      !!(window.WeavePop && WeavePop.isOpen(col.dataset.id));
  }
  function activeComposer(col) {
    var c = col.querySelector('.boards-composer');
    if (!c) return null;
    var ta = c.querySelector('textarea');
    return (c.classList.contains('is-open') || (ta && ta.value)) ? c : null;
  }
  // Replace col with its fresh server rendering, but carry over scroll position and a
  // live composer (with focus and caret) so typing is never interrupted.
  function mergeCol(old, fresh) {
    var imp = document.importNode(fresh, true);
    var comp = activeComposer(old), ae = document.activeElement, sel = null;
    if (comp) {
      var nc = imp.querySelector('.boards-composer');
      var top = comp.parentNode && comp.parentNode.classList.contains('boards-cards');
      if (ae && comp.contains(ae) && typeof ae.selectionStart === 'number') sel = [ae.selectionStart, ae.selectionEnd];
      if (nc) { if (top) { nc.remove(); imp.querySelector('.boards-cards').prepend(comp); } else nc.replaceWith(comp); }
    }
    var oc = old.querySelector('.boards-cards'), st = oc ? oc.scrollTop : 0;
    var tileFocus = ae && ae.closest && ae.closest('.boards-tile') && old.contains(ae) ? ae.closest('.boards-tile').dataset.id : '';
    imp.__sig = fresh.outerHTML;
    old.replaceWith(imp);
    var nc2 = imp.querySelector('.boards-cards'); if (nc2) nc2.scrollTop = st;
    B.initCol(imp); B.process(imp);
    if (comp && ae && comp.contains(ae)) { ae.focus({ preventScroll: true }); try { if (sel) ae.setSelectionRange(sel[0], sel[1]); else if (ae.value !== undefined) ae.setSelectionRange(ae.value.length, ae.value.length); } catch (e) { /* */ } }
    else if (tileFocus) { var l = imp.querySelector('#tile-' + esc(tileFocus) + ' .boards-tile-link'); if (l) l.focus({ preventScroll: true }); }
    return imp;
  }

  function sweepPops() { if (window.WeavePop) WeavePop.sweep(); }
  // column / list-menu owner of any element, also for a portaled menu popover
  B.colOf = function (el) { return window.WeavePop ? WeavePop.colOf(el) : (el && el.closest && el.closest('.boards-col')); };
  B.menuOf = function (el) { return window.WeavePop ? WeavePop.menuOf(el) : (el && el.closest && el.closest('details.boards-menu')); };
  function colsOf(box) { return [].slice.call(box.children).filter(function (c) { return c.classList.contains('boards-col'); }); }
  B.applyBody = function (html) {
    var doc = new DOMParser().parseFromString(html, 'text/html');
    var nb = doc.getElementById('board-body'), cur = B.body();
    if (!nb || !cur) return false;
    var curLists = B.lists(), newLists = nb.querySelector('.boards-lists');
    // keep the view links in sync (they carry the filter query): hrefs only, so the top-bar switcher and the phone picker both follow
    doc.querySelectorAll('a[data-view]').forEach(function (a) {
      var h = a.getAttribute('href');
      document.querySelectorAll('a[data-view="' + a.dataset.view + '"]').forEach(function (c) { if (c.getAttribute('href') !== h) c.setAttribute('href', h); });
    });
    // active-filter chips
    var nchips = nb.querySelector('.boards-chips'), cchips = cur.querySelector('.boards-chips');
    if (cchips && nchips) { if (cchips.outerHTML !== nchips.outerHTML) cchips.replaceWith(document.importNode(nchips, true)); }
    else if (cchips) cchips.remove();
    else if (nchips) cur.prepend(document.importNode(nchips, true));
    if (!curLists || !newLists) { // list/grid view (or a view switch): plain swap
      if (B.dragging) return true;
      var imp = document.importNode(nb, true); cur.replaceWith(imp); B.process(imp); setup(); sweepPops();
      document.dispatchEvent(new CustomEvent('boards:body-swap'));
      return true;
    }
    var scrollX = curLists.scrollLeft;
    var oldCols = {}; colsOf(curLists).forEach(function (c) { oldCols[c.dataset.id] = c; });
    var prev = null, seen = {}, dirty = false;
    colsOf(newLists).forEach(function (nc) {
      var id = nc.dataset.id, old = oldCols[id], node;
      seen[id] = 1;
      if (!old) {
        node = document.importNode(nc, true); node.__sig = nc.outerHTML; B.initCol(node);
        node.classList.add('is-new'); curLists.insertBefore(node, prev ? prev.nextElementSibling : curLists.firstElementChild); B.process(node);
      } else if (busyCol(old)) { node = old; dirty = true; }
      else if (old.__sig === nc.outerHTML) node = old;
      else node = mergeCol(old, nc);
      var want = prev ? prev.nextElementSibling : curLists.firstElementChild;
      if (want !== node && !node.classList.contains('is-origin')) curLists.insertBefore(node, want);
      prev = node;
    });
    Object.keys(oldCols).forEach(function (id) { if (!seen[id] && !oldCols[id].classList.contains('is-origin')) oldCols[id].remove(); });
    curLists.scrollLeft = scrollX;
    sweepPops();
    return dirty ? 'dirty' : true;
  };

  var es = null, esBoard = null, timer = null;
  function archiveView() { return document.querySelector('#archive-view[data-kind="archived"], #archive-view[data-kind="trash"]'); }
  function archiveMode() {
    var root = document.getElementById('board-shell');
    var show = new URL(location.href).searchParams.get('show');
    return !!archiveView() || show === 'archived' || show === 'trash' ||
      !!(root && (root.dataset.show === 'archived' || root.dataset.show === 'trash'));
  }
  function archiveBusy() {
    var a = archiveView();
    if (!a || B.dragging || document.querySelector('.htmx-request')) return true;
    var bar = a.querySelector('#archive-bulk-bar');
    if ((bar && !bar.hidden) || a.querySelector('input[data-archive-check="card"]:checked')) return true;
    var active = document.activeElement;
    if (active && (active.isContentEditable || /^(INPUT|SELECT|TEXTAREA)$/.test(active.tagName))) return true;
    if (active && active.closest && active.closest('.boards-composer')) return true;
    return Array.prototype.some.call(document.querySelectorAll('.boards-composer'), function (c) {
      var input = c.querySelector('textarea');
      return c.classList.contains('is-open') || !!(input && input.value);
    });
  }
  function archiveQuery(a) {
    var form = a && a.querySelector('#archive-filters'), params = new URLSearchParams(location.search);
    // A card sheet owns location while it is open; its archive form still holds the board's current query.
    if (form) {
      var data = new FormData(form);
      params = new URLSearchParams();
      ['q', 'labelId', 'memberId', 'fromListId', 'since', 'until', 'sort', 'dir', 'view'].forEach(function (key) {
        var value = data.get(key);
        if (value) params.set(key, value);
      });
      params.set('show', a.dataset.kind);
    } else if (a) params.set('show', a.dataset.kind);
    params.delete('cursor');
    return params.toString();
  }
  function archiveRefreshValid(id, query, kind) {
    var current = archiveView(), body = B.body();
    return !!current && current.dataset.kind === kind && B.boardId() === id && !!body && body.contains(current) &&
      archiveQuery(current) === query && !archiveBusy();
  }
  function fetchArchive(url) {
    return fetch(url, { credentials: 'same-origin', headers: { 'HX-Request': 'true', 'X-Requested-With': 'weave' } })
      .then(function (r) { return r.ok ? r.text() : Promise.reject(); });
  }
  function archiveCursorDoc(html) {
    // Cursor responses are bare table rows; the table context keeps DOMParser from discarding their tags.
    return new DOMParser().parseFromString('<table><tbody id="archive-cursor-rows">' + html + '</tbody></table>', 'text/html');
  }
  function archivePages(html, loaded, id, query, kind) {
    var doc = new DOMParser().parseFromString(html, 'text/html'), rows = doc.getElementById('archive-rows');
    if (!rows) return Promise.reject(new Error('archive refresh returned no rows'));
    function next() {
      if (rows.querySelectorAll('tr.archive-row[data-card-id]').length >= loaded) return Promise.resolve(doc);
      var more = doc.getElementById('archive-load-more'), url = more && more.getAttribute('hx-get');
      if (!url || url === 'false') return Promise.resolve(doc);
      return fetchArchive(url).then(function (cursorHTML) {
        if (!archiveRefreshValid(id, query, kind)) return null;
        var cursor = archiveCursorDoc(cursorHTML), source = cursor.getElementById('archive-cursor-rows');
        if (!source) return Promise.reject(new Error('archive cursor returned no rows'));
        source.querySelectorAll('tr').forEach(function (row) { rows.appendChild(doc.importNode(row, true)); });
        var pager = cursor.getElementById('archive-pager'), oldPager = doc.getElementById('archive-pager');
        if (pager && oldPager) oldPager.replaceWith(doc.importNode(pager, true));
        else if (oldPager) oldPager.remove();
        return next();
      });
    }
    return next().then(function (finalDoc) { return finalDoc ? finalDoc.body.innerHTML : null; });
  }
  var pendingRefresh = false;
  var pendingTiles = {}, pendingDeletes = {}, patchTimer = null;
  function clearPendingPatches() {
    clearTimeout(patchTimer);
    patchTimer = null;
    pendingTiles = {};
    pendingDeletes = {};
  }
  B.refresh = function (force) {
    // Archive / Trash owns its table: SSE and scheduled refreshes must not replace rows or a selection.
    if (archiveMode() && !force) return;
    var id = B.boardId(); if (!id || !B.body()) return;
    if (document.hidden && !force) { pendingRefresh = true; return; }
    pendingRefresh = false;
    clearPendingPatches();
    if (archiveMode()) {
      var a = archiveView();
      if (!a || archiveBusy()) return;
      var kind = a.dataset.kind, query = archiveQuery(a);
      var loaded = a.querySelectorAll('#archive-rows tr.archive-row[data-card-id]').length;
      return fetchArchive('/ui/boards/' + id + '/archive' + (query ? '?' + query : ''))
        .then(function (html) {
          if (!archiveRefreshValid(id, query, kind)) return null;
          return archivePages(html, loaded, id, query, kind);
        })
        .then(function (html) {
          // A Show/filter request or new selection/typing may have won while the pages were in flight.
          if (!html || !archiveRefreshValid(id, query, kind)) return;
          var body = B.body();
          body.innerHTML = html;
          B.process(body); setup(); sweepPops();
          document.dispatchEvent(new CustomEvent('boards:body-swap'));
        })
        .catch(function (err) { if (err && window.console) console.error('boards archive refresh failed', err); /* offline: the next explicit refresh retries */ });
    }
    if (B.dragging) { B.schedule(1200); return; }
    if (force) document.querySelectorAll('.boards-col').forEach(function (c) { c.__sig = null; });
    return fetch('/ui/boards/' + id + '/body' + B.search(), { credentials: 'same-origin', headers: { 'HX-Request': 'true', 'X-Requested-With': 'weave' } })
      .then(function (r) { return r.ok ? r.text() : Promise.reject(); })
      .then(function (html) {
        if (archiveMode()) return; // the Show request won the race while this refresh was in flight
        if (B.dragging) { B.schedule(1200); return; }
        if (B.applyBody(html) === 'dirty') B.schedule(2500);
      })
      .catch(function (err) { if (err && window.console) console.error('boards refresh failed', err); /* offline: the next event retries */ });
  };
  B.schedule = function (ms) { if (archiveMode()) return; clearTimeout(timer); timer = setTimeout(B.refresh, ms || 300); };

  var structuralEvents = {
    'board.updated': true, 'board.deleted': true,
    'list.created': true, 'list.updated': true, 'list.deleted': true, 'list.moved': true, 'list.cleared': true,
    'listener.joined': true, 'listener.left': true
  };
  var filterMetaEvents = {
    'card.updated': true, 'card.claimed': true, 'card.released': true,
    'card.member.added': true, 'card.member.removed': true,
    'card.label.added': true, 'card.label.removed': true,
    'card.placement.changed': true
  };
  var detailEvents = {
    'comment.created': true, 'comment.deleted': true,
    'task.created': true, 'task.updated': true, 'task.deleted': true,
    'tasklist.created': true, 'tasklist.updated': true, 'tasklist.deleted': true,
    'attachment.created': true, 'attachment.updated': true, 'attachment.deleted': true,
    'time.updated': true
  };
  var liveNames = [
    'board.updated', 'board.deleted',
    'list.created', 'list.updated', 'list.deleted', 'list.moved', 'list.cleared',
    'card.created', 'card.updated', 'card.deleted', 'card.moved', 'card.claimed', 'card.released',
    'card.placed', 'card.unplaced', 'card.placement.changed',
    'label.created', 'label.updated', 'label.deleted',
    'card.member.added', 'card.member.removed',
    'card.label.added', 'card.label.removed',
    'task.created', 'task.updated', 'task.deleted',
    'tasklist.created', 'tasklist.updated', 'tasklist.deleted',
    'comment.created', 'comment.deleted',
    'attachment.created', 'attachment.updated', 'attachment.deleted',
    'listener.joined', 'listener.left', 'time.updated'
  ];
  document.addEventListener('visibilitychange', function () {
    if (!document.hidden && pendingRefresh && B.boardId()) {
      pendingRefresh = false;
      B.schedule(50);
    }
  });
  function scheduleRefresh() { clearPendingPatches(); if (B.boardId()) B.schedule(300); }
  function isKanban() { return !archiveMode() && !!B.lists(); }
  function hasActiveFilter() {
    if (document.querySelector('.boards-chips')) return true;
    var p = new URLSearchParams(B.search());
    return !!(p.get('q') || p.get('label') || p.get('member') || p.get('due'));
  }
  function hasBlockedTiles() { return !!document.querySelector('.boards-tile[data-blocked="1"]'); }
  function removeTileLocal(id) {
    var cur = document.getElementById('tile-' + id); if (!cur) return;
    var col = cur.closest('.boards-col');
    if (col && busyCol(col)) { B.schedule(1200); return; }
    cur.remove();
    if (col) { col.__sig = null; B.recount(col); }
  }
  function insertTileOrdered(col, tile) {
    var box = col.querySelector('.boards-cards');
    if (!box) { B.schedule(200); return; }
    var pos = parseFloat(tile.dataset.pos), id = tile.dataset.id || '';
    if (isNaN(pos)) { B.schedule(200); return; }
    var ref = null, ch = box.children;
    for (var i = 0; i < ch.length; i++) {
      var o = ch[i];
      if (!o.classList || !o.classList.contains('boards-tile') || o === tile || o.classList.contains('is-pending')) continue;
      var op = parseFloat(o.dataset.pos), oid = o.dataset.id || '';
      if (isNaN(op)) continue;
      if (op > pos || (op === pos && oid > id)) { ref = o; break; }
    }
    box.insertBefore(tile, ref || box.querySelector('.boards-empty-list'));
  }
  function applyTileElement(tile) {
    var id = tile && tile.dataset && tile.dataset.id, listId = tile && tile.dataset && tile.dataset.list;
    if (!id) return;
    var targetCol = listId ? document.getElementById('col-' + listId) : null;
    if (!targetCol) { removeTileLocal(id); return; }
    var cur = document.getElementById('tile-' + id), oldCol = cur ? cur.closest('.boards-col') : null;
    if ((oldCol && busyCol(oldCol)) || busyCol(targetCol)) { B.schedule(1200); return; }
    var hadFocus = !!(cur && cur.contains(document.activeElement));
    if (cur && oldCol === targetCol && cur.dataset.pos === tile.dataset.pos) {
      cur.replaceWith(tile);
      B.process(tile);
      targetCol.__sig = null;
    } else {
      if (cur) cur.remove();
      insertTileOrdered(targetCol, tile);
      B.process(tile);
      targetCol.__sig = null;
      B.recount(targetCol);
      if (oldCol && oldCol !== targetCol) { oldCol.__sig = null; B.recount(oldCol); }
    }
    if (hadFocus) {
      var l = tile.querySelector('.boards-tile-link');
      if (l) l.focus({ preventScroll: true });
    }
  }
  function patchCount() {
    var n = 0, k;
    for (k in pendingTiles) if (Object.prototype.hasOwnProperty.call(pendingTiles, k)) n++;
    for (k in pendingDeletes) if (Object.prototype.hasOwnProperty.call(pendingDeletes, k)) n++;
    return n;
  }
  function queueTile(id) { delete pendingDeletes[id]; pendingTiles[id] = true; schedulePatch(); }
  function queueDelete(id) { delete pendingTiles[id]; pendingDeletes[id] = true; schedulePatch(); }
  function schedulePatch() {
    if (document.hidden) { clearPendingPatches(); pendingRefresh = true; return; }
    if (!isKanban()) { clearPendingPatches(); scheduleRefresh(); return; }
    if (patchCount() > 5) { clearPendingPatches(); B.schedule(200); return; }
    clearTimeout(patchTimer);
    patchTimer = setTimeout(flushPatch, 150);
  }
  function flushPatch() {
    patchTimer = null;
    if (document.hidden) { clearPendingPatches(); pendingRefresh = true; return; }
    if (!isKanban()) { clearPendingPatches(); scheduleRefresh(); return; }
    if (B.dragging) { clearTimeout(patchTimer); patchTimer = setTimeout(flushPatch, 1200); return; }
    var delIds = Object.keys(pendingDeletes), tileIds = Object.keys(pendingTiles);
    pendingDeletes = {}; pendingTiles = {};
    if (delIds.length + tileIds.length > 5) { B.schedule(200); return; }
    delIds.forEach(removeTileLocal);
    var boardQ = B.boardQ();
    tileIds.forEach(function (id) {
      fetch('/ui/cards/' + id + '/tile' + boardQ, { credentials: 'same-origin', headers: { 'HX-Request': 'true', 'X-Requested-With': 'weave' } })
        .then(function (r) {
          if (r.status === 404) { removeTileLocal(id); return null; }
          if (!r.ok) { B.schedule(300); return null; }
          return r.text();
        })
        .then(function (html) {
          if (!html || !isKanban()) return;
          var tile = B.fragment(html).firstElementChild;
          if (!tile || !tile.classList.contains('boards-tile')) { B.schedule(300); return; }
          applyTileElement(tile);
        })
        .catch(function () { B.schedule(300); });
    });
  }
  function onLiveEvent(name, ev) {
    if (!B.boardId()) return;
    var msg = null;
    try { msg = JSON.parse((ev && ev.data) || '{}'); } catch (err) { scheduleRefresh(); return; }
    var d = (msg && msg.data) || {}, cardId = d.cardId || d.id || '';
    if (!isKanban() || d.rebalanced || d.draft || d.auto === 'applyTemplate' || d.auto === 'bulkRestore' || d.auto === 'bulkDelete') {
      scheduleRefresh(); return;
    }
    if (structuralEvents[name]) { scheduleRefresh(); return; }
    if (name === 'label.created') return;
    if (name === 'label.updated' || name === 'label.deleted') {
      if (d.groupId || !d.id) { scheduleRefresh(); return; }
      var matches = document.querySelectorAll('.boards-tile[data-labels~="' + esc(d.id) + '"]');
      if (!matches.length) return;
      if (matches.length > 5) { scheduleRefresh(); return; }
      for (var i = 0; i < matches.length; i++) {
        var tid = matches[i].dataset.id;
        if (tid) queueTile(tid);
      }
      return;
    }
    if (name === 'card.deleted' || name === 'card.unplaced') {
      if (!cardId) { scheduleRefresh(); return; }
      if (hasBlockedTiles()) { scheduleRefresh(); return; }
      if (hasActiveFilter()) {
        if (document.getElementById('tile-' + cardId)) scheduleRefresh();
        return;
      }
      queueDelete(cardId);
      return;
    }
    if (name === 'card.moved') {
      if (!cardId || hasActiveFilter()) { scheduleRefresh(); return; }
      var toCol = d.toListId ? document.getElementById('col-' + d.toListId) : null;
      var cur = document.getElementById('tile-' + cardId), fromCol = cur ? cur.closest('.boards-col') : null;
      if (hasBlockedTiles() && ((toCol && toCol.dataset.listType === 'closed') || (fromCol && fromCol.dataset.listType === 'closed'))) {
        scheduleRefresh(); return;
      }
      if (d.toListId && !toCol) { queueDelete(cardId); return; }
      queueTile(cardId);
      return;
    }
    if (name === 'card.created' || name === 'card.placed') {
      if (!cardId || hasActiveFilter()) { scheduleRefresh(); return; }
      queueTile(cardId);
      return;
    }
    if (filterMetaEvents[name]) {
      if (!cardId || hasActiveFilter()) { scheduleRefresh(); return; }
      if (name === 'card.updated' && Array.isArray(d.changed) && d.changed.indexOf('isClosed') >= 0 && hasBlockedTiles()) {
        scheduleRefresh(); return;
      }
      queueTile(cardId);
      return;
    }
    if (detailEvents[name]) {
      if (!cardId) { scheduleRefresh(); return; }
      if (!document.getElementById('tile-' + cardId)) return;
      queueTile(cardId);
      return;
    }
    scheduleRefresh();
  }
  // The tab's one realtime stream belongs to notify_live.js (layout); the board adds its room and
  // listeners to it. After a dropped connection comes back, refresh once (rooms have no replay).
  var live = window.WeaveLive;
  if (live) {
    liveNames.forEach(function (n) { live.on(n, function (ev) { onLiveEvent(n, ev); }); });
    live.on('message', scheduleRefresh);
    live.on('reconnect', scheduleRefresh);
    live.on('list.updated', autoArchived);
  }
  function setup() {
    document.querySelectorAll('.boards-col').forEach(function (c) { if (!c.__init) { c.__init = 1; c.__sig = c.outerHTML; B.initCol(c); } });
    var id = B.boardId();
    if (id === esBoard) return;
    esBoard = id;
    if (live) { live.setRooms('board', id ? ['board:' + id] : []); return; }
    if (es) { es.close(); es = null; }
    if (!id || !window.EventSource) return;
    es = new EventSource('/events?rooms=board:' + encodeURIComponent(id));
    liveNames.forEach(function (n) { es.addEventListener(n, function (ev) { onLiveEvent(n, ev); }); });
    es.onmessage = scheduleRefresh;
    es.addEventListener('list.updated', autoArchived);
  }
  // A column's auto-archive rule ran (one summary event per pass; the per-card events are quiet): say so once. The
  // board itself redraws through the debounced refresh above.
  function autoArchived(ev) {
    var d; try { d = JSON.parse(ev.data); } catch (x) { return; }
    var data = (d && d.data) || {}, n = +data.autoArchived || 0; if (!n || !B.toast) return;
    var col = document.getElementById('col-' + (d.listId || data.id || '')), t = col && col.querySelector('.boards-col-title');
    var name = t ? t.textContent.trim() : 'A column';
    B.toast(name + ': archived ' + n + (n === 1 ? ' older card' : ' older cards') + ' (keeps the newest ' + (+data.keep || 0) + ')');
  }
  B.setup = setup;
  document.addEventListener('DOMContentLoaded', setup);
  if (document.readyState !== 'loading') setup();

  document.addEventListener('boards:refresh', function () { B.schedule(50); });
  document.addEventListener('htmx:afterRequest', function (e) {
    if (e.target && e.target.matches && e.target.matches('[data-boards-refresh]') && e.detail.successful) B.schedule(50);
  });

  // The filter form swaps #board-body: route that through the merge so open composers survive.
  document.body.addEventListener('htmx:beforeSwap', function (e) {
    var t = e.detail.target;
    if (!t || t.id !== 'board-body' || !e.detail.serverResponse) return;
    if (B.applyBody(e.detail.serverResponse)) {
      e.detail.shouldSwap = false;
      var p = e.detail.pathInfo && (e.detail.pathInfo.finalRequestPath || e.detail.pathInfo.requestPath);
      var el = e.detail.elt, push = el && el.closest && el.closest('[hx-push-url]');
      var pushURL = push && push.getAttribute('hx-push-url');
      try {
        if (pushURL && pushURL !== 'false') {
          var target = pushURL === 'true' ? p : pushURL;
          if (target) {
            boardSearch = queryOf(target);
            var absolute = new URL(target, location.href).href;
            if (absolute !== location.href) history.pushState(history.state, '', target);
          }
        } else if (p) { boardSearch = queryOf(p); history.replaceState(history.state, '', p); }
      } catch (x) { /* history can be unavailable in embedded views */ }
    }
  });
  // other mutations answered with 4xx: show the message as a toast (htmx would swap by default)
  document.body.addEventListener('htmx:responseError', function (e) {
    var msg = W.errorOf(e.detail.xhr.responseText || '');
    if (msg && B.toast) { B.toast(msg, { error: true }); }
  });

  // Saved filters always capture the live filter form (minus the view).
  document.addEventListener('htmx:configRequest', function (e) {
    var el = e.detail.elt;
    if (!el || !el.matches || !el.matches('[data-boards-save]')) return;
    var f = document.getElementById('board-filter'); if (!f) return;
    var p = new URLSearchParams(new FormData(f)); p.delete('view');
    e.detail.parameters['query'] = p.toString();
  });

  // Undo toast for forgiving archive; the server hands us the reverse op's URL.
  document.addEventListener('boards:undo', function (e) {
    var d = e.detail || {};
    if (d.id) { var tile = document.getElementById('tile-' + d.id); if (tile) { var col = tile.closest('.boards-col'); tile.remove(); col && B.recount(col); } }
    B.closePop && B.closePop();
    B.announce((d.msg || 'Archived') + '. Press Undo to restore.');
    B.toast(d.msg || 'Archived', { action: 'Undo', onAction: function () {
      B.post(d.url, {}).then(function (r) {
        if (!r.ok) { B.toast(r.error, { error: true }); return; }
        B.announce('Restored');
        Promise.resolve(B.refresh(true)).then(function () {   // keyboard flow: put focus back on the restored card
          var l = d.refocus && document.querySelector('#tile-' + esc(d.id) + ' .boards-tile-link');
          if (l) { l.focus({ preventScroll: true }); l.closest('.boards-tile').scrollIntoView({ block: 'nearest', inline: 'nearest' }); }
        });
      });
    } });
  });
  // submitting a list-menu action closes the menu so the refreshed column can apply
  document.body.addEventListener('htmx:beforeRequest', function (e) {
    var el = e.detail.elt, v = e.detail.requestConfig && e.detail.requestConfig.verb;
    if (!el || !el.closest || v === 'get') return;
    var d = B.menuOf(el); if (d) d.removeAttribute('open');
  });
  // close open list menus / filter dropdowns when clicking elsewhere
  document.addEventListener('pointerdown', function (e) {
    document.querySelectorAll('details.boards-menu[open], details.boards-dd[open]').forEach(function (d) { if (!d.contains(e.target) && !(d._pop && d._pop.contains(e.target))) d.removeAttribute('open'); });
  });
  document.addEventListener('keydown', function (e) {
    if (e.key === 'Escape') document.querySelectorAll('details.boards-menu[open], details.boards-dd[open]').forEach(function (d) { d.removeAttribute('open'); var s = d.querySelector('summary'); s && s.focus(); });
  });
  // keep filter dropdown triggers in sync while checkboxes/radios change inside #board-filter
  document.addEventListener('change', function (e) {
    var t = e.target, f = t && t.closest && t.closest('#board-filter');
    if (!f) return;
    if (t.name === 'label' || t.name === 'member') {
      var kind = t.name === 'label' ? 'labels' : 'members';
      var dd = f.querySelector('[data-filter-dd="' + kind + '"]');
      if (dd) {
        var n = dd.querySelectorAll('input[name="' + t.name + '"]:checked').length;
        dd.classList.toggle('is-active', n > 0);
        var cnt = dd.querySelector('[data-dd-count]');
        if (cnt) { cnt.textContent = n; cnt.hidden = n === 0; }
      }
    } else if (t.name === 'due') {
      var dueDd = f.querySelector('[data-filter-dd="due"]');
      if (dueDd) {
        var r = dueDd.querySelector('input[name="due"]:checked');
        dueDd.classList.toggle('is-active', !!(r && r.value));
        var lbl = dueDd.querySelector('[data-dd-label]');
        var nameEl = r && r.closest('.boards-dd-opt') && r.closest('.boards-dd-opt').querySelector('.boards-dd-name');
        if (lbl && nameEl) lbl.textContent = nameEl.textContent;
        dueDd.open = false;
      }
    }
  });
})();
