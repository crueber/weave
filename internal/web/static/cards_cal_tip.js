// Calendar rich hover card (board calendar, project calendar, public project calendar).
// Single viewport-clamped tooltip driven by server-formatted data-tip-* attributes (zero fetches, strict CSP).
(function () {
  if (window.__calTipInit) return;
  window.__calTipInit = true;
  var W = window.Weave;
  var HEX = /^#[0-9a-fA-F]{6}$/;

  var tip = null;
  var active = null;
  var showTimer = 0;
  var hideTimer = 0;
  var closedAt = 0;

  function ensureTip() {
    if (tip && document.contains(tip)) return tip;
    tip = document.getElementById('cal-tip');
    if (!tip) {
      tip = document.createElement('div');
      tip.id = 'cal-tip';
      tip.className = 'cal-tip';
      tip.setAttribute('role', 'tooltip');
      tip.hidden = true;
      document.body.appendChild(tip);
    }
    return tip;
  }

  function restoreTitle(el) {
    if (el && el._calSavedTitle !== undefined) {
      el.setAttribute('title', el._calSavedTitle);
      delete el._calSavedTitle;
    }
  }

  function suppressTitle(el) {
    if (el && el._calSavedTitle === undefined && el.hasAttribute('title')) {
      el._calSavedTitle = el.getAttribute('title');
      el.removeAttribute('title');
    }
  }

  function clearTimers() {
    if (showTimer) { clearTimeout(showTimer); showTimer = 0; }
    if (hideTimer) { clearTimeout(hideTimer); hideTimer = 0; }
  }

  function hide(immediate) {
    if (showTimer) { clearTimeout(showTimer); showTimer = 0; }
    var doHide = function () {
      hideTimer = 0;
      if (active) {
        if (active.getAttribute('aria-describedby') === 'cal-tip') {
          active.removeAttribute('aria-describedby');
        }
        restoreTitle(active);
        active = null;
      }
      if (tip && !tip.hidden) {
        tip.hidden = true;
        closedAt = Date.now();
      }
    };
    if (immediate) {
      if (hideTimer) { clearTimeout(hideTimer); hideTimer = 0; }
      doHide();
      return;
    }
    if (hideTimer) clearTimeout(hideTimer);
    hideTimer = setTimeout(doHide, 80);
  }

  function buildRow(label, value, deltaText, deltaTone) {
    var row = document.createElement('div');
    row.className = 'cal-tip-row';
    var lbl = document.createElement('span');
    lbl.className = 'cal-tip-lbl';
    lbl.textContent = label;
    var val = document.createElement('span');
    val.className = 'cal-tip-val';
    val.textContent = value;
    row.appendChild(lbl);
    row.appendChild(val);
    if (deltaText) {
      var pill = document.createElement('span');
      pill.className = 'cal-delta is-' + (deltaTone || 'none');
      pill.textContent = deltaText;
      row.appendChild(pill);
    }
    return row;
  }

  function render(el) {
    var box = ensureTip();
    while (box.firstChild) box.removeChild(box.firstChild);

    var d = el.dataset;
    var board = d.tipBoard || '';
    var status = d.tipStatus || '';
    var title = d.tipTitle || '';
    var start = d.tipStart || '';
    var due = d.tipDue || '';
    var closed = d.tipClosed || '';
    var delta = d.tipDelta || '';
    var tone = d.tipTone || 'none';

    if (board) {
      var top = document.createElement('div');
      top.className = 'cal-tip-top';
      var bWrap = document.createElement('span');
      bWrap.className = 'cal-tip-board';
      var dot = document.createElement('i');
      dot.className = 'cal-tip-bdot';
      dot.setAttribute('aria-hidden', 'true');
      if (d.tipColor && HEX.test(d.tipColor)) {
        dot.style.backgroundColor = d.tipColor;
      }
      var bn = document.createElement('span');
      bn.textContent = board;
      bWrap.appendChild(dot);
      bWrap.appendChild(bn);
      top.appendChild(bWrap);
      box.appendChild(top);
    }

    // The status pill floats inside the title so the text flows around it instead of starting
    // below an otherwise empty header row (board calendars have no board badge above).
    var h = document.createElement('div');
    h.className = 'cal-tip-title';
    if (status) {
      var st = document.createElement('span');
      st.className = 'cal-tip-status is-' + status.toLowerCase();
      st.textContent = status;
      h.appendChild(st);
    }
    h.appendChild(document.createTextNode(title));
    box.appendChild(h);

    var dates = document.createElement('div');
    dates.className = 'cal-tip-dates';
    if (start) {
      dates.appendChild(buildRow('Starts', start, '', ''));
    }
    if (closed) {
      if (due) {
        dates.appendChild(buildRow('Due', due, '', ''));
      }
      dates.appendChild(buildRow('Closed', closed, delta, tone));
    } else if (due) {
      dates.appendChild(buildRow('Due', due, delta, tone));
    } else if (delta && !start) {
      var empty = document.createElement('div');
      empty.className = 'cal-tip-empty';
      empty.textContent = delta;
      dates.appendChild(empty);
    }
    if (dates.childNodes.length) {
      box.appendChild(dates);
    }

    box.hidden = false;
    if (W && W.place) {
      W.place(box, el, { align: 'left', sheet: false });
    }
  }

  function show(el, immediate) {
    if (!el || !document.contains(el)) return;
    if (hideTimer) { clearTimeout(hideTimer); hideTimer = 0; }
    if (active && active !== el) {
      if (active.getAttribute('aria-describedby') === 'cal-tip') {
        active.removeAttribute('aria-describedby');
      }
      restoreTitle(active);
    }
    suppressTitle(el);
    var warm = (tip && !tip.hidden) || (Date.now() - closedAt < 200);
    var delay = (immediate || warm) ? 0 : 180;
    if (showTimer) { clearTimeout(showTimer); showTimer = 0; }
    var open = function () {
      showTimer = 0;
      if (!document.contains(el)) return;
      active = el;
      el.setAttribute('aria-describedby', 'cal-tip');
      render(el);
    };
    if (delay === 0) open();
    else showTimer = setTimeout(open, delay);
  }

  function chipOf(target) {
    return target && target.closest ? target.closest('[data-cal-tip]') : null;
  }

  document.addEventListener('pointerover', function (e) {
    if (e.pointerType === 'touch') return;
    var el = chipOf(e.target);
    if (!el || el === active) return;
    show(el, false);
  });

  document.addEventListener('pointerout', function (e) {
    if (e.pointerType === 'touch') return;
    var el = chipOf(e.target);
    if (!el) return;
    if (e.relatedTarget && el.contains(e.relatedTarget)) return;
    hide(false);
  });

  document.addEventListener('focusin', function (e) {
    var el = chipOf(e.target);
    if (!el) return;
    var vis = false;
    try { vis = el.matches(':focus-visible'); } catch (_) { vis = true; }
    if (!vis) return;
    show(el, true);
  });

  document.addEventListener('focusout', function (e) {
    var el = chipOf(e.target);
    if (el && el === active) hide(true);
  });

  document.addEventListener('pointerdown', function () { hide(true); }, true);
  document.addEventListener('dragstart', function () { hide(true); }, true);
  document.addEventListener('click', function () { hide(true); }, true);
  document.addEventListener('scroll', function () {
    if (active || showTimer || (tip && !tip.hidden)) hide(true);
  }, true);
  document.addEventListener('keydown', function (e) {
    if (e.key === 'Escape' && (active || showTimer)) hide(true);
  });
  document.body.addEventListener('htmx:beforeSwap', function (e) {
    var t = e.detail && e.detail.target;
    if (!t || t.id === 'cards-cal' || t.id === 'modal' || (t.querySelector && t.querySelector('#cards-cal'))) {
      clearTimers();
      hide(true);
    }
  });
  document.body.addEventListener('htmx:afterSettle', function () {
    if (active && !document.contains(active)) {
      clearTimers();
      hide(true);
    }
  });
})();
