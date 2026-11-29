// Board interactions: opening cards, quick edit popover, inline list rename, collapse,
// label chips, keyboard shortcuts and the ? help overlay.
(function () {
  var B = window.Boards, W = window.Weave; if (!B || B.keysInit) return; B.keysInit = true;
  var esc = B.esc;
  var HDR = { 'HX-Request': 'true', 'X-Requested-With': 'weave' };

  function modalOpen() { var m = document.getElementById('modal'); return !!(m && m.open); }
  function helpOpen() { var h = document.getElementById('boards-help'); return !!(h && h.open); }

  // ---- open a card (links keep working without JS / with ctrl+click) ----
  B.openCard = function (id) { if (window.CardSheet) CardSheet.open(id); else location.href = '/cards/' + id; };

  var hovered = null, lastPtrX = -1, lastPtrY = -1;
  function selectHoveredTile(e) {
    if (e.pointerType === 'touch') return;
    var t = e.target && e.target.closest && e.target.closest('.boards-tile:not(.is-pending)');
    if (!t) return;
    hovered = t;
    // Ignore synthetic pointerover when DOM moves under a stationary cursor (e.g. j/k or < / >).
    if (e.clientX === lastPtrX && e.clientY === lastPtrY) return;
    lastPtrX = e.clientX; lastPtrY = e.clientY;
    // Release stale keyboard focus on a *different* tile (e.g. after pressing < or >) so
    // card shortcuts immediately follow the newly hovered tile without stealing focus from inputs.
    var tf = tileFocused();
    if (tf && tf !== t && document.activeElement && document.activeElement.blur) {
      document.activeElement.blur();
    }
  }
  document.addEventListener('pointerover', selectHoveredTile);
  document.addEventListener('pointermove', function (e) {
    if (e.pointerType === 'touch') return;
    if (e.clientX === lastPtrX && e.clientY === lastPtrY) return;
    var t = e.target && e.target.closest && e.target.closest('.boards-tile:not(.is-pending)');
    if (!t) { lastPtrX = e.clientX; lastPtrY = e.clientY; return; }
    selectHoveredTile(e);
  });
  document.addEventListener('pointerout', function (e) {
    var t = e.target && e.target.closest && e.target.closest('.boards-tile');
    if (t && !t.contains(e.relatedTarget) && hovered === t) hovered = null;
  });
  document.addEventListener('mouseover', function (e) {
    var t = e.target && e.target.closest && e.target.closest('.boards-tile:not(.is-pending)');
    if (t) hovered = t;
  });
  document.addEventListener('mouseout', function (e) {
    var t = e.target && e.target.closest && e.target.closest('.boards-tile');
    if (t && !t.contains(e.relatedTarget) && hovered === t) hovered = null;
  });

  function tileFocused() { var a = document.activeElement; return a && a.closest ? a.closest('.boards-tile') : null; }
  // the tile a card shortcut acts on: the focused one, else the hovered one (boards_cardkeys.js uses it too)
  B.targetTile = function () {
    var t = tileFocused() || hovered;
    if (t && !document.contains(t)) t = t.id ? document.getElementById(t.id) : null;   // re-rendered under the mouse
    return t;
  };
  function currentCol() {
    var t = tileFocused() || hovered, c = t && t.closest('.boards-col'); if (c) return c;
    var a = document.activeElement; c = a && a.closest && a.closest('.boards-col'); if (c) return c;
    var h = document.querySelector('.boards-col:hover'); if (h) return h;
    return document.querySelector('.boards-col:not(.is-collapsed):not(.boards-inbox)');
  }

  document.addEventListener('click', function (e) {
    if (B.suppressClick && Date.now() - B.suppressClick < 250) { e.preventDefault(); e.stopPropagation(); return; }
    var t = e.target;
    var chip = t.closest('[data-label-toggle]');
    if (chip) { e.preventDefault(); e.stopPropagation(); var l = B.lists(); if (l) { var on = l.classList.toggle('labels-open'); W.ls.set('weave.boards.labels', on ? '1' : ''); } return; }
    var q = t.closest('[data-quick]');
    if (q) { e.preventDefault(); e.stopPropagation(); B.openQuick(q.closest('.boards-tile')); return; }
    var title = t.closest('[data-rename]');
    if (title && !e.defaultPrevented) { B.renameList(title.closest('.boards-col')); return; }
    var col = t.closest('[data-collapse]');
    if (col) { var c = B.colOf(col); var d = B.menuOf(col); if (d) d.removeAttribute('open'); if (c) B.setCollapsed(c, !c.classList.contains('is-collapsed')); return; }
    if (t.closest('[data-help]')) { B.showHelp(); return; }
    var openLink = t.closest('[data-open-card]');
    if (openLink) {
      if (e.button !== 0 || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey || !window.htmx) return;
      e.preventDefault(); B.closePop(); B.openCard(openLink.dataset.openCard); return;
    }
    // a click anywhere else on a tile opens it
    var tile = t.closest('.boards-tile');
    if (tile && !t.closest('a,button,input,textarea,select,summary,label') && e.button === 0 && window.htmx) { B.closePop(); B.openCard(tile.dataset.id); }
  });
  if (W.ls.get('weave.boards.labels') && B.lists()) B.lists().classList.add('labels-open');

  // ---- quick edit popover ----
  var popTile = null, popSeq = 0;
  B.bumpPopSeq = function () { return ++popSeq; };
  B.popSeq = function () { return popSeq; };
  B.closePop = function (focusTile) {
    popSeq++;
    var p = document.getElementById('boards-pop'); if (!p || p.hidden) return;
    var also = p.dataset.also || ''; delete p.dataset.also;
    p.hidden = true; p.innerHTML = ''; p._anchor = null;
    if (also) {   // the "also on" popover gives focus back to its marker (found again by card id after a live merge)
      var m = alsoBtn(also); popTile = null;
      if (m) { m.setAttribute('aria-expanded', 'false'); if (focusTile !== false) m.focus({ preventScroll: true }); }
      return;
    }
    // the tile may have been re-rendered meanwhile (live refresh, a picker's refreshTile): find it again by id
    var t = popTile && (document.contains(popTile) ? popTile : document.getElementById(popTile.id));
    if (focusTile !== false && t) { var l = t.querySelector('.boards-tile-link'); l && l.focus({ preventScroll: true }); }
    popTile = null;
  };
  B.setPopTile = function (t) { popTile = t; };   // the card-shortcut pickers share #boards-pop with quick edit
  B.openQuick = function (tile) {
    if (!tile) return;
    var p = document.getElementById('boards-pop'); if (!p) return;
    var id = tile.dataset.id;
    B.closePop(false);   // an open "also on" popover (or picker) gives way first, so its marker resets
    var seq = B.bumpPopSeq();
    popTile = tile;
    fetch('/ui/cards/' + id + '/quick' + B.boardQ(), { credentials: 'same-origin', headers: HDR }).then(function (r) { return r.ok ? r.text() : Promise.reject(); }).then(function (html) {
      if (seq !== popSeq) return;
      p.innerHTML = html; B.process(p); p.hidden = false;
      p._anchor = tile;
      W.place(p, tile, { align: 'left', cover: true });
      var n = p.querySelector('[data-quick-name]'); if (n) { n.focus(); n.select(); }
    }).catch(function () { if (seq !== popSeq) return; B.toast('Could not open quick edit', { error: true }); popTile = null; });
  };
  // ---- "also on N other boards" marker (a card on several boards): a popover listing the other boards the viewer can
  // see, in #boards-pop under the marker. It never opens the card sheet; Escape (above) / a click outside close it and
  // focus returns to the marker. Capture phase: the list view's row carries an hx-get that must not see this click.
  function alsoBtn(id) { return document.querySelector('[data-id="' + esc(id) + '"] [data-also-on]'); }
  B.openAlso = function (btn) {
    var p = document.getElementById('boards-pop'), row = btn.closest('[data-id]'); if (!p || !row) return;
    var id = row.dataset.id;
    if (!p.hidden && p.dataset.also === id) { B.closePop(); return; }   // the marker toggles its popover
    B.closePop(false);
    var seq = B.bumpPopSeq();
    fetch('/ui/cards/' + id + '/placements-popover' + B.boardQ(), { credentials: 'same-origin', headers: HDR }).then(function (r) { return r.ok ? r.text() : Promise.reject(); }).then(function (html) {
      if (seq !== popSeq) return;
      var b = btn.isConnected ? btn : alsoBtn(id); if (!b) return;
      p.innerHTML = html; p.hidden = false; p._anchor = b; p.dataset.also = id; popTile = null;
      b.setAttribute('aria-expanded', 'true');
      W.place(p, b, { align: 'left' });
      var f = p.querySelector('.boards-also-item') || p.querySelector('[data-also-pop]'); if (f) f.focus({ preventScroll: true });
    }).catch(function () { if (seq !== popSeq) return; B.toast('Could not list the other boards', { error: true }); });
  };
  document.addEventListener('click', function (e) {
    var b = e.target.closest && e.target.closest('[data-also-on]'); if (!b) return;
    e.preventDefault(); e.stopPropagation();
    if (B.suppressClick && Date.now() - B.suppressClick < 250) return;   // the end of a drag, not a click
    B.openAlso(b);
  }, true);
  // arrow keys move between the boards of the popover
  document.addEventListener('keydown', function (e) {
    if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp') return;
    var box = e.target.closest && e.target.closest('#boards-pop [data-also-pop]'); if (!box) return;
    var items = [].slice.call(box.querySelectorAll('.boards-also-item')), i = items.indexOf(document.activeElement); if (!items.length) return;
    e.preventDefault();
    items[(i + (e.key === 'ArrowDown' ? 1 : -1) + items.length) % items.length].focus();
  });
  document.addEventListener('boards:closepop', function () { var t = popTile; B.announce('Card updated'); B.closePop(); if (t) B.refreshTile(t.dataset.id, true); });
  document.addEventListener('pointerdown', function (e) {
    var p = document.getElementById('boards-pop');
    if (p && !p.contains(e.target) && !(e.target.closest && e.target.closest('[data-quick],[data-also-on]'))) B.closePop(false);
  });
  document.addEventListener('keydown', function (e) {
    var p = document.getElementById('boards-pop');
    if (e.key === 'Escape') {
      if (!p || p.hidden) { popSeq++; return; }
      e.preventDefault(); e.stopPropagation(); B.closePop();
    } else if (p && !p.hidden && e.key === 'Enter' && !e.shiftKey && e.target.matches && e.target.matches('[data-quick-name]')) {
      e.preventDefault(); e.target.form.requestSubmit();
    }
  }, true);
  // popover label buttons re-render the popover; keep the refreshed tile in the DOM
  document.addEventListener('htmx:afterSwap', function (e) { if (e.target && e.target.closest && e.target.closest('#boards-pop')) B.announce('Labels updated'); });

  // ---- inline list rename ----
  B.renameList = function (col) {
    if (!col || col.querySelector('.boards-col-title-input')) return;
    var h = col.querySelector('.boards-col-title'); if (!h || !h.dataset.rename) return;
    var id = h.dataset.rename, old = h.textContent;
    var input = document.createElement('input'); input.className = 'boards-col-title-input'; input.value = old; input.maxLength = 128; input.setAttribute('aria-label', 'List name'); input.setAttribute('data-busy', '');
    h.style.display = 'none'; h.after(input); input.focus(); input.select();
    var done = false;
    function finish(save) {
      if (done) return; done = true;
      var v = input.value.trim();
      input.remove(); h.style.display = '';
      if (!save || !v || v === old) return;
      h.textContent = v;
      B.post('/ui/lists/' + id, { name: v }, 'PATCH').then(function (r) {
        if (!r.ok) { h.textContent = old; B.toast(r.error || 'Could not rename the list', { error: true }); } else B.announce('List renamed to ' + v);
      });
      h.focus && h.focus();
    }
    input.addEventListener('keydown', function (e) {
      if (e.key === 'Enter') { e.preventDefault(); finish(true); h.focus(); }
      else if (e.key === 'Escape') { e.preventDefault(); e.stopPropagation(); finish(false); h.focus(); }
    });
    input.addEventListener('blur', function () { finish(true); });
  };
  document.addEventListener('keydown', function (e) {
    var h = e.target.closest && e.target.closest('[data-rename]');
    if (h && (e.key === 'Enter' || e.key === 'F2')) { e.preventDefault(); B.renameList(h.closest('.boards-col')); return; }
    // list-view rows carry tabindex="0" and hx-get (click): allow Enter/Space to open the card sheet
    if ((e.key === 'Enter' || e.key === ' ') && e.target && e.target.matches && e.target.matches('.boards-table tbody tr[data-id][hx-get]')) {
      e.preventDefault(); B.openCard(e.target.dataset.id);
    }
  });

  // ---- help overlay ----
  function outsideBox(el, e) {
    var r = el.getBoundingClientRect();
    return e.clientX < r.left || e.clientX > r.right || e.clientY < r.top || e.clientY > r.bottom;
  }
  B.showHelp = function (on) {
    var h = document.getElementById('boards-help'); if (!h) return;
    var want = on === undefined ? !h.open : !!on;
    if (want && !h.open) { if (h.showModal) h.showModal(); else h.setAttribute('open', ''); }
    else if (!want && h.open) { if (h.close) h.close(); else h.removeAttribute('open'); }
  };
  var helpBgDown = false;
  document.addEventListener('pointerdown', function (e) {
    var h = document.getElementById('boards-help');
    helpBgDown = !!(h && h.open && e.target === h && outsideBox(h, e));
  });
  document.addEventListener('click', function (e) {
    var h = document.getElementById('boards-help');
    var ok = helpBgDown; helpBgDown = false;
    if (ok && h && h.open && e.target === h && outsideBox(h, e)) {
      if (h.close) h.close(); else h.removeAttribute('open');
    }
  });

  // ---- keyboard navigation + shortcuts ----
  function tilesOf(col) { return [].slice.call(col.querySelectorAll('.boards-tile:not(.is-pending) .boards-tile-link')); }
  function focusTileLink(a) { if (a) { a.focus(); a.closest('.boards-tile').scrollIntoView({ block: 'nearest', inline: 'nearest' }); } }
  function moveFocus(dir, horizontal) {
    var cols = [].slice.call(document.querySelectorAll('.boards-col:not(.is-collapsed)'));
    var cur = tileFocused() || hovered, col = cur ? cur.closest('.boards-col') : null;
    if (!cur || !col) { for (var i = 0; i < cols.length; i++) { var f = tilesOf(cols[i])[0]; if (f) { focusTileLink(f); return; } } return; }
    var links = tilesOf(col), idx = links.indexOf(cur.querySelector('.boards-tile-link'));
    if (!horizontal) { focusTileLink(links[Math.max(0, Math.min(links.length - 1, idx + dir))]); return; }
    var ci = cols.indexOf(col);
    for (var j = ci + dir; j >= 0 && j < cols.length; j += dir) {
      var l2 = tilesOf(cols[j]); if (l2.length) { focusTileLink(l2[Math.min(idx < 0 ? 0 : idx, l2.length - 1)]); return; }
    }
  }
  function popOpen() { var p = document.getElementById('boards-pop'); return !!(p && !p.hidden); }
  document.addEventListener('keydown', function (e) {
    if (e.defaultPrevented || e.ctrlKey || e.metaKey || e.altKey || e.isComposing) return;
    if (W.typing(e.target)) return;
    var key = e.key;
    if (popOpen() && e.target.closest && e.target.closest('#boards-pop')) return;   // a picker / quick edit owns its keys
    if (W.confirmOpen()) return;                                                    // a confirm owns the keyboard
    if (key === '?') { e.preventDefault(); B.showHelp(); return; }
    if (modalOpen() || helpOpen()) return;
    if (B.grab && B.grab.active) return;                       // the grab mode owns the arrows/space
    var col;
    switch (key) {
      case 'c': case 'C':
        col = currentCol(); if (col && B.canEdit() && B.openComposer(col, { top: key === 'C' })) e.preventDefault(); break;
      case 'n': case 'N':
        if (B.canEdit() && B.openListComposer()) e.preventDefault(); break;
      case '1': case '2': case '3': case '4': case '5':
        // views: Board, List, Grid, Calendar, Map (targets come from the data-view links, which carry the filter query)
        var v = document.querySelector('a[data-view="' + ['kanban', 'list', 'grid', 'calendar', 'map'][+key - 1] + '"]');
        if (v) { e.preventDefault(); location.href = v.href; } break;
      case '/':
        var f = document.querySelector('[data-filter-input]'); if (f) { e.preventDefault(); f.focus(); f.select(); } break;
      case 'e':
        var t = tileFocused() || hovered; if (t && !t.classList.contains('boards-draft') && (B.canEdit() || t.querySelector('[data-quick]'))) { e.preventDefault(); B.openQuick(t); } break;   // a worker's own cards carry the button
      case 'j': e.preventDefault(); moveFocus(1); break;
      case 'k': e.preventDefault(); moveFocus(-1); break;
      case 'l': e.preventDefault(); moveFocus(1, true); break;
      case 'h': e.preventDefault(); moveFocus(-1, true); break;
      case 'Escape':
        if (document.activeElement && document.activeElement.closest && document.activeElement.closest('.boards-tile')) document.activeElement.blur();
        break;
    }
  });
})();
