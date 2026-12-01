// Card sheet > Links: the "find a card" combobox (WAI-ARIA combobox with a listbox popup).
// Delegated listeners only; the server renders the options (GET .../link-candidates) and the form posts the choice.
(function () {
  if (window._xLinksInit) return;
  window._xLinksInit = true;
  var timer = null, seq = 0;

  function parts(el) {
    var f = el.closest('[data-link-add]');
    if (!f) return null;
    return { f: f, input: f.querySelector('[data-link-q]'), list: f.querySelector('[role=listbox]'),
      target: f.querySelector('input[name=targetId]'), status: f.querySelector('[data-link-status]') };
  }
  function isQ(el) { return el && el.matches && el.matches('[data-link-q]'); }
  function options(p) { return Array.prototype.slice.call(p.list.querySelectorAll('[role=option]')); }
  function setActive(p, i) {
    var os = options(p);
    os.forEach(function (o, j) { o.setAttribute('aria-selected', j === i ? 'true' : 'false'); });
    if (i >= 0 && os[i]) {
      p.input.setAttribute('aria-activedescendant', os[i].id);
      os[i].scrollIntoView({ block: 'nearest' });
    } else p.input.removeAttribute('aria-activedescendant');
  }
  function activeIndex(p) {
    return options(p).findIndex(function (o) { return o.getAttribute('aria-selected') === 'true'; });
  }
  function close(p) {
    p.list.hidden = true;
    p.input.setAttribute('aria-expanded', 'false');
    p.input.removeAttribute('aria-activedescendant');
  }
  function open(p) { p.list.hidden = false; p.input.setAttribute('aria-expanded', 'true'); }
  function search(p) {
    var mine = ++seq;
    var url = p.f.dataset.src + '?q=' + encodeURIComponent(p.input.value) + '&board=' + encodeURIComponent(p.f.dataset.board || '');
    fetch(url, { headers: { 'HX-Request': 'true' }, credentials: 'same-origin' }).then(function (r) { return r.ok ? r.text() : ''; }).then(function (html) {
      if (mine !== seq || !document.contains(p.list)) return;
      p.list.innerHTML = html;
      var n = options(p).length;
      open(p);
      setActive(p, n ? 0 : -1);
      if (p.status) p.status.textContent = n ? n + (n === 1 ? ' card' : ' cards') + ' found' : 'No matching cards';
    }).catch(function () {});
  }
  function choose(p, opt) {
    if (!opt || !opt.dataset.id) return;
    p.target.value = opt.dataset.id;
    close(p);
    if (window.htmx) window.htmx.trigger(p.f, 'submit');
    else p.f.requestSubmit();
  }

  document.addEventListener('input', function (e) {
    var p = isQ(e.target) ? parts(e.target) : null;
    if (!p) return;
    clearTimeout(timer);
    timer = setTimeout(function () { search(p); }, 200);
  });
  document.addEventListener('focusin', function (e) {
    var p = isQ(e.target) ? parts(e.target) : null;
    if (p && p.list.hidden && !p.input.value) search(p);
  });
  document.addEventListener('keydown', function (e) {
    var p = isQ(e.target) ? parts(e.target) : null;
    if (!p) return;
    var n = options(p).length, i = activeIndex(p);
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      if (p.list.hidden) { search(p); return; }
      if (n) setActive(p, (i + 1) % n);
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      if (n) setActive(p, i <= 0 ? n - 1 : i - 1);
    } else if (e.key === 'Enter') {
      e.preventDefault();
      if (!p.list.hidden && i >= 0) choose(p, options(p)[i]);
    } else if (e.key === 'Escape') {
      if (!p.list.hidden) { e.preventDefault(); e.stopPropagation(); close(p); }
    } else e.stopPropagation(); // typing must not trigger the sheet's single-key shortcuts
  }, true);
  document.addEventListener('mousedown', function (e) {
    var opt = e.target.closest && e.target.closest('.x-combo-opt');
    if (opt) { e.preventDefault(); var p = parts(opt); if (p) choose(p, opt); return; }
    document.querySelectorAll('[data-link-add] [role=listbox]:not([hidden])').forEach(function (l) {
      if (!l.closest('.x-combo').contains(e.target)) {
        l.hidden = true;
        var inp = l.closest('[data-link-add]').querySelector('[data-link-q]');
        if (inp) inp.setAttribute('aria-expanded', 'false');
      }
    });
  });
})();
