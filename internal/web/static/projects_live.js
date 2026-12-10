// Live project activity feed with 4-stage anti-chatter pacing.
// Supports both signed-in project pages (mode="auth", reusing window.WeaveLive)
// and public project pages (mode="public", using a dedicated read-only EventSource).
(function () {
  var page = document.querySelector('.projects-page[data-live-mode]');
  var root = document.getElementById('plive-root');
  if (!page || !root) return;

  var mode = page.dataset.liveMode || 'auth';
  var projectId = page.dataset.projectId || '';
  var liveUrl = page.dataset.liveUrl || '';
  var tilesUrl = page.dataset.tilesUrl || '';
  var childrenUrl = page.dataset.childrenUrl || '';
  var cardHrefTpl = page.dataset.cardHref || '/cards/{cardId}?board={boardId}';
  var boardHrefTpl = page.dataset.boardHref || '/boards/{boardId}';
  var avatarHrefTpl = page.dataset.avatarHref || '/avatars/{userId}';
  var cardSheetMode = page.dataset.cardSheet === '1';

  var srEl = document.getElementById('plive-sr');
  var pauseBtn = document.getElementById('plive-pause-btn');
  var pauseLbl = document.getElementById('plive-pause-lbl');
  var statusDot = document.getElementById('plive-status-dot');
  var agentsBtn = document.getElementById('plive-agents-btn');
  var refreshBtn = document.getElementById('plive-refresh-btn');

  // Tunable constants
  var COALESCE_MS = 1500;
  var COALESCE_MAX = 6;
  var STORM_WINDOW_MS = 10000;
  var STORM_ENTER_RATE = 6;
  var STORM_EXIT_RATE = 2;
  var STORM_CALM_MS = 8000;
  var DIGEST_MS = 4000;
  var QUEUE_CAP = 12;
  var rawDwell = parseInt(page.dataset.dwellMs || '', 10);
  var DWELL_MS = (!isNaN(rawDwell) && rawDwell > 0) ? Math.max(3000, Math.min(60000, rawDwell)) : 6000;
  var DWELL_LONG_MS = Math.min(60000, DWELL_MS + 1500);
  var MIN_READ_MS = 3000;
  var RESUME_MIN_MS = 1500;
  var SR_THROTTLE_MS = 5000;
  var PUBLIC_PARK_MS = 30000;
  var REFRESH_DEBOUNCE_MS = 500;
  var REFRESH_MAX_WAIT_MS = 2000;
  var PUBLIC_JITTER_MS = 250;
  var HEX_COLOR_RE = /^#[0-9a-fA-F]{6}$/;

  var KEY_PAUSED = 'weave.plive.paused';
  var KEY_MUTE_AGENTS = 'weave.plive.muteAgents';

  var paused = readBool(KEY_PAUSED);
  var muteAgents = readBool(KEY_MUTE_AGENTS);
  var pausedCount = 0;
  var staleCount = 0;
  var refreshError = false;
  var connected = true;
  var revoked = false;
  var hoverPaused = false;

  // Debounced live refresh + pulse tracking across DOM swaps
  var pulseUntil = Object.create(null);
  var refreshTimer = null;
  var firstQueuedAt = 0;
  var pendingScope = '';
  var needsRefresh = false;
  var inFlight = false;
  var queuedScope = '';

  // Bounded dedupe rings
  var seenOrigins = makeRing(256);
  var seenSeqs = makeRing(256);

  // Stage 2: micro-coalescing staging buckets
  var stageBuckets = {};

  // Stage 3: storm detection & digest buckets
  var arrivalTimes = [];
  var stormMode = false;
  var calmSince = 0;
  var digestBuckets = {};

  // Stage 4: rolling tray state
  var queue = [];
  var visible = []; // [{ id, entry, el, fillEl, shownAt, duration, remaining, timer }]
  var nextCardUid = 1;
  var tickTimer = null;

  // Tab visibility away accumulator
  var awaySummary = { count: 0, boards: {} };
  var lastSrAt = 0;
  var srPending = '';
  var srTimer = null;

  function readBool(k) {
    try { return window.localStorage && localStorage.getItem(k) === '1'; } catch (e) { return false; }
  }
  function writeBool(k, v) {
    try { if (window.localStorage) localStorage.setItem(k, v ? '1' : '0'); } catch (e) { /* private mode */ }
  }

  function makeRing(cap) {
    var set = Object.create(null);
    var buf = new Array(cap);
    var pos = 0;
    return {
      has: function (k) { return !!k && !!set[k]; },
      add: function (k) {
        if (!k || set[k]) return;
        if (buf[pos]) delete set[buf[pos]];
        buf[pos] = k;
        set[k] = 1;
        pos = (pos + 1) % cap;
      }
    };
  }

  function maxSlots() {
    return window.matchMedia && window.matchMedia('(max-width: 640px)').matches ? 1 : 3;
  }

  function formatHref(tpl, vars) {
    return tpl.replace(/\{(\w+)\}/g, function (_, key) {
      return encodeURIComponent(vars[key] || '');
    });
  }

  function safeColor(c) {
    return c && HEX_COLOR_RE.test(c) ? c : '';
  }

  function createRobotSVG() {
    var ns = 'http://www.w3.org/2000/svg';
    var svg = document.createElementNS(ns, 'svg');
    svg.setAttribute('class', 'robot');
    svg.setAttribute('viewBox', '0 0 16 16');
    svg.setAttribute('aria-hidden', 'true');
    svg.setAttribute('focusable', 'false');
    var p = document.createElementNS(ns, 'path');
    p.setAttribute('d', 'M7.25 1.5h1.5V3h2.75A1.5 1.5 0 0 1 13 4.5v1h1v3h-1v2a1.5 1.5 0 0 1-1.5 1.5h-7A1.5 1.5 0 0 1 3 10.5v-2H2v-3h1v-1A1.5 1.5 0 0 1 4.5 3h2.75V1.5zm-1.5 5a1 1 0 1 0 0 2 1 1 0 0 0 0-2zm4.5 0a1 1 0 1 0 0 2 1 1 0 0 0 0-2zM5.5 9.5v1h5v-1h-5z');
    svg.appendChild(p);
    return svg;
  }

  function syncControls() {
    if (pauseBtn) {
      pauseBtn.setAttribute('aria-pressed', paused ? 'true' : 'false');
      pauseBtn.classList.toggle('is-active', paused);
    }
    if (pauseLbl) {
      if (revoked) pauseLbl.textContent = 'Ended';
      else if (paused) pauseLbl.textContent = pausedCount > 0 ? 'Paused · ' + pausedCount : 'Paused';
      else if (!connected) pauseLbl.textContent = 'Reconnecting';
      else pauseLbl.textContent = 'Live';
    }
    if (statusDot) {
      statusDot.classList.toggle('is-live', !paused && connected && !revoked);
      statusDot.classList.toggle('is-paused', paused || revoked);
      statusDot.classList.toggle('is-warn', !paused && !connected && !revoked);
    }
    if (agentsBtn) {
      agentsBtn.setAttribute('aria-pressed', muteAgents ? 'true' : 'false');
      agentsBtn.classList.toggle('is-active', muteAgents);
      agentsBtn.textContent = muteAgents ? 'Agents: Muted' : 'Agents: On';
    }
    if (refreshBtn) {
      if (refreshError && staleCount > 0 && tilesUrl) {
        refreshBtn.hidden = false;
        refreshBtn.textContent = 'Refresh stats (' + staleCount + ')';
      } else {
        refreshBtn.hidden = true;
      }
    }
    updateTrayHeader();
  }

  function applyTilePulse(tile, boardId, remainingMs) {
    if (!tile || remainingMs <= 0) return;
    tile.style.animationDelay = remainingMs < 1400 ? '-' + Math.round(1400 - remainingMs) + 'ms' : '';
    tile.classList.remove('pb-pulse');
    void tile.offsetWidth;
    tile.classList.add('pb-pulse');
    clearTimeout(tile.__plivePulse);
    tile.__plivePulse = setTimeout(function () {
      tile.classList.remove('pb-pulse');
      tile.style.animationDelay = '';
      if (pulseUntil[boardId] && Date.now() >= pulseUntil[boardId]) {
        delete pulseUntil[boardId];
      }
    }, remainingMs);
  }

  function reapplyActivePulses() {
    var now = Date.now();
    Object.keys(pulseUntil).forEach(function (bid) {
      var rem = pulseUntil[bid] - now;
      if (rem <= 0) {
        delete pulseUntil[bid];
        return;
      }
      var tile = document.querySelector('.projects-board[data-board-id="' + CSS.escape(bid) + '"]');
      if (tile) applyTilePulse(tile, bid, rem);
    });
  }

  function pulseBoardTile(boardId) {
    if (!boardId) return;
    var now = Date.now();
    pulseUntil[boardId] = now + 1400;
    var tile = document.querySelector('.projects-board[data-board-id="' + CSS.escape(boardId) + '"]');
    if (!tile) return;
    applyTilePulse(tile, boardId, 1400);
    var ago = tile.querySelector('.pb-ago');
    if (ago) {
      ago.textContent = 'active just now';
      ago.setAttribute('datetime', new Date(now).toISOString());
    }
  }

  function isDragging() {
    return page.classList.contains('is-board-dragging');
  }

  function mergeScope(cur, next) {
    if (cur === 'all' || next === 'all') return 'all';
    return next || cur || 'boards';
  }

  function scopeForActivity(item) {
    if (!item) return 'boards';
    if (item.boardName && item.boardName.indexOf(' / ') !== -1) return 'all';
    if (item.boardId) {
      var childrenEl = document.getElementById('projects-children');
      var bodyEl = document.getElementById('projects-boards-body');
      if (childrenEl && (
        childrenEl.querySelector('[data-board-id="' + CSS.escape(item.boardId) + '"]') ||
        (childrenEl.querySelector('.psub') && bodyEl && !bodyEl.querySelector('.projects-board[data-board-id="' + CSS.escape(item.boardId) + '"]'))
      )) {
        return 'all';
      }
    }
    return 'boards';
  }

  function captureBoardsFocus(bodyEl) {
    var active = document.activeElement;
    if (!bodyEl || !active || !bodyEl.contains(active)) return null;
    var boardLink = active.closest && active.closest('.projects-board[data-board-id]');
    if (boardLink && boardLink.dataset.boardId) {
      return '.projects-board[data-board-id="' + CSS.escape(boardLink.dataset.boardId) + '"]';
    }
    if (active.closest && active.closest('[data-cap="project-create-board"]')) {
      return '[data-cap="project-create-board"]';
    }
    return null;
  }

  function captureChildrenFocus(childrenEl) {
    var active = document.activeElement;
    if (!childrenEl || !active || !childrenEl.contains(active)) return null;
    var subLink = active.closest && active.closest('.psub[data-subproject-id]');
    if (subLink && subLink.dataset.subprojectId) {
      return '.psub[data-subproject-id="' + CSS.escape(subLink.dataset.subprojectId) + '"]';
    }
    if (active.closest && active.closest('[data-cap="project-new-subproject"]')) {
      return '[data-cap="project-new-subproject"]';
    }
    return null;
  }

  function restoreFocus(containerSelector, selector) {
    if (!selector) return;
    var container = document.querySelector(containerSelector);
    if (!container) return;
    var el = container.querySelector(selector);
    if (el && el.focus) {
      try { el.focus({ preventScroll: true }); } catch (e) { el.focus(); }
    }
  }

  function htmxGetBg(url, targetSelector, targetEl, onDone) {
    var failed = false;
    var settled = false;
    var onAfter = function (e) {
      if (!e.detail || e.detail.target !== targetEl) return;
      if (e.detail.failed || (e.detail.xhr && e.detail.xhr.status >= 400)) {
        failed = true;
      }
    };
    function finish(ok) {
      if (settled) return;
      settled = true;
      document.body.removeEventListener('htmx:afterRequest', onAfter);
      onDone(!!(ok && !failed));
    }
    document.body.addEventListener('htmx:afterRequest', onAfter);
    try {
      var req = htmx.ajax('GET', url, {
        target: targetSelector,
        swap: 'outerHTML',
        headers: { 'X-Weave-Background': '1' }
      });
      if (req && typeof req.then === 'function') {
        req.then(function () { finish(true); }, function () { finish(false); });
      } else {
        setTimeout(function () { finish(true); }, 400);
      }
    } catch (err) {
      finish(false);
    }
  }

  function scheduleRefresh(scope) {
    if (!tilesUrl || !window.htmx) return;
    pendingScope = mergeScope(pendingScope, scope);
    needsRefresh = true;
    if (document.hidden || isDragging()) {
      clearTimeout(refreshTimer);
      refreshTimer = null;
      firstQueuedAt = 0;
      return;
    }
    var now = Date.now();
    if (!firstQueuedAt) firstQueuedAt = now;
    var jitter = mode === 'public' ? Math.floor(Math.random() * PUBLIC_JITTER_MS) : 0;
    var maxRemaining = Math.max(0, REFRESH_MAX_WAIT_MS - (now - firstQueuedAt));
    var delay = Math.min(REFRESH_DEBOUNCE_MS + jitter, maxRemaining);
    clearTimeout(refreshTimer);
    refreshTimer = setTimeout(function () {
      refreshTimer = null;
      firstQueuedAt = 0;
      var sc = pendingScope || 'boards';
      pendingScope = '';
      runRefresh(sc);
    }, delay);
  }

  function runRefresh(scope) {
    var sc = scope || 'boards';
    if (!tilesUrl || !window.htmx) return;
    if (inFlight) {
      queuedScope = mergeScope(queuedScope, sc);
      return;
    }
    if (document.hidden || isDragging()) {
      needsRefresh = true;
      pendingScope = mergeScope(pendingScope, sc);
      return;
    }
    var bodyEl = document.getElementById('projects-boards-body');
    if (!bodyEl) return;

    var order = [];
    bodyEl.querySelectorAll('.projects-board[data-board-id]').forEach(function (el) {
      if (el.dataset.boardId) order.push(el.dataset.boardId);
    });
    var sep = tilesUrl.indexOf('?') === -1 ? '?' : '&';
    var url = tilesUrl + (order.length ? sep + 'order=' + encodeURIComponent(order.join(',')) : '');

    var savedBoardsFocus = captureBoardsFocus(bodyEl);
    var childrenEl = (mode === 'auth' && sc === 'all' && childrenUrl && !isDragging())
      ? document.getElementById('projects-children')
      : null;
    var savedChildFocus = captureChildrenFocus(childrenEl);

    inFlight = true;
    if (refreshBtn) refreshBtn.disabled = true;

    var pending = childrenEl ? 2 : 1;
    function settleOne() {
      pending--;
      if (pending > 0) return;
      inFlight = false;
      if (refreshBtn) refreshBtn.disabled = false;
      syncControls();
      if (queuedScope) {
        var next = queuedScope;
        queuedScope = '';
        if (!document.hidden && !isDragging()) {
          runRefresh(next);
        } else {
          needsRefresh = true;
          pendingScope = mergeScope(pendingScope, next);
        }
      }
    }

    htmxGetBg(url, '#projects-boards-body', bodyEl, function (ok) {
      if (ok) {
        staleCount = 0;
        needsRefresh = false;
        refreshError = false;
        restoreFocus('#projects-boards-body', savedBoardsFocus);
        reapplyActivePulses();
      } else {
        needsRefresh = true;
        refreshError = true;
        if (staleCount < 1) staleCount = 1;
      }
      settleOne();
    });

    if (childrenEl) {
      htmxGetBg(childrenUrl, '#projects-children', childrenEl, function (ok) {
        if (ok) restoreFocus('#projects-children', savedChildFocus);
        settleOne();
      });
    }
  }

  function refreshTiles() {
    clearTimeout(refreshTimer);
    refreshTimer = null;
    firstQueuedAt = 0;
    pendingScope = '';
    runRefresh('all');
  }

  function announceSR(msg) {
    if (!srEl || !msg) return;
    var now = Date.now();
    if (now - lastSrAt >= SR_THROTTLE_MS) {
      lastSrAt = now;
      srEl.textContent = '';
      setTimeout(function () { srEl.textContent = msg; }, 40);
      return;
    }
    srPending = msg;
    if (!srTimer) {
      srTimer = setTimeout(function () {
        srTimer = null;
        if (srPending) {
          var m = srPending;
          srPending = '';
          announceSR(m);
        }
      }, SR_THROTTLE_MS - (now - lastSrAt) + 50);
    }
  }

  // ---- Stage 1: Filter & Dedupe ----
  function handleIncoming(ev) {
    var item;
    try { item = JSON.parse(ev.data); } catch (e) { return; }
    if (!item || !item.verb) return;
    if (item.seq && seenSeqs.has(item.seq)) return;
    if (item.origin && seenOrigins.has(item.origin)) return;
    if (item.seq) seenSeqs.add(item.seq);
    if (item.origin) seenOrigins.add(item.origin);

    // Tile pulse + stale counter + debounced refresh happen regardless of agent mute or toast pause
    pulseBoardTile(item.boardId);
    staleCount++;
    syncControls();
    scheduleRefresh(scopeForActivity(item));

    if (document.hidden) {
      awaySummary.count++;
      if (item.boardId) awaySummary.boards[item.boardId] = item.boardName || item.boardId;
      return;
    }
    if (muteAgents && item.actor && item.actor.isAgent) return;
    if (paused) {
      pausedCount++;
      syncControls();
      return;
    }
    stageEvent(item);
  }

  function handleSync(ev) {
    var data = null;
    if (ev && ev.data) {
      try { data = JSON.parse(ev.data); } catch (e) { data = null; }
    }
    scheduleRefresh(data && data.scope === 'all' ? 'all' : 'boards');
  }

  // ---- Stage 2: 1.5s Micro-Coalescer ----
  function stageEvent(item) {
    if (!item.cardId) {
      // Board-level summary events don't need card-level coalescing
      enterRateStage(item);
      return;
    }
    var actorKey = (item.actor && (item.actor.id || item.actor.name)) || 'system';
    var key = item.boardId + ':' + item.cardId + ':' + actorKey;
    var b = stageBuckets[key];
    if (!b) {
      b = stageBuckets[key] = { items: [], timer: null };
      b.timer = setTimeout(function () { flushStageBucket(key); }, COALESCE_MS);
    }
    b.items.push(item);
    if (b.items.length >= COALESCE_MAX) {
      clearTimeout(b.timer);
      flushStageBucket(key);
    }
  }

  function flushStageBucket(key) {
    var b = stageBuckets[key];
    if (!b) return;
    delete stageBuckets[key];
    if (!b.items.length) return;
    var merged = coalesceItems(b.items);
    enterRateStage(merged);
  }

  var verbRank = {
    delete: 9, archive: 8, move: 7, create: 6, claim: 5, comment: 4,
    member: 3, label: 3, attachment: 2, task: 2, update: 1, board: 5
  };

  function coalesceItems(items) {
    if (items.length === 1) return items[0];
    var last = items[items.length - 1];
    var base = Object.assign({}, last);
    base.alsoBoards = items.reduce(function (m, it) { return Math.max(m, it.alsoBoards || 0); }, 0);

    // Keep latest comment snippet if any item was a comment
    for (var i = items.length - 1; i >= 0; i--) {
      if (items[i].snippet) { base.snippet = items[i].snippet; break; }
    }

    var types = {};
    items.forEach(function (it) { types[it.type] = (types[it.type] || 0) + 1; });

    // Pattern 1: Agent pickup (claim + move, optionally member.added)
    var moveItem = findLast(items, function (it) { return it.type === 'card.moved' || it.type === 'card.restored'; });
    var claimItem = findLast(items, function (it) { return it.type === 'card.claimed'; });
    if (claimItem && moveItem) {
      base.category = 'move';
      base.verb = claimItem.verb + ' & ' + moveItem.verb;
      return base;
    }

    // Pattern 2: Finish sequence (comment + move, optionally card.released)
    var commentItem = findLast(items, function (it) { return it.type === 'comment.created'; });
    if (commentItem && moveItem) {
      base.category = 'move';
      base.verb = 'commented & ' + moveItem.verb;
      return base;
    }

    // Pattern 3: Multi-label burst
    if (types['label.added'] === items.length) {
      var names = [];
      items.forEach(function (it) {
        if (it.target && it.target.name && names.indexOf(it.target.name) === -1) names.push(it.target.name);
      });
      base.category = 'label';
      base.verb = names.length ? 'labeled ' + names.slice(0, 3).join(', ') + (names.length > 3 ? ' +' + (names.length - 3) : '') : 'added ' + items.length + ' labels';
      return base;
    }

    // Pattern 4: Multi-task completion burst
    if (types['task.updated'] === items.length) {
      var doneCount = items.filter(function (it) { return it.verb.indexOf('completed') === 0; }).length;
      if (doneCount === items.length) {
        base.category = 'task';
        base.verb = 'completed ' + items.length + ' tasks';
        return base;
      }
    }

    // Generic fallback: pick highest-signal verb + (+N more)
    var best = items[0];
    items.forEach(function (it) {
      if ((verbRank[it.category] || 0) >= (verbRank[best.category] || 0)) best = it;
    });
    base.category = best.category;
    base.verb = best.verb;
    if (items.length > 1) {
      base.detail = (base.detail ? base.detail + ' · ' : '') + '+' + (items.length - 1) + ' more';
    }
    return base;
  }

  function findLast(arr, fn) {
    for (var i = arr.length - 1; i >= 0; i--) {
      if (fn(arr[i])) return arr[i];
    }
    return null;
  }

  // ---- Stage 3: Storm Mode + Human Priority Lane ----
  function updateStormState(now) {
    while (arrivalTimes.length && now - arrivalTimes[0] > STORM_WINDOW_MS) {
      arrivalTimes.shift();
    }
    var rate = arrivalTimes.length;
    if (!stormMode) {
      if (rate >= STORM_ENTER_RATE || queue.length > 6) {
        stormMode = true;
        calmSince = 0;
      }
    } else {
      if (rate <= STORM_EXIT_RATE && queue.length <= 2) {
        if (!calmSince) calmSince = now;
        else if (now - calmSince >= STORM_CALM_MS) {
          stormMode = false;
          calmSince = 0;
        }
      } else {
        calmSince = 0;
      }
    }
  }

  function enterRateStage(item) {
    var now = Date.now();
    arrivalTimes.push(now);
    updateStormState(now);

    var isHuman = item.actor && !item.actor.isAgent && item.actor.name !== 'Weave';
    if (stormMode && !isHuman) {
      addToDigest(item);
      return;
    }
    enqueueEntry(item, isHuman && stormMode);
  }

  function addToDigest(item) {
    var actorKey = (item.actor && (item.actor.id || item.actor.name)) || 'system';
    var key = item.boardId + ':' + actorKey;
    var d = digestBuckets[key];
    if (!d) {
      d = digestBuckets[key] = {
        boardId: item.boardId,
        boardName: item.boardName,
        boardColor: item.boardColor,
        actor: item.actor,
        count: 0,
        cards: Object.create(null),
        cats: Object.create(null),
        at: item.at,
        timer: setTimeout(function () { flushDigest(key); }, DIGEST_MS)
      };
    }
    d.count++;
    d.at = item.at;
    if (item.cardId) d.cards[item.cardId] = 1;
    d.cats[item.category || 'update'] = (d.cats[item.category || 'update'] || 0) + 1;
  }

  function flushDigest(key) {
    var d = digestBuckets[key];
    if (!d) return;
    delete digestBuckets[key];
    if (!d.count) return;
    var parts = [];
    var labels = { move: 'moved', create: 'created', label: 'labeled', claim: 'claimed', comment: 'commented', archive: 'archived', task: 'tasks', update: 'updated' };
    Object.keys(d.cats).sort(function (a, b) { return d.cats[b] - d.cats[a]; }).slice(0, 3).forEach(function (c) {
      parts.push(d.cats[c] + ' ' + (labels[c] || c));
    });
    var cardCount = Object.keys(d.cards).length;
    var verb = 'made ' + d.count + ' ' + (d.count === 1 ? 'update' : 'updates');
    if (parts.length) verb += ' (' + parts.join(', ') + ')';
    enqueueEntry({
      kind: 'digest',
      boardId: d.boardId,
      boardName: d.boardName,
      boardColor: d.boardColor,
      actor: d.actor,
      verb: verb,
      detail: cardCount > 1 ? 'across ' + cardCount + ' cards' : '',
      at: d.at
    }, false);
  }

  function enqueueEntry(entry, priority) {
    if (priority) {
      if (entry.kind === 'away') {
        queue.unshift(entry);
      } else {
        var insertAt = 0;
        while (insertAt < queue.length && queue[insertAt].kind === 'away') insertAt++;
        queue.splice(insertAt, 0, entry);
      }
    } else {
      queue.push(entry);
    }

    // Keep queue bounded so feed stays near-real-time; preserve leading 'away' summaries
    if (queue.length > QUEUE_CAP) {
      var keptAway = [];
      while (queue.length && queue[0].kind === 'away') {
        keptAway.push(queue.shift());
      }
      var maxRest = Math.max(1, QUEUE_CAP - keptAway.length);
      if (queue.length > maxRest) {
        var droppedCount = 0;
        var boardName = '';
        var boardId = '';
        var boardColor = '';
        var targetRest = Math.max(0, maxRest - 1);
        while (queue.length > targetRest) {
          var old = queue.shift();
          if (old.kind === 'away') {
            keptAway.push(old);
            continue;
          }
          droppedCount += old.mergedCount || 1;
          boardName = old.boardName || boardName;
          boardId = old.boardId || boardId;
          boardColor = old.boardColor || boardColor;
        }
        if (droppedCount > 0) {
          queue.unshift({
            kind: 'digest',
            mergedCount: droppedCount,
            boardId: boardId,
            boardName: boardName || 'Project',
            boardColor: boardColor,
            actor: { name: 'Weave', isAgent: true },
            verb: droppedCount + ' earlier updates summarized',
            at: new Date().toISOString()
          });
        }
      }
      if (keptAway.length) {
        queue = keptAway.concat(queue);
      }
    }
    pumpTray();
  }

  // ---- Stage 4: Rolling Tray Rendering ----
  var trayHead = null;
  var trayQueueBtn = null;
  var trayStatusEl = null;
  var trayList = null;

  function ensureTrayDOM() {
    if (trayList) return;
    trayHead = document.createElement('div');
    trayHead.className = 'plive-head';

    trayStatusEl = document.createElement('span');
    trayStatusEl.className = 'plive-head-status';
    trayHead.appendChild(trayStatusEl);

    trayQueueBtn = document.createElement('button');
    trayQueueBtn.type = 'button';
    trayQueueBtn.className = 'plive-queue-btn';
    trayQueueBtn.hidden = true;
    trayQueueBtn.addEventListener('click', function () { advanceOne(); });
    trayHead.appendChild(trayQueueBtn);

    var actions = document.createElement('span');
    actions.className = 'plive-head-actions';

    var clearBtn = document.createElement('button');
    clearBtn.type = 'button';
    clearBtn.className = 'plive-icon-btn';
    clearBtn.title = 'Clear notifications';
    clearBtn.setAttribute('aria-label', 'Clear notifications');
    clearBtn.textContent = '×';
    clearBtn.addEventListener('click', clearAll);
    actions.appendChild(clearBtn);

    trayHead.appendChild(actions);

    trayList = document.createElement('div');
    trayList.className = 'plive-list';

    root.appendChild(trayHead);
    root.appendChild(trayList);

    root.addEventListener('mouseenter', function () { setHoverPause(true); });
    root.addEventListener('mouseleave', function () { setHoverPause(false); });
    root.addEventListener('focusin', function () { setHoverPause(true); });
    root.addEventListener('focusout', function (e) {
      if (!root.contains(e.relatedTarget)) setHoverPause(false);
    });
  }

  function syncDwellBar(v, running) {
    if (!v.fillEl) return;
    var ratio = v.duration > 0 ? Math.max(0, Math.min(1, v.remaining / v.duration)) : 0;
    var rStr = ratio.toFixed(4);
    v.fillEl.style.animation = 'none';
    if (!running) {
      v.fillEl.style.transform = 'scaleX(' + rStr + ')';
      return;
    }
    v.fillEl.style.setProperty('--plive-from', rStr);
    v.fillEl.style.transform = 'scaleX(' + rStr + ')';
    void v.fillEl.offsetWidth;
    v.fillEl.style.transform = '';
    v.fillEl.style.animation = 'plive-dwell ' + Math.max(1, Math.round(v.remaining)) + 'ms linear forwards';
  }

  function setHoverPause(on) {
    if (hoverPaused === on) return;
    hoverPaused = on;
    var now = Date.now();
    visible.forEach(function (v) {
      if (on) {
        var elapsed = now - v.startedAt;
        v.remaining = Math.max(RESUME_MIN_MS, v.remaining - elapsed);
        syncDwellBar(v, false);
      } else {
        v.startedAt = now;
        syncDwellBar(v, true);
      }
    });
    updateTrayHeader();
    scheduleTick();
  }

  function updateTrayHeader() {
    if (!trayHead) return;
    var hasAny = visible.length > 0 || queue.length > 0;
    root.hidden = !hasAny;
    if (!hasAny) return;
    if (hoverPaused) trayStatusEl.textContent = 'Paused (hover)';
    else if (stormMode) trayStatusEl.textContent = 'High activity · Summarizing';
    else trayStatusEl.textContent = 'Live activity';

    if (queue.length > 0) {
      trayQueueBtn.hidden = false;
      trayQueueBtn.textContent = '+' + queue.length + ' queued';
      trayQueueBtn.title = 'Show next update';
    } else {
      trayQueueBtn.hidden = true;
    }
  }

  function buildToastEl(entry, uid) {
    var card = document.createElement('article');
    card.className = 'plive-card' + (entry.kind === 'digest' ? ' is-digest' : '') + (entry.kind === 'away' ? ' is-away' : '');
    card.dataset.uid = String(uid);
    var color = safeColor(entry.boardColor);
    if (color) card.style.setProperty('--plive-board', color);

    // Avatar / Robot icon
    var avWrap = document.createElement('span');
    avWrap.className = 'plive-av';
    if (entry.kind === 'away') {
      avWrap.classList.add('plive-av-sys');
      avWrap.textContent = '•';
    } else if (entry.actor && entry.actor.isAgent) {
      avWrap.classList.add('plive-av-bot');
      avWrap.appendChild(createRobotSVG());
    } else if (entry.actor && entry.actor.anon) {
      avWrap.classList.add('plive-av-anon');
      avWrap.textContent = '?';
    } else if (entry.actor && entry.actor.id) {
      var img = document.createElement('img');
      img.className = 'avatar avatar-sm';
      img.src = formatHref(avatarHrefTpl, { userId: entry.actor.id });
      img.alt = '';
      img.width = 24;
      img.height = 24;
      img.loading = 'lazy';
      img.decoding = 'async';
      avWrap.appendChild(img);
    } else {
      avWrap.classList.add('plive-av-sys');
      avWrap.textContent = 'W';
    }
    card.appendChild(avWrap);

    var body = document.createElement('div');
    body.className = 'plive-body';

    // Line 1: Dedicated board origin badge (always visible, never truncated by long card titles)
    if (entry.kind === 'away') {
      var awayTitle = document.createElement('div');
      awayTitle.className = 'plive-title';
      var awayStrong = document.createElement('strong');
      awayStrong.className = 'plive-card-name';
      awayStrong.textContent = 'While you were away';
      awayTitle.appendChild(awayStrong);
      body.appendChild(awayTitle);
    } else {
      var boardRow = document.createElement('div');
      boardRow.className = 'plive-board-row';
      appendBoardLink(boardRow, entry);
      body.appendChild(boardRow);

      // Line 2: Card title (full width)
      if (entry.cardId && entry.cardName) {
        var title = document.createElement('div');
        title.className = 'plive-title';
        var cLink = document.createElement('a');
        cLink.className = 'plive-card-link';
        cLink.href = formatHref(cardHrefTpl, { cardId: entry.cardId, boardId: entry.boardId });
        cLink.textContent = entry.cardName;
        cLink.title = entry.cardName;
        if (cardSheetMode) {
          cLink.setAttribute('hx-get', cLink.href);
          cLink.setAttribute('hx-target', '#modal');
          cLink.setAttribute('hx-swap', 'innerHTML');
        }
        title.appendChild(cLink);
        body.appendChild(title);
      }
    }

    // Line 2: "<verb> by <actor>"
    var line2 = document.createElement('div');
    line2.className = 'plive-verb';
    var verbText = entry.verb || '';
    if (entry.detail) verbText += ' · ' + entry.detail;
    var verbSpan = document.createElement('span');
    verbSpan.textContent = verbText;
    line2.appendChild(verbSpan);
    if (entry.actor && entry.actor.name && entry.kind !== 'away') {
      var bySpan = document.createElement('span');
      bySpan.className = 'plive-by';
      bySpan.textContent = ' by ' + entry.actor.name;
      line2.appendChild(bySpan);
    }
    body.appendChild(line2);

    // Optional Line 3: 1-line comment snippet
    if (entry.snippet) {
      var snip = document.createElement('div');
      snip.className = 'plive-snippet';
      snip.textContent = '“' + entry.snippet + '”';
      body.appendChild(snip);
    }

    card.appendChild(body);

    var closeBtn = document.createElement('button');
    closeBtn.type = 'button';
    closeBtn.className = 'plive-x';
    closeBtn.setAttribute('aria-label', 'Dismiss update');
    closeBtn.textContent = '×';
    closeBtn.addEventListener('click', function () { dismissVisible(uid); });
    card.appendChild(closeBtn);

    // Dwell bar (flat, zero gradients)
    var track = document.createElement('span');
    track.className = 'plive-track';
    track.setAttribute('aria-hidden', 'true');
    var fill = document.createElement('i');
    fill.className = 'plive-fill';
    track.appendChild(fill);
    card.appendChild(track);

    if (cardSheetMode && window.htmx) {
      htmx.process(card);
    }
    return { el: card, fillEl: fill };
  }

  function appendBoardLink(parent, entry) {
    var bName = entry.boardName || 'Board';
    var bEl;
    if (entry.boardId) {
      bEl = document.createElement('a');
      bEl.href = formatHref(boardHrefTpl, { boardId: entry.boardId });
    } else {
      bEl = document.createElement('span');
    }
    bEl.className = 'plive-board-link';
    bEl.title = 'Board: ' + bName;
    var dot = document.createElement('i');
    dot.className = 'plive-bdot';
    dot.setAttribute('aria-hidden', 'true');
    bEl.appendChild(dot);
    var lbl = document.createElement('span');
    lbl.className = 'plive-board-name';
    lbl.textContent = bName;
    bEl.appendChild(lbl);
    parent.appendChild(bEl);
    if (entry.alsoBoards > 0) {
      var also = document.createElement('span');
      also.className = 'plive-also';
      also.textContent = '+' + entry.alsoBoards + ' more';
      also.title = 'Also on ' + entry.alsoBoards + ' other ' + (entry.alsoBoards === 1 ? 'board' : 'boards') + ' in this project';
      parent.appendChild(also);
    }
  }

  function pumpTray() {
    ensureTrayDOM();
    var cap = maxSlots();
    var now = Date.now();
    while (visible.length < cap && queue.length > 0) {
      var entry = queue.shift();
      var uid = nextCardUid++;
      var dur = (entry.kind === 'digest' || entry.kind === 'away' || entry.snippet) ? DWELL_LONG_MS : DWELL_MS;
      var built = buildToastEl(entry, uid);
      var itemState = {
        id: uid,
        entry: entry,
        el: built.el,
        fillEl: built.fillEl,
        shownAt: now,
        startedAt: now,
        duration: dur,
        remaining: dur
      };
      trayList.appendChild(built.el);
      syncDwellBar(itemState, !hoverPaused);
      visible.push(itemState);
      var srMsg = (entry.cardName ? entry.cardName + ' on ' : '') + (entry.boardName || '') + ': ' + (entry.verb || '');
      announceSR(srMsg);
    }
    updateTrayHeader();
    scheduleTick();
  }

  function dismissVisible(uid) {
    var idx = -1;
    for (var i = 0; i < visible.length; i++) {
      if (visible[i].id === uid) { idx = i; break; }
    }
    if (idx === -1) return;
    var v = visible.splice(idx, 1)[0];
    if (v.el && v.el.parentNode) v.el.parentNode.removeChild(v.el);
    pumpTray();
  }

  function advanceOne() {
    if (visible.length > 0) dismissVisible(visible[0].id);
    else pumpTray();
  }

  function clearAll() {
    queue.length = 0;
    visible.forEach(function (v) { if (v.el && v.el.parentNode) v.el.parentNode.removeChild(v.el); });
    visible.length = 0;
    updateTrayHeader();
    scheduleTick();
  }

  function scheduleTick() {
    clearTimeout(tickTimer);
    tickTimer = null;
    if (!visible.length || hoverPaused) return;
    var now = Date.now();
    var nextIn = Infinity;
    for (var i = 0; i < visible.length; i++) {
      var v = visible[i];
      var elapsed = now - v.startedAt;
      var left = v.remaining - elapsed;
      // When items are waiting in the queue, roll out the oldest visible card once it has
      // been on screen for at least MIN_READ_MS.
      if (i === 0 && queue.length > 0) {
        var minLeft = MIN_READ_MS - (now - v.shownAt);
        if (minLeft < left) left = minLeft;
      }
      if (left < nextIn) nextIn = left;
    }
    tickTimer = setTimeout(onTick, Math.max(40, Math.min(nextIn, 1000)));
  }

  function onTick() {
    tickTimer = null;
    if (hoverPaused || !visible.length) return;
    var now = Date.now();
    var expired = [];
    for (var i = 0; i < visible.length; i++) {
      var v = visible[i];
      var left = v.remaining - (now - v.startedAt);
      var rollOut = i === 0 && queue.length > 0 && (now - v.shownAt) >= MIN_READ_MS;
      if (left <= 0 || rollOut) expired.push(v.id);
    }
    if (expired.length) {
      expired.forEach(dismissVisible);
    } else {
      scheduleTick();
    }
  }

  // ---- Controls & Visibility ----
  if (pauseBtn) {
    pauseBtn.addEventListener('click', function () {
      if (revoked) return;
      paused = !paused;
      writeBool(KEY_PAUSED, paused);
      if (!paused) pausedCount = 0;
      syncControls();
    });
  }
  if (agentsBtn) {
    agentsBtn.addEventListener('click', function () {
      muteAgents = !muteAgents;
      writeBool(KEY_MUTE_AGENTS, muteAgents);
      syncControls();
    });
  }
  if (refreshBtn) {
    refreshBtn.addEventListener('click', refreshTiles);
  }

  document.addEventListener('visibilitychange', function () {
    if (document.hidden) return;
    if (awaySummary.count > 0 && !paused) {
      var boardNames = Object.keys(awaySummary.boards).map(function (id) { return awaySummary.boards[id]; }).filter(Boolean);
      var cnt = awaySummary.count;
      awaySummary = { count: 0, boards: {} };
      var where = '';
      if (boardNames.length === 1) where = ' on ' + boardNames[0];
      else if (boardNames.length > 1) {
        where = ' across ' + boardNames.slice(0, 3).join(', ') + (boardNames.length > 3 ? ' +' + (boardNames.length - 3) + ' more' : '');
      }
      enqueueEntry({
        kind: 'away',
        verb: cnt + ' ' + (cnt === 1 ? 'update' : 'updates') + where,
        at: new Date().toISOString()
      }, true);
    } else {
      awaySummary = { count: 0, boards: {} };
    }
    if ((needsRefresh || staleCount > 0) && !isDragging()) {
      clearTimeout(refreshTimer);
      refreshTimer = null;
      firstQueuedAt = 0;
      var sc = pendingScope || 'all';
      pendingScope = '';
      runRefresh(sc);
    }
  });

  document.addEventListener('dragend', function () {
    setTimeout(function () {
      if (!isDragging() && !document.hidden && (needsRefresh || pendingScope)) {
        clearTimeout(refreshTimer);
        refreshTimer = null;
        firstQueuedAt = 0;
        var sc = pendingScope || 'boards';
        pendingScope = '';
        runRefresh(sc);
      }
    }, 0);
  });

  // ---- Transport Wiring ----
  if (mode === 'auth' && projectId && window.WeaveLive) {
    window.WeaveLive.setProject(projectId);
    window.WeaveLive.on('project.activity', handleIncoming);
    window.WeaveLive.on('project.sync', handleSync);
    window.WeaveLive.on('open', function () { connected = true; syncControls(); });
    window.WeaveLive.on('reconnect', function () {
      connected = true;
      syncControls();
      scheduleRefresh('all');
    });
    window.WeaveLive.on('disconnect', function () { connected = false; syncControls(); });
    window.addEventListener('pagehide', function () { window.WeaveLive.setProject(''); });
  } else if (mode === 'public' && liveUrl && window.EventSource) {
    startPublicTransport(liveUrl);
  }

  function startPublicTransport(url) {
    var pubES = null;
    var retryTimer = null;
    var parkTimer = null;
    var pubParked = false;
    var pubNeedSyncOnOpen = false;
    var failures = 0;

    function closePub() {
      if (pubES) { pubES.close(); pubES = null; }
    }
    function connectPub() {
      if (revoked || pubParked) return;
      clearTimeout(retryTimer); retryTimer = null;
      closePub();
      var src = pubES = new EventSource(url);
      src.onopen = function () {
        if (src !== pubES) return;
        connected = true; failures = 0; syncControls();
        if (pubNeedSyncOnOpen) {
          pubNeedSyncOnOpen = false;
          scheduleRefresh('boards');
        }
      };
      src.addEventListener('project.activity', handleIncoming);
      src.addEventListener('project.sync', function () { scheduleRefresh('boards'); });
      src.addEventListener('revoked', function () {
        revoked = true; connected = false;
        closePub();
        clearTimeout(retryTimer);
        syncControls();
      });
      src.onerror = function () {
        if (src !== pubES || revoked) return;
        pubNeedSyncOnOpen = true;
        connected = false; syncControls();
        if (src.readyState === 2) {
          closePub();
          failures++;
          if (failures >= 4) { revoked = true; syncControls(); return; }
          var d = Math.min(60000, 3000 * Math.pow(2, failures - 1));
          retryTimer = setTimeout(connectPub, d);
        }
      };
    }

    document.addEventListener('visibilitychange', function () {
      if (revoked) return;
      if (document.hidden) {
        clearTimeout(parkTimer);
        parkTimer = setTimeout(function () {
          if (!document.hidden) return;
          pubParked = true;
          pubNeedSyncOnOpen = true;
          closePub();
        }, PUBLIC_PARK_MS);
      } else {
        clearTimeout(parkTimer);
        if (pubParked) { pubParked = false; connectPub(); }
      }
    });
    window.addEventListener('pagehide', closePub);
    connectPub();
  }

  syncControls();
})();
