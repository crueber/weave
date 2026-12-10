// Card UI glue: the card sheet (popovers, collapsible sections, tabs, shortcuts, add-flows, attachments by
// drop/paste), markdown toolbar, modal close after delete, calendar drag-to-reschedule.
(function () {
  if (window.__cardsUI) return;
  window.__cardsUI = true;
  var W = window.Weave;

  function root() { return document.getElementById('card-modal'); }
  function modal() { return document.getElementById('modal'); }
  function cardInModal() { var c = root(); return c ? c.dataset.card : ''; }
  // the board the sheet shows the card on (a card may be on several boards; the server resolved it: #card-modal data-board)
  function ctxBoard() { var c = root(); return c ? (c.dataset.board || '') : ''; }
  // the sheet's address: /cards/{id}, plus ?board= when the card is on several boards the caller can see
  function sheetURL() { var c = root(); if (!c) return ''; return '/cards/' + c.dataset.card + (c.dataset.multi && c.dataset.board ? '?board=' + encodeURIComponent(c.dataset.board) : ''); }
  var calPageURL = '';   // the page under the sheet (the sheet pushes /cards/{id})
  function syncCalPageURL() {
    if (location.pathname.indexOf('/cards/') !== 0) {
      calPageURL = location.pathname + location.search;
    }
  }
  syncCalPageURL();
  function tileOf(id) { return document.getElementById('tile-' + id); }
  function sheetActive() { var cm = root(); if (!cm) return false; var d = cm.closest('dialog'); return !d || d.open; }
  function toast(msg, err) { W.toast(msg, { error: !!err }); }

  // ---- markdown-lite toolbar: data-md="pre|post" wraps the selection, data-md-line prefixes lines ----
  document.addEventListener('click', function (e) {
    var b = e.target.closest && e.target.closest('[data-md],[data-md-line]');
    if (!b) return;
    var ta = b.closest('form').querySelector('textarea');
    if (!ta) return;
    var s = ta.selectionStart, en = ta.selectionEnd, v = ta.value, sel = v.slice(s, en);
    if (b.dataset.md) {
      var parts = b.dataset.md.split('|');
      ta.value = v.slice(0, s) + parts[0] + sel + parts[1] + v.slice(en);
      ta.selectionStart = s + parts[0].length; ta.selectionEnd = s + parts[0].length + sel.length;
    } else {
      var pre = b.dataset.mdLine, ls = v.lastIndexOf('\n', s - 1) + 1;
      var block = v.slice(ls, en || s).split('\n').map(function (l) { return pre + l; }).join('\n');
      ta.value = v.slice(0, ls) + block + v.slice(en || s);
    }
    ta.focus();
    ta.dispatchEvent(new Event('input', { bubbles: true }));
  });

  // ---- after deleting a card: close the dialog, or leave the full-page view ----
  document.body.addEventListener('cardsClosed', function (e) {
    var m = modal();
    if (m && m.open) { m.close(); document.body.dispatchEvent(new CustomEvent('cardsRefresh')); return; }
    var board = e.detail && e.detail.boardId;
    if (board) location.href = '/boards/' + board;
  });
  document.body.addEventListener('cardCreated', function () { document.body.dispatchEvent(new CustomEvent('cardsRefresh')); });
  document.body.addEventListener('cardsRefresh', function () {
    if (document.getElementById('cards-cal')) scheduleCalRefresh(60, false);
  });

  // ---- calendar: coalesced refresh, live SSE updates, drag-to-schedule/unschedule ----
  var dragged = null;
  var draggedFromUnsched = false;
  var calRefreshTimer = null;
  var calRefreshAt = 0;
  var calPendingBg = true;
  var calInFlight = false;
  var calNeedFollowUp = false;
  var calFollowUpBg = true;
  var calDeferred = false;
  var calDeferredBg = true;
  var calBoardHooked = false;
  var calProjHooked = false;

  function calBusy() {
    if (dragged != null) return true;
    var cal = document.getElementById('cards-cal');
    var ae = document.activeElement;
    if (cal && ae && cal.contains(ae) && /^(INPUT|SELECT|TEXTAREA)$/.test(ae.tagName)) return true;
    return false;
  }

  function runCalRefresh() {
    calRefreshTimer = null;
    calRefreshAt = 0;
    var bg = calPendingBg;
    calPendingBg = true;
    if (!document.getElementById('cards-cal') || !window.htmx) {
      calDeferred = false;
      calDeferredBg = true;
      return;
    }
    if (calInFlight) {
      calNeedFollowUp = true;
      if (!bg) calFollowUpBg = false;
      return;
    }
    if (calBusy()) {
      calDeferred = true;
      if (!bg) calDeferredBg = false;
      return;
    }
    calDeferred = false;
    calDeferredBg = true;
    syncCalPageURL();
    if (!calPageURL) return;
    calInFlight = true;
    calNeedFollowUp = false;
    calFollowUpBg = true;
    var finish = function () {
      calInFlight = false;
      if (calNeedFollowUp) {
        var fbg = calFollowUpBg;
        calNeedFollowUp = false;
        calFollowUpBg = true;
        scheduleCalRefresh(60, fbg);
      }
    };
    try {
      var req = htmx.ajax('GET', calPageURL, {
        target: '#cards-cal',
        select: '#cards-cal',
        swap: 'outerHTML',
        headers: bg ? { 'X-Weave-Background': '1' } : {}
      });
      if (req && typeof req.then === 'function') req.then(finish, finish);
      else setTimeout(finish, 0);
    } catch (err) {
      calInFlight = false;
    }
  }

  function scheduleCalRefresh(delayMs, isBackground) {
    if (!document.getElementById('cards-cal') || !window.htmx) return;
    syncCalPageURL();
    if (!calPageURL) return;
    var bg = !!isBackground;
    if (calInFlight) {
      calNeedFollowUp = true;
      if (!bg) calFollowUpBg = false;
      return;
    }
    var ms = typeof delayMs === 'number' && delayMs >= 0 ? delayMs : 60;
    var targetAt = Date.now() + ms;
    if (!bg) calPendingBg = false;
    if (calRefreshTimer) {
      // Do not let a slower background burst delay an already-queued foreground redraw.
      if (!calPendingBg && bg && calRefreshAt && targetAt > calRefreshAt) return;
      clearTimeout(calRefreshTimer);
    }
    calRefreshAt = targetAt;
    calRefreshTimer = setTimeout(runCalRefresh, ms);
  }

  function resumeCalRefresh() {
    if (!calDeferred || calBusy()) return;
    var bg = calDeferredBg;
    calDeferred = false;
    calDeferredBg = true;
    scheduleCalRefresh(60, bg);
  }

  function onCalLiveEvent() {
    if (!document.getElementById('cards-cal')) return;
    scheduleCalRefresh(180, true);
  }

  function bindCalLive() {
    var cal = document.getElementById('cards-cal');
    var live = window.WeaveLive;
    if (!cal || !live) return;
    if (cal.dataset.board) {
      live.setRooms('calendar', ['board:' + cal.dataset.board]);
      if (!calBoardHooked) {
        calBoardHooked = true;
        ['card.created', 'card.updated', 'card.moved', 'card.deleted', 'card.archived', 'card.restored',
          'card.placed', 'card.unplaced', 'card.placement.changed', 'list.updated', 'message', 'reconnect'].forEach(function (evName) {
          live.on(evName, onCalLiveEvent);
        });
      }
    } else if (cal.dataset.project && !cal.dataset.public) {
      live.setProject(cal.dataset.project);
      if (!calProjHooked) {
        calProjHooked = true;
        ['project.activity', 'reconnect'].forEach(function (evName) {
          live.on(evName, onCalLiveEvent);
        });
      }
    }
  }
  bindCalLive();
  document.addEventListener('DOMContentLoaded', bindCalLive);

  document.addEventListener('focusout', function () {
    if (calDeferred) setTimeout(resumeCalRefresh, 0);
  });

  document.body.addEventListener('htmx:afterRequest', function (e) {
    var d = e.detail;
    if (!d || !d.successful || !document.getElementById('cards-cal')) return;
    var rc = d.requestConfig;
    var verb = rc && rc.verb ? String(rc.verb).toLowerCase() : '';
    if (!verb || verb === 'get') return;
    var elt = d.elt;
    if (elt && elt.closest && elt.closest('#card-modal')) {
      scheduleCalRefresh(60, false);
    }
  });
  document.body.addEventListener('htmx:afterSwap', function (e) {
    var t = e.detail && e.detail.target;
    if (t && (t.id === 'cards-cal' || (t.querySelector && t.querySelector('#cards-cal')))) syncCalPageURL();
  });
  document.body.addEventListener('htmx:afterSettle', function (e) {
    var t = e.detail && e.detail.target;
    var et = e.target;
    if ((t && (t.id === 'cards-cal' || (t.querySelector && t.querySelector('#cards-cal')))) ||
        (et && (et.id === 'cards-cal' || (et.querySelector && et.querySelector('#cards-cal'))))) {
      syncCalPageURL();
      bindCalLive();
    }
  });
  document.body.addEventListener('htmx:pushedIntoHistory', syncCalPageURL);
  document.body.addEventListener('htmx:replacedInHistory', syncCalPageURL);

  function calDropTarget(el) {
    if (!dragged || !el || !el.closest) return null;
    var cell = el.closest('.cards-cal-cell');
    if (cell) return cell;
    if (!draggedFromUnsched) return el.closest('.cards-cal-unsched[data-unsched="1"]');
    return null;
  }
  document.addEventListener('dragstart', function (e) {
    var chip = e.target.closest && e.target.closest('.cards-cal-chip[data-card][draggable="true"]');
    if (chip) {
      dragged = chip.dataset.card;
      draggedFromUnsched = !!chip.closest('.cards-cal-unsched');
      if (e.dataTransfer) {
        e.dataTransfer.setData('text/plain', dragged);
        e.dataTransfer.effectAllowed = 'move';
      }
    }
  });
  document.addEventListener('dragover', function (e) {
    var target = calDropTarget(e.target);
    if (target) { e.preventDefault(); target.classList.add('cards-cal-over'); }
  });
  document.addEventListener('dragleave', function (e) {
    var target = e.target.closest && e.target.closest('.cards-cal-cell, .cards-cal-unsched[data-unsched="1"]');
    if (target && (!e.relatedTarget || !target.contains(e.relatedTarget))) {
      target.classList.remove('cards-cal-over');
    }
  });
  document.addEventListener('drop', function (e) {
    var target = calDropTarget(e.target);
    if (!target) return;
    e.preventDefault();
    var id = dragged;
    dragged = null;
    draggedFromUnsched = false;
    target.classList.remove('cards-cal-over');
    var dueDate = target.classList.contains('cards-cal-cell') ? (target.dataset.date || '') : '';
    W.post('/ui/cards/' + id + '/due', { dueDate: dueDate, _part: 'none' })
      .then(function (r) {
        if (!r || !r.ok) {
          toast('Could not update due date', true);
          return;
        }
        scheduleCalRefresh(0, false);
      });
  });
  document.addEventListener('dragend', function () {
    dragged = null;
    draggedFromUnsched = false;
    resumeCalRefresh();
  });

  // =====================================================================================
  // The card sheet
  // =====================================================================================
  var st = { pushed: false, id: '', fromPop: false, reopen: null, stash: null, stashCard: '', stashBoard: '', moved: false, focusTask: '', escAt: 0, drafts: {} };

  function siblings() {
    var t = tileOf(st.id); if (!t) return null;
    var box = t.closest('.boards-cards, .boards-grid'); if (!box) return null;
    var list = [].slice.call(box.querySelectorAll('.boards-tile:not(.is-pending)'));
    return { list: list, i: list.indexOf(t) };
  }
  function updateNav() {
    var s = siblings(), p = document.querySelector('[data-card-nav=prev]'), n = document.querySelector('[data-card-nav=next]');
    if (p) p.disabled = !s || s.i <= 0;
    if (n) n.disabled = !s || s.i < 0 || s.i >= s.list.length - 1;
  }
  function go(dir) { var s = siblings(); if (!s) return; var t = s.list[s.i + dir]; if (t) CardSheet.open(t.dataset.id, { replace: true }); }
  function flashSaved(msg) { var el = document.getElementById('cards-saved'); if (!el) return; el.textContent = ''; setTimeout(function () { el.textContent = msg || 'Saved'; }, 20); }

  var CardSheet = window.CardSheet = {
    // o.board: the board to show the card on (default: the board page under the sheet); the server falls back to the
    // card's default board when the card is not on it or the caller cannot see it
    open: function (id, o) {
      syncCalPageURL();
      o = o || {};
      st.moved = false;
      var board = o.board || (window.Boards && Boards.boardId && Boards.boardId()) || '';
      var q = board ? '?board=' + encodeURIComponent(board) : '';
      if (!window.htmx) { location.href = '/cards/' + id + q; return; }
      st.fromPop = !!o.fromPop; st.nav = !!o.replace;
      htmx.ajax('GET', '/ui/cards/' + id + q, { target: '#modal', swap: 'innerHTML' });
    },
    close: function () { var m = modal(); if (m && m.open) m.close(); }
  };

  document.body.addEventListener('htmx:afterSwap', function (e) {
    var m = modal(); if (!m || e.detail.target !== m) return;
    var id = cardInModal(); if (!id) return;
    if (!m.open) m.showModal();
    m.setAttribute('tabindex', '-1');
    var url = sheetURL(), board = ctxBoard();
    if (st.fromPop) { st.pushed = true; }
    else if (location.pathname + location.search !== url) {
      // one history entry per sheet session: further swaps (next/prev, duplicate, publish, another board...) replace it
      if (st.pushed) history.replaceState({ card: id, board: board }, '', url);
      else { syncCalPageURL(); history.pushState({ card: id, board: board }, '', url); st.pushed = true; }
    }
    st.fromPop = false; st.nav = false; st.id = id;
    if (!m.contains(document.activeElement) || document.activeElement === m) m.focus({ preventScroll: true });
    updateNav();
  });
  // closing (Esc, X, backdrop): restore URL, refresh that tile (or whole board if moved), put focus back on it
  function onClose() {
    var m = modal();
    var id = st.id, moved = st.moved;
    st.id = ''; st.moved = false;
    if (st.pushed) { st.pushed = false; history.back(); }
    m.innerHTML = '';
    // calendar: redraw the month (the card may have been closed, re-opened, renamed or rescheduled in the sheet)
    if (id && document.getElementById('cards-cal')) scheduleCalRefresh(0, false);
    var B = window.Boards;
    if (!B || !id) return;
    var focusTile = function () {
      var cur = tileOf(id);
      var l = cur && cur.querySelector('.boards-tile-link');
      if (l) l.focus({ preventScroll: true });
    };
    var t = tileOf(id);
    if (moved && B.refresh) {
      var p = B.refresh(true);
      if (p && typeof p.then === 'function') p.then(focusTile);
      else focusTile();
      return;
    }
    if (!t || t.classList.contains('boards-draft')) { B.refresh && B.refresh(true); return; }   // an Inbox draft may have been published
    B.refreshTile(id, true);
  }
  // capture on document: pages that load this script before the layout's <dialog id=modal> (calendar) get it too
  document.addEventListener('close', function (e) { if (e.target === modal()) onClose(); }, true);
  window.addEventListener('popstate', function (e) {
    syncCalPageURL();
    var m = modal();
    if (m && m.open) { st.pushed = false; if (window.ListSheet) ListSheet.popped(); m.close(); }
    else if (e.state && e.state.card && window.Boards) CardSheet.open(e.state.card, { fromPop: true, board: e.state.board });
    else if (e.state && e.state.list && window.ListSheet) ListSheet.open(e.state.list, { fromPop: true });
  });

  // ---- the board switcher (a card on several boards): show the card on another board in place, keeping the sheet ----
  // (a plain link on the full /cards/{id} page, where there is no dialog: it navigates)
  document.addEventListener('click', function (e) {
    var a = e.target.closest && e.target.closest('#card-modal a[data-card-ctx]'); if (!a) return;
    var m = modal(); if (!m || !m.open || !window.htmx || e.button !== 0 || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
    e.preventDefault();
    CardSheet.open(cardInModal(), { board: a.dataset.cardCtx, replace: true });
  });

  // ---- popovers: <details class="cards-pop" data-pop> (rail, list switcher, menu) and <details class="x-pop"> (fragments) ----
  var xSheetMQ = window.matchMedia && window.matchMedia('(max-width:760px)');
  function clearXPop(d) {
    var pop = d && d.querySelector('.x-popbody');
    if (pop) pop.style.cssText = '';
  }
  function placeXPop(d) {
    var pop = d && d.querySelector('.x-popbody');
    var sum = d && d.querySelector('summary');
    if (!pop || !sum) return;
    if (!d.open || (xSheetMQ && xSheetMQ.matches)) { clearXPop(d); return; }
    if (window.Weave && window.Weave.place) window.Weave.place(pop, sum, { align: 'right', sheet: false, cap: 352 });
  }
  function openPops() { var cm = root(); return cm ? [].slice.call(cm.querySelectorAll('details.cards-pop[open], details.x-pop[open]')) : []; }
  function closePops(except) {
    openPops().forEach(function (d) {
      if (d !== except && !d.contains(except)) {
        d.removeAttribute('open');
        if (d.classList.contains('x-pop')) clearXPop(d);
      }
    });
  }
  function focusIn(d) {
    var f = d.querySelector('.cm-filter, input:not([type=hidden]):not([type=checkbox]), select, textarea, button:not([disabled]), a[href]');
    if (f) f.focus({ preventScroll: true });
  }
  function popByName(name) { var cm = root(); return cm ? cm.querySelector('details.cards-pop[data-pop="' + name + '"]') : null; }
  function openPop(name) {
    var d = popByName(name); if (!d) return false;
    closePops(d); d.open = true;
    if (d.scrollIntoView) {
      if (window.matchMedia && matchMedia('(max-width:760px)').matches) d.scrollIntoView({ block: 'nearest', inline: 'center' });
      else d.scrollIntoView({ block: 'nearest' });
    }
    focusIn(d);
    return true;
  }
  function togglePop(name) { var d = popByName(name); if (!d) return; if (d.open) { d.open = false; d.querySelector('summary').focus(); } else openPop(name); }
  // exclusive popovers + focus the first control when one opens ('toggle' does not bubble: capture)
  document.addEventListener('toggle', function (e) {
    var d = e.target; if (!d || d.tagName !== 'DETAILS') return;
    if (!d.open) { if (d.classList.contains('x-pop')) clearXPop(d); return; }
    if (!(d.classList.contains('cards-pop') || d.classList.contains('x-pop')) || !d.closest('#card-modal')) return;
    closePops(d);
    if (d.classList.contains('x-pop')) placeXPop(d);
    if (!d.contains(document.activeElement) || document.activeElement === d.querySelector('summary')) focusIn(d);
  }, true);

  var xRefitRAF = 0;
  function refitXPops() {
    xRefitRAF = 0;
    var cm = root(); if (!cm || !sheetActive()) return;
    var open = cm.querySelectorAll('details.x-pop[open]');
    if (!open.length) return;
    var dlg = cm.closest('dialog');
    var dlgRect = dlg && dlg.open ? dlg.getBoundingClientRect() : null;
    for (var i = 0; i < open.length; i++) {
      var d = open[i];
      if (xSheetMQ && xSheetMQ.matches) { clearXPop(d); continue; }
      var sum = d.querySelector('summary');
      if (!sum) continue;
      var r = sum.getBoundingClientRect();
      var offViewport = r.bottom < 0 || r.top > window.innerHeight;
      var offDialog = dlgRect && (r.bottom < dlgRect.top || r.top > dlgRect.bottom || r.right < dlgRect.left || r.left > dlgRect.right);
      if (offViewport || offDialog) { d.removeAttribute('open'); clearXPop(d); }
      else placeXPop(d);
    }
  }
  function scheduleXPopRefit() {
    if (xRefitRAF) return;
    var cm = root(); if (!cm || !cm.querySelector('details.x-pop[open]')) return;
    xRefitRAF = requestAnimationFrame(refitXPops);
  }
  window.addEventListener('resize', scheduleXPopRefit);
  document.addEventListener('scroll', function (e) {
    if (e.target && e.target.closest && e.target.closest('.x-popbody')) return;
    scheduleXPopRefit();
  }, true);

  document.addEventListener('click', function (e) {
    var cm = root();
    if (!cm || !sheetActive() || !cm.contains(e.target) && !e.target.closest('[data-card-nav]')) return;
    var t = e.target;
    var nav = t.closest('[data-card-nav]');
    if (nav && !nav.disabled) { go(nav.dataset.cardNav === 'next' ? 1 : -1); return; }
    var op = t.closest('[data-open-pop]');
    if (op) { closePops(); openPop(op.dataset.openPop); return; }
    if (t.closest('[data-open-help]')) { closePops(); showHelp(true); return; }
    var sc = t.closest('[data-qa-scroll]');
    if (sc) { closePops(); focusSection(sc.dataset.qaScroll); return; }
    var tg = t.closest('[data-sec-toggle]');
    if (tg) { toggleSection(tg.closest('.cm-sec')); return; }
    var tab = t.closest('[data-tab]');
    if (tab) { selectTab(tab.dataset.tab, true); return; }
    var dp = t.closest('[data-due-preset]');
    if (dp) { dueFromPreset(dp); return; }
    var sp = t.closest('[data-start-preset]');
    if (sp) { startFromPreset(sp); return; }
    // menu items close the menu (the sheet re-renders when the action needs it to)
    var mi = t.closest('.cm-menu-panel .cm-mi');
    if (mi) { var mn = mi.closest('details'); setTimeout(function () { if (mn) mn.removeAttribute('open'); }, 0); return; }
    if (!t.closest('details.cards-pop, details.x-pop, #cm-help')) { closePops(); showHelp(false); }
  });
  // popovers stay open across the re-render that follows each multi-select action (members, labels, multi lg-*),
  // and when deselecting in a single-select group popover (so all group options immediately re-open for choosing another)
  var KEEP = { members: 1, labels: 1 };
  document.body.addEventListener('htmx:beforeSwap', function (e) {
    var t = e.detail.target;
    if (!t) return;
    if (t.id === 'card-desc' && e.detail.serverResponse) {
      var tmp = document.createElement('template');
      tmp.innerHTML = e.detail.serverResponse.trim();
      var fresh = tmp.content.querySelector('#card-desc');
      if (fresh && fresh.hasAttribute('hx-get') === t.hasAttribute('hx-get') && fresh.innerHTML.trim() === t.innerHTML.trim()) {
        e.detail.shouldSwap = false; return;
      }
      if (e.detail.elt === t && t.hasAttribute('hx-get')) {
        var sel = window.getSelection && window.getSelection();
        if (sel && !sel.isCollapsed && sel.rangeCount && (t.contains(sel.anchorNode) || t.contains(sel.focusNode))) {
          e.detail.shouldSwap = false; return;
        }
      }
      return;
    }
    if (t.id !== 'card-modal') return;
    var o = t.querySelector('details.cards-pop[open]');
    var idx = -1;
    var popName = o && o.dataset.pop;
    var isSingleGroup = o && o.dataset.single === '1';
    var reqElt = (e.detail.requestConfig && e.detail.requestConfig.elt) || e.detail.elt;
    var wasDeselect = !!(st.wasDeselect || (reqElt && reqElt.getAttribute && reqElt.getAttribute('aria-pressed') === 'true'));
    st.wasDeselect = false;
    var keepPop = !!(popName && (KEEP[popName] || (popName.indexOf('lg-') === 0 && (!isSingleGroup || wasDeselect))));
    if (keepPop) {
      var opts = [].slice.call(o.querySelectorAll('.cm-opt, .cm-labopt'));
      idx = opts.indexOf(document.activeElement);
      st.reopen = { name: popName, idx: idx, filter: (o.querySelector('.cm-filter') || {}).value || '' };
    } else st.reopen = null;
    // keep the (already loaded) sections visible during the re-render so nothing flashes to a skeleton
    st.stash = { scroll: modal() && modal().open ? modal().scrollTop : window.scrollY, html: {} };
    st.stashCard = t.dataset.card;
    st.stashBoard = t.dataset.board || '';
    t.querySelectorAll('[hx-get]').forEach(function (el) {
      if (el.querySelector('.cards-skel') || !el.children.length) return;
      st.stash.html[el.getAttribute('hx-get')] = el.innerHTML;
    });
  });
  document.body.addEventListener('htmx:afterSwap', function (e) {
    var t = e.detail.target; if (!t || t.id !== 'card-modal') return;
    var cm = root(); if (!cm || !st.stash || cm.dataset.card !== st.stashCard) { st.stash = null; return; }
    if ((cm.dataset.board || '') !== st.stashBoard) {
      Object.keys(st.stash.html).forEach(function (k) {
        if (/\/(fields|activity|links)$/.test(k)) delete st.stash.html[k];
      });
      var url = sheetURL(), board = ctxBoard();
      if (url && location.pathname + location.search !== url) {
        history.replaceState(st.pushed ? { card: cm.dataset.card, board: board } : history.state, '', url);
      }
    }
    cm.querySelectorAll('[hx-get]').forEach(function (el) {
      var h = st.stash.html[el.getAttribute('hx-get')];
      if (h && (el.querySelector('.cards-skel') || !el.children.length)) {
        if (el.getAttribute('hx-trigger') === 'load') {
          el.removeAttribute('hx-trigger');
          el.dataset.skipLoad = '1';
          setTimeout(function () { delete el.dataset.skipLoad; }, 50);
        }
        if (el.id === 'cm-panel-activity') el.dataset.loaded = '1';
        el.innerHTML = h;
        if (window.htmx) htmx.process(el);
      }
    });
    var m = modal(); if (m && m.open) m.scrollTop = st.stash.scroll;
    st.stash = null;
    if (st.reopen) {
      var d = popByName(st.reopen.name);
      if (d) {
        d.open = true;
        var f = d.querySelector('.cm-filter');
        if (f && st.reopen.filter) { f.value = st.reopen.filter; filterOpts(f); }
        var opts = [].slice.call(d.querySelectorAll('.cm-opt, .cm-labopt')).filter(function (o) { return !o.closest('[hidden]'); });
        var target = opts[st.reopen.idx];
        if (target) target.focus({ preventScroll: true });
      }
      st.reopen = null;
    }
    flashSaved('Saved');
    updateNav();
  });

  // ---- popover helpers: list filter, keyboard nav, due presets ----
  function filterOpts(input) {
    var body = input.closest('.cards-popbody'); if (!body) return;
    var q = input.value.trim().toLowerCase();
    body.querySelectorAll('[data-filter-text]').forEach(function (r) {
      r.hidden = !!q && r.dataset.filterText.toLowerCase().indexOf(q) < 0;
    });
    var ob = body.querySelector('.cm-other-boards');
    if (ob) ob.open = !!q;
    body.querySelectorAll('.cm-pop-group').forEach(function (g) {
      g.hidden = !!q && !g.querySelector('[data-filter-text]:not([hidden])');
    });
  }
  document.addEventListener('input', function (e) { if (e.target.matches && e.target.matches('[data-filter]')) filterOpts(e.target); });
  document.addEventListener('keydown', function (e) {
    var pop = e.target && e.target.closest && e.target.closest('details.cards-pop[data-pop="list"][open]');
    if (!pop) return;
    var opts = [].slice.call(pop.querySelectorAll('.cm-opt')).filter(function (o) {
      return !o.closest('[hidden], details:not([open])');
    });
    if (e.key === 'Enter' && e.target.matches && e.target.matches('.cm-filter')) {
      if (opts.length) { e.preventDefault(); opts[0].click(); }
      return;
    }
    if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp' && e.key !== 'Home' && e.key !== 'End') return;
    if (e.target.matches && e.target.matches('.cm-filter') && (e.key === 'Home' || e.key === 'End')) return;
    if (!opts.length) return;
    e.preventDefault();
    var idx = opts.indexOf(document.activeElement), next = 0;
    if (e.key === 'ArrowDown') next = idx < 0 ? 0 : (idx + 1) % opts.length;
    else if (e.key === 'ArrowUp') next = idx <= 0 ? opts.length - 1 : idx - 1;
    else if (e.key === 'Home') next = 0;
    else if (e.key === 'End') next = opts.length - 1;
    opts[next].focus({ preventScroll: true });
    if (opts[next].scrollIntoView) opts[next].scrollIntoView({ block: 'nearest' });
  });
  function dueFromPreset(btn) {
    var form = btn.closest('form'), inp = form.querySelector('input[type=datetime-local]');
    var d = new Date(); d.setDate(d.getDate() + parseInt(btn.dataset.duePreset, 10));
    var cur = inp.value && inp.value.indexOf('T') > 0 ? inp.value.split('T')[1] : '17:00';
    var p = function (n) { return String(n).padStart(2, '0'); };
    inp.value = d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + 'T' + cur;
    form.requestSubmit();
  }
  function startFromPreset(btn) {
    var form = btn.closest('form'), inp = form.querySelector('input[type=date]');
    var d = new Date(); d.setDate(d.getDate() + parseInt(btn.dataset.startPreset, 10));
    var p = function (n) { return String(n).padStart(2, '0'); };
    inp.value = d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate());
    form.requestSubmit();
  }

  // ---- collapsible sections (state remembered per section name) ----
  function secKey(n) { return 'weave.card.sec.' + n; }
  function applySecState() {
    var cm = root(); if (!cm) return;
    cm.querySelectorAll('.cm-sec[data-section]').forEach(function (s) {
      var c = W.ls.get(secKey(s.dataset.section)) === '1';
      s.classList.toggle('is-collapsed', c);
      s.querySelectorAll('[data-sec-toggle]').forEach(function (b) {
        b.setAttribute('aria-expanded', c ? 'false' : 'true');
        if (b.classList.contains('cm-secbtn')) b.setAttribute('aria-label', (c ? 'Expand' : 'Collapse') + ' discussion');
      });
    });
  }
  function toggleSection(s) {
    if (!s) return;
    var c = !s.classList.contains('is-collapsed');
    W.ls.set(secKey(s.dataset.section), c ? '1' : '0');
    applySecState();
  }
  function expandSection(name) {
    var s = root() && root().querySelector('.cm-sec[data-section="' + name + '"]');
    if (s && s.classList.contains('is-collapsed')) { W.ls.set(secKey(name), '0'); applySecState(); }
    return s;
  }
  function focusSection(name) {
    var tab = name === 'comments' || name === 'activity';
    var s = expandSection(tab ? 'discussion' : name);
    if (name === 'tasks') { if (focusTaskInput()) return; }
    if (name === 'attachments') { var fi = root().querySelector('[data-attach-input]'); if (fi) { s && s.scrollIntoView({ block: 'center', behavior: 'smooth' }); return; } }
    if (s) s.scrollIntoView({ block: 'center', behavior: 'smooth' });
  }

  // ---- discussion tabs (Activity is lazy-loaded on first activation) ----
  function loadActivity(force) {
    var act = document.getElementById('cm-panel-activity');
    if (!act || !window.htmx) return;
    if (!force && act.dataset.loaded) return;
    var url = act.getAttribute('hx-get'); if (!url) return;
    act.dataset.loaded = '1';
    htmx.ajax('GET', url, { source: root(), target: act, swap: 'innerHTML', values: ctxBoard() ? { board: ctxBoard() } : {} });
  }
  function selectTab(name, remember) {
    var cm = root(); if (!cm) return;
    cm.querySelectorAll('[data-tab]').forEach(function (b) {
      var on = b.dataset.tab === name;
      b.setAttribute('aria-selected', on ? 'true' : 'false'); b.tabIndex = on ? 0 : -1;
      var p = document.getElementById('cm-panel-' + b.dataset.tab); if (p) p.hidden = !on;
    });
    if (name === 'activity') loadActivity(false);
    if (remember) W.ls.set('weave.card.tab', name);
  }
  document.addEventListener('keydown', function (e) {
    var tab = e.target.closest && e.target.closest('[data-tab]'); if (!tab) return;
    if (e.key !== 'ArrowRight' && e.key !== 'ArrowLeft') return;
    var all = [].slice.call(tab.parentNode.querySelectorAll('[data-tab]'));
    var next = all[(all.indexOf(tab) + (e.key === 'ArrowRight' ? 1 : all.length - 1)) % all.length];
    e.preventDefault(); selectTab(next.dataset.tab, true); next.focus();
  });
  function updateCounts() {
    var c = document.querySelector('#x-comments[data-count]'), t = document.querySelector('[data-count-for="comments"]');
    if (c && t) t.textContent = c.dataset.count;
  }

  // everything that must be re-applied whenever (part of) the sheet is (re)loaded
  function onSheetLoad() {
    var cm = root(); if (!cm) return;
    applySecState();
    var tab = W.ls.get('weave.card.tab'); if (tab === 'activity') selectTab('activity');
    updateCounts();
    var cb = cm.querySelector('[data-enter-send]'); if (cb) cb.checked = W.ls.get('weave.card.enterSend') === '1';
    var ta = cm.querySelector('[data-comment-input]');
    if (ta && !ta.value && st.drafts[cm.dataset.card]) { ta.value = st.drafts[cm.dataset.card]; grow(ta); }
  }
  document.body.addEventListener('htmx:load', function (e) {
    var cm = root(); if (!cm || !e.target || !(cm.contains(e.target) || e.target.contains(cm))) return;
    onSheetLoad();
    if (e.target.id === 'x-tasks' && st.focusTask) { var f = focusTaskInput(st.focusTask); if (f) st.focusTask = ''; }
  });
  document.addEventListener('DOMContentLoaded', onSheetLoad);
  if (document.readyState !== 'loading') onSheetLoad();

  // ---- comment composer: grows, Enter / Ctrl+Enter sends, clears and keeps focus ----
  function grow(ta) { W.grow(ta, 160); }
  document.addEventListener('input', function (e) {
    var ta = e.target; if (!ta.matches || !ta.matches('[data-comment-input]')) return;
    grow(ta); ta.form.classList.toggle('has-text', !!ta.value.trim());
    st.drafts[cardInModal()] = ta.value;
  });
  document.addEventListener('change', function (e) {
    if (e.target.matches && e.target.matches('[data-enter-send]')) W.ls.set('weave.card.enterSend', e.target.checked ? '1' : '0');
  });
  document.addEventListener('keydown', function (e) {
    var ta = e.target; if (!ta.matches || !ta.matches('[data-comment-input]')) return;
    if (e.key !== 'Enter' || e.isComposing) return;
    var enterSends = W.ls.get('weave.card.enterSend') === '1';
    if ((e.ctrlKey || e.metaKey) || (enterSends && !e.shiftKey)) {
      e.preventDefault();
      if (ta.value.trim()) ta.form.requestSubmit();
    }
  });
  document.body.addEventListener('htmx:beforeRequest', function (e) {
    var f = e.detail.elt;
    st.wasDeselect = !!(f && f.getAttribute && f.getAttribute('aria-pressed') === 'true' && f.closest && f.closest('details.cards-pop'));
    if (f && f.dataset && f.dataset.skipLoad) { delete f.dataset.skipLoad; e.preventDefault(); return; }
    if (f && f.id === 'cm-comment-form' && !f.querySelector('textarea').value.trim()) e.preventDefault();
    if (f && f.matches && f.matches('[data-add-task]')) st.focusTask = f.dataset.addTask;
    else if (f && f.matches && f.matches('.x-newlist')) st.focusTask = 'new';
  });
  document.body.addEventListener('htmx:afterRequest', function (e) {
    var f = e.detail.elt;
    if (f && f.id === 'cm-comment-form' && e.detail.successful) {
      var ta = f.querySelector('textarea'); f.reset(); ta.style.height = ''; f.classList.remove('has-text');
      delete st.drafts[cardInModal()];
      selectTab('comments', true); expandSection('discussion');
      ta.focus({ preventScroll: true });
      // scroll the newly posted comment (newest-first at the top of #x-comments) into view
      requestAnimationFrame(function () {
        var newest = document.querySelector('#x-comments .x-comment');
        if (newest && newest.scrollIntoView) {
          var reduced = window.matchMedia && matchMedia('(prefers-reduced-motion: reduce)').matches;
          newest.scrollIntoView({ block: 'center', behavior: reduced ? 'auto' : 'smooth' });
        }
      });
      // the activity feed gained an entry (reload if already loaded; otherwise it loads fresh on tab activation)
      var act = document.getElementById('cm-panel-activity');
      if (act && act.dataset.loaded) loadActivity(true);
    }
  });

  // ---- checklists: Enter keeps focus on the add-item input; pasting several lines adds several items ----
  function focusTaskInput(which) {
    var cm = root(); if (!cm) return false;
    var inp;
    if (which && which !== 'new') inp = cm.querySelector('[data-add-task="' + which + '"] [data-task-input]');
    else if (which === 'new') { var all = cm.querySelectorAll('[data-add-task] [data-task-input]'); inp = all[all.length - 1]; }
    else inp = cm.querySelector('[data-add-task] [data-task-input]') || cm.querySelector('.x-newlist [data-task-input]');
    if (!inp) { var ad = cm.querySelector('.x-addlist'); if (ad) { ad.open = true; focusIn(ad); return true; } return false; }
    expandSection('tasks');
    inp.focus({ preventScroll: false });
    if (inp.scrollIntoView) inp.scrollIntoView({ block: 'center', behavior: 'smooth' });
    return true;
  }
  document.addEventListener('paste', function (e) {
    var inp = e.target; if (!inp.matches || !inp.matches('[data-add-task] [data-task-input]')) return;
    var txt = (e.clipboardData && e.clipboardData.getData('text')) || '';
    var lines = txt.split(/\r?\n/).map(function (l) { return l.replace(/^\s*(?:[-*•]|\d+[.)])\s+(?:\[[ xX]?\]\s*)?/, '').trim(); }).filter(Boolean);
    if (lines.length < 2) return;
    e.preventDefault();
    var form = inp.form, url = form.getAttribute('hx-post'), extra = {};
    form.querySelectorAll('select').forEach(function (s) { if (s.value) extra[s.name] = s.value; });
    st.focusTask = form.dataset.addTask;
    lines.reduce(function (p, line) {
      return p.then(function () {
        var v = { name: line, board: ctxBoard() }; for (var k in extra) v[k] = extra[k];
        return htmx.ajax('POST', url, { target: '#x-tasks', swap: 'outerHTML', values: v });
      });
    }, Promise.resolve()).then(function () { toast(lines.length + ' items added'); });
  });

  // ---- attachments: file picker (several files), drop on the sheet, paste an image ----
  function postFile(id, f) {
    var fd = new FormData(); fd.append('file', f, f.name); if (ctxBoard()) fd.append('board', ctxBoard());
    return fetch('/ui/cards/' + id + '/attachments', { method: 'POST', body: fd, credentials: 'same-origin', headers: { 'HX-Request': 'true', 'X-Requested-With': 'weave' } })
      .then(function (r) { if (!r.ok) throw new Error('Could not attach ' + f.name); return r.text(); })
      .then(function (html) {
        var el = document.getElementById('x-attachments');
        if (el && window.htmx) htmx.swap(el, html, { swapStyle: 'outerHTML' });
      });
  }
  function upload(files) {
    var id = cardInModal(); if (!id || !files || !files.length) return;
    var list = [].slice.call(files), sv = document.getElementById('cards-saved');
    if (sv) sv.textContent = 'Uploading ' + list.length + (list.length > 1 ? ' files' : ' file') + '...';
    list.reduce(function (p, f) { return p.then(function () { return postFile(id, f); }); }, Promise.resolve())
      .then(function () { expandSection('attachments'); flashSaved('Attached'); })
      .catch(function (err) { if (sv) sv.textContent = ''; toast(err.message || 'Upload failed', true); });
  }
  document.addEventListener('change', function (e) {
    var inp = e.target; if (!inp.matches || !inp.matches('[data-attach-input]')) return;
    e.stopPropagation(); upload(inp.files); inp.value = '';
  }, true);
  function hasFiles(e) { var t = e.dataTransfer && e.dataTransfer.types; return !!t && [].indexOf.call(t, 'Files') >= 0; }
  var dropDepth = 0;
  function dropBox() { var cm = root(); return cm && cm.querySelector('.cm-drop'); }
  document.addEventListener('dragenter', function (e) {
    if (!sheetActive() || !hasFiles(e)) return;
    dropDepth++; var b = dropBox(); if (b && root().querySelector('[data-attach-input]')) b.hidden = false;
  });
  document.addEventListener('dragover', function (e) { if (sheetActive() && hasFiles(e)) e.preventDefault(); });
  document.addEventListener('dragleave', function (e) {
    if (!sheetActive() || !hasFiles(e)) return;
    dropDepth = Math.max(0, dropDepth - 1); if (!dropDepth) { var b = dropBox(); if (b) b.hidden = true; }
  });
  document.addEventListener('drop', function (e) {
    if (!sheetActive() || !hasFiles(e)) return;
    e.preventDefault(); dropDepth = 0; var b = dropBox(); if (b) b.hidden = true;
    if (root().querySelector('[data-attach-input]')) upload(e.dataTransfer.files);
  });
  document.addEventListener('paste', function (e) {
    if (!sheetActive() || !e.clipboardData || !e.clipboardData.files || !e.clipboardData.files.length) return;
    if (W.typing(e.target) && e.clipboardData.getData('text')) return;
    if (!root().querySelector('[data-attach-input]')) return;
    e.preventDefault();
    var stamp = new Date().toISOString().replace(/[:T]/g, '-').slice(0, 19);
    var files = [].map.call(e.clipboardData.files, function (f, i) {
      return /^image\//.test(f.type) && (!f.name || /^image\.\w+$/.test(f.name)) ? new File([f], 'pasted-' + stamp + (i ? '-' + i : '') + '.' + (f.type.split('/')[1] || 'png'), { type: f.type }) : f;
    });
    upload(files);
  });

  // ---- clicking the rendered description puts the caret at that spot in the markdown editor ----
  // The click is captured before the editor swaps in: the rendered text around the click (and how far down the text it was)
  // is matched back to the markdown source, because the rendered text drops the markup (**, `, #, links).
  var descClick = null;
  document.addEventListener('click', function (e) {
    var v = e.target && e.target.closest ? e.target.closest('.cm-desc-view') : null;
    descClick = null; if (!v) return;
    var node = null, off = 0;
    if (document.caretPositionFromPoint) { var cp = document.caretPositionFromPoint(e.clientX, e.clientY); if (cp) { node = cp.offsetNode; off = cp.offset; } }
    else if (document.caretRangeFromPoint) { var cr = document.caretRangeFromPoint(e.clientX, e.clientY); if (cr) { node = cr.startContainer; off = cr.startOffset; } }
    if (!node || node.nodeType !== 3 || !v.contains(node)) return;
    var walker = document.createTreeWalker(v, NodeFilter.SHOW_TEXT), total = 0, before = 0, n;
    while ((n = walker.nextNode())) { if (n === node) before = total + off; total += n.data.length; }
    descClick = { left: node.data.slice(Math.max(0, off - 24), off), right: node.data.slice(off, off + 24), frac: total ? before / total : 1, at: Date.now() };
  }, true);
  function descCaret(src) {
    var c = descClick; descClick = null;
    if (!c || Date.now() - c.at > 3000) return src.length;
    function norm(x) { return x.replace(/\s+/g, ' '); }
    function all(needle) { var out = [], i = -1; while (needle && (i = src.indexOf(needle, i + 1)) >= 0) out.push(i); return out; }
    function nearest(pos, off) { var best = -1, d = 1e9; pos.forEach(function (p) { var dd = Math.abs((p + off) / Math.max(1, src.length) - c.frac); if (dd < d) { d = dd; best = p + off; } }); return best; }
    var L = norm(c.left), R = norm(c.right), hit = -1;
    // longest left context that occurs in the source, then the right context, then a position by proportion
    for (var n = L.length; n >= 4 && hit < 0; n = n > 12 ? n - 6 : n - 2) { var h = nearest(all(L.slice(L.length - n)), n); if (h >= 0) hit = h; }
    for (var m = R.length; m >= 4 && hit < 0; m = m > 12 ? m - 6 : m - 2) { var h2 = nearest(all(R.slice(0, m)), 0); if (h2 >= 0) hit = h2; }
    return hit >= 0 ? hit : Math.max(0, Math.min(src.length, Math.round(c.frac * src.length)));
  }

  // ---- description editor grows with its text (up to 80% of the window; then it scrolls inside) ----
  function growDesc(ta) {
    if (!ta || !ta.matches || !ta.matches('#card-desc textarea')) return;
    ta.style.height = 'auto';
    var max = Math.max(240, Math.round(window.innerHeight * 0.8)), want = ta.scrollHeight + 2;
    ta.style.height = Math.min(want, max) + 'px';
    ta.style.overflowY = want > max ? 'auto' : 'hidden';
  }
  document.addEventListener('input', function (e) { growDesc(e.target); });
  window.addEventListener('resize', function () { growDesc(document.querySelector('#card-desc textarea')); });
  function growDescSoon() { var ta = document.querySelector('#card-desc textarea'); if (ta) { growDesc(ta); requestAnimationFrame(function () { growDesc(ta); }); } }
  document.body.addEventListener('htmx:afterSettle', growDescSoon);
  document.body.addEventListener('htmx:afterSwap', growDescSoon);

  // ---- description: Ctrl+Enter saves; focus the editor when it opens; save when focus leaves it ----
  document.addEventListener('keydown', function (e) {
    var ta = e.target; if (!ta.matches || !ta.matches('#card-desc textarea')) return;
    if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) { e.preventDefault(); ta.form.requestSubmit(); }
  });
  document.body.addEventListener('htmx:afterSettle', function (e) {
    var d = document.getElementById('card-desc');
    if (!d || !e.target || (e.target !== d && !d.contains(e.target) && !e.target.contains(d))) return;
    var ta = d.querySelector('textarea');
    /* the textarea carries autofocus, so it may already be focused with the caret at 0: place the caret either way */
    if (ta && !ta.dataset.focused) { ta.dataset.focused = '1'; var pos = descCaret(ta.value); ta.focus(); ta.setSelectionRange(pos, pos); growDesc(ta);
      if (ta.scrollHeight > ta.clientHeight + 2) ta.scrollTop = Math.max(0, Math.min(ta.scrollHeight - ta.clientHeight, (pos / Math.max(1, ta.value.length)) * ta.scrollHeight - ta.clientHeight / 2));
      try { ta.scrollIntoView({ block: 'nearest' }); } catch (x) { /* */ } }
  });
  document.addEventListener('focusout', function (e) {
    var ta = e.target; if (!ta.matches || !ta.matches('[data-autosave]')) return;
    var form = ta.closest('form'), id = cardInModal();
    setTimeout(function () {
      if (!document.contains(form) || form.contains(document.activeElement) || !window.htmx) return;
      if (ta.value !== ta.defaultValue) htmx.trigger(form, 'submit');
      else htmx.ajax('POST', '/ui/cards/' + id + '/editing/release', { source: root(), target: '#card-desc', swap: 'outerHTML', values: { field: 'description', board: ctxBoard() } });
    }, 0);
  });
  document.body.addEventListener('cards:saved', function () { flashSaved('Saved'); });
  document.body.addEventListener('htmx:afterRequest', function (e) {
    var el = e.detail.elt;
    if (e.detail.successful && el && el.closest && el.closest('#card-title')) flashSaved('Saved');
  });
  // live card.editing updates via WeaveLive (replaces dead sse:card.editing)
  var hookedEdit = false;
  function hookEditLive() {
    var live = window.WeaveLive; if (hookedEdit || !live) return;
    hookedEdit = true;
    live.on('card.editing', function (ev) {
      var cm = root(); if (!cm || !sheetActive() || !window.htmx) return;
      var d; try { d = JSON.parse(ev.data); } catch (x) { return; }
      var data = (d && d.data) || {}, id = data.cardId || (d && d.cardId);
      if (id && id !== cm.dataset.card) return;
      var desc = document.getElementById('card-desc');
      if (desc && desc.hasAttribute('hx-get')) htmx.trigger(desc, 'weave:editing');
    });
  }
  hookEditLive(); document.addEventListener('DOMContentLoaded', hookEditLive);
  // moving a card from the sheet: mark moved for onClose, refresh board behind, and reload activity if loaded
  document.body.addEventListener('htmx:afterRequest', function (e) {
    if (!e.detail || !e.detail.successful) return;
    var el = e.detail.elt;
    var p = (el && el.getAttribute && el.getAttribute('hx-post')) || (e.detail.requestConfig && e.detail.requestConfig.path) || '';
    if (!/^\/ui\/cards\/[^/]+\/move$/.test(p)) return;
    st.moved = true;
    var B = window.Boards;
    if (B && B.refresh) B.refresh(true);
    var act = document.getElementById('cm-panel-activity');
    if (act && act.dataset.loaded) loadActivity(true);
  });
  // archiving / trashing from the sheet: close it and offer Undo instead of asking first
  document.body.addEventListener('htmx:afterRequest', function (e) {
    var el = e.detail.elt, p = el && el.getAttribute && el.getAttribute('hx-post');
    var m = p && /^\/ui\/cards\/([^/]+)\/archive$/.exec(p);
    var B = window.Boards;
    if (!m || !e.detail.successful || !B) return;
    var id = m[1], trash = (el.getAttribute('hx-vals') || '').indexOf('true') > 0;
    var cm = root(), n = cm ? (parseInt(cm.dataset.others || '0', 10) || 0) : 0;   // a card on other boards: archived on all of them
    CardSheet.close();
    B.toast((trash ? 'Card moved to trash' : 'Card archived') + (n ? ' (on all ' + (n + 1) + ' boards it is on)' : ''), { action: 'Undo', onAction: function () {
      B.post('/ui/cards/' + id + '/quick/restore', {}).then(function () { B.refresh(true); });
    } });
  });

  // ---- shortcuts help ----
  function showHelp(on) {
    var h = document.getElementById('cm-help'); if (!h) return;
    var show = on === undefined ? h.hidden : on;
    h.hidden = !show; if (show) h.focus({ preventScroll: true });
  }

  // ---- Esc layers: help -> popover -> editor/title -> sheet ----
  function layerEsc() {
    var cm = root(); if (!cm) return false;
    var h = document.getElementById('cm-help');
    if (h && !h.hidden) { h.hidden = true; return true; }
    var open = openPops();
    if (open.length) {
      var last = open[open.length - 1]; last.removeAttribute('open');
      var sm = last.querySelector('summary'); if (sm) sm.focus({ preventScroll: true });
      return true;
    }
    var ae = document.activeElement;
    if (ae && ae.matches && ae.matches('#card-desc textarea')) {
      var form = ae.form;
      if (ae.value !== ae.defaultValue) htmx.trigger(form, 'submit');
      else htmx.ajax('POST', '/ui/cards/' + cardInModal() + '/editing/release', { source: root(), target: '#card-desc', swap: 'outerHTML', values: { field: 'description', board: ctxBoard() } });
      return true;
    }
    if (ae && ae.classList && ae.classList.contains('cards-title-input') && ae.value !== ae.defaultValue) { ae.value = ae.defaultValue; ae.blur(); return true; }
    return false;
  }
  document.addEventListener('keydown', function (e) {
    if (e.key !== 'Escape' || e.defaultPrevented || !sheetActive()) return;
    if (layerEsc()) { e.preventDefault(); e.stopPropagation(); st.escAt = Date.now(); }
  }, true);
  function onCancel(e) { if (Date.now() - st.escAt < 80 || layerEsc()) e.preventDefault(); }
  document.addEventListener('cancel', function (e) { if (e.target === modal()) onCancel(e); }, true);

  // ---- single-key shortcuts while the sheet is open (never while typing) ----
  document.addEventListener('keydown', function (e) {
    if (!sheetActive() || W.typing(e.target) || e.ctrlKey || e.metaKey || e.altKey || e.defaultPrevented) return;
    if (W.confirmOpen()) return;   // a confirm over the sheet owns the keys
    if (openPops().length) return;
    var tag = e.target && e.target.tagName; if (tag === 'SUMMARY' && (e.key === ' ' || e.key === 'Enter')) return;
    var k = e.key, cm = root();
    if (k === 'j' || k === 'ArrowRight') { if (k === 'ArrowRight' && e.target.closest && e.target.closest('[role=tablist]')) return; e.preventDefault(); go(1); }
    else if (k === 'k' || k === 'ArrowLeft') { if (k === 'ArrowLeft' && e.target.closest && e.target.closest('[role=tablist]')) return; e.preventDefault(); go(-1); }
    else if (k === 'M') { e.preventDefault(); togglePop('list'); }
    else if (k === '<' || k === '>') {
      var btn = cm && cm.querySelector(k === '<' ? '[data-move-prev]' : '[data-move-next]');
      if (!btn) return;
      e.preventDefault();
      if (btn.disabled) toast(k === '<' ? 'Already in the first column' : 'Already in the last column');
      else btn.click();
    }
    else if (k === 'm') { e.preventDefault(); togglePop('members'); }
    else if (k === 'l' || k === 'L') { e.preventDefault(); if (!togglePop('labels')) { var fg = cm.querySelector('details.cards-pop[data-pop^="lg-"]'); if (fg) togglePop(fg.dataset.pop); } }
    else if (k === 'p') { e.preventDefault(); togglePop('location'); }
    else if (k === 'd') { e.preventDefault(); togglePop('due'); }
    else if (k === 'a') { e.preventDefault(); var fi = cm.querySelector('[data-attach-input]'); if (fi) fi.click(); }
    else if (k === 't') { e.preventDefault(); focusTaskInput(); }
    else if (k === 'c') { e.preventDefault(); expandSection('discussion'); var ci = cm.querySelector('[data-comment-input]'); if (ci) { selectTab('comments'); ci.focus(); } }
    else if (k === 'e') { var eb = cm.querySelector('[data-desc-edit]'); if (eb) { e.preventDefault(); eb.click(); } }
    else if (k === '?') { e.preventDefault(); showHelp(); }
  });
})();
