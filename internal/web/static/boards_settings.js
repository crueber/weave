// Board settings: section navigation (deep-linkable), member combobox, copy link,
// delete confirmation and label drag handles. All handlers are delegated so they
// survive htmx section swaps.
(function () {
  if (window._bsInit) return; window._bsInit = true;
  const root = () => document.querySelector('.boards-settings');
  const ids = r => [...r.querySelectorAll('.bs-nav a[data-section]')].map(a => a.dataset.section);
  const absLinks = () => root()?.querySelectorAll('[data-link]').forEach(i => { if (i.value.startsWith('/')) i.value = location.origin + i.value; });

  function syncPanels(r) {
    r = r || root(); if (!r) return;
    const id = r.dataset.active;
    r.querySelectorAll('.bs-panel').forEach(p => p.classList.toggle('is-active', p.dataset.panel === id || p.id === 'set-' + id));
  }
  function show(id, push) {
    const r = root(); if (!r) return;
    if (!ids(r).includes(id)) id = ids(r)[0];
    r.dataset.active = id;
    syncPanels(r);
    r.querySelectorAll('.bs-nav a').forEach(a => a.dataset.section === id ? a.setAttribute('aria-current', 'true') : a.removeAttribute('aria-current'));
    if (push) { const u = new URL(location.href); u.searchParams.set('section', id); u.hash = id; history.replaceState(null, '', u); }
  }
  function fromURL() {
    const q = new URLSearchParams(location.search).get('section');
    return q || location.hash.slice(1) || (root() && root().dataset.active) || 'general';
  }
  function init() {
    if (!root()) return;
    document.documentElement.classList.add('js-ready');
    show(fromURL(), false); absLinks();
  }
  init();
  window.addEventListener('hashchange', () => show(fromURL(), false));
  document.addEventListener('htmx:afterSwap', () => syncPanels());
  document.addEventListener('htmx:afterSettle', () => {
    syncPanels();
    absLinks();
    document.querySelectorAll('.bs-saved').forEach(m => {
      if (m.dataset.fading) return;
      m.dataset.fading = '1';
      setTimeout(() => m.remove(), 2500);
    });
  });

  document.addEventListener('click', e => {
    const a = e.target.closest?.('.bs-nav a[data-section]');
    if (a) { e.preventDefault(); show(a.dataset.section, true); return; }
    document.querySelectorAll('.bs-pop[open]').forEach(d => { if (!d.contains(e.target)) d.open = false; });
    document.querySelectorAll('[data-combo]').forEach(c => { if (!c.contains(e.target)) closeCombo(c); });
    document.querySelectorAll('[data-proj-pick]').forEach(f => { if (!f.contains(e.target)) { const p = projParts(f); if (p) closeProj(p); } });
  });
  // keep .bs-pop pickers mutually exclusive and update add-label summary previews cleanly
  document.addEventListener('toggle', e => {
    const d = e.target; if (!d || !d.classList?.contains('bs-pop') || !d.open) return;
    document.querySelectorAll('.bs-pop[open]').forEach(other => { if (other !== d) other.open = false; });
  }, true);
  document.addEventListener('change', e => {
    const inp = e.target; const add = inp.closest?.('.bs-add-label'); if (!add) return;
    const pop = inp.closest('.bs-pop'); if (!pop) return;
    const sum = pop.querySelector('summary'); if (!sum) return;
    if (inp.name === 'color') {
      const hex = inp.dataset.swatchHex || '';
      sum.classList.toggle('bs-swatch-none', !hex);
      if (hex) sum.style.background = hex; else sum.style.removeProperty('background');
    } else if (inp.name === 'pattern') {
      const slug = inp.dataset.patSlug || '';
      sum.classList.toggle('is-none', !slug);
      if (slug) sum.setAttribute('data-label-pattern', slug); else sum.removeAttribute('data-label-pattern');
    } else if (inp.name === 'icon') {
      const slug = inp.dataset.icoSlug || '';
      sum.classList.toggle('is-none', !slug);
      sum.textContent = '';
      if (/^[a-z0-9-]+$/.test(slug)) {
        const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
        svg.setAttribute('class', 'ico');
        svg.setAttribute('aria-hidden', 'true');
        const use = document.createElementNS('http://www.w3.org/2000/svg', 'use');
        use.setAttribute('href', '#li-' + slug);
        svg.appendChild(use);
        sum.appendChild(svg);
      } else {
        const sp = document.createElement('span');
        sp.setAttribute('aria-hidden', 'true');
        sp.textContent = '○';
        sum.appendChild(sp);
      }
    }
    pop.open = false;
  });
  document.addEventListener('keydown', e => {
    if (e.key === 'Escape') document.querySelectorAll('.bs-pop[open]').forEach(d => { d.open = false; d.querySelector('summary').focus(); });
  });

  // delete confirmation: type the board name
  document.addEventListener('input', e => {
    const i = e.target.closest?.('[data-del-in]'); if (!i) return;
    const box = i.closest('.bs-delete'); box.querySelector('[data-del]').disabled = i.value.trim() !== box.dataset.name;
  });

  // drag handle: only the grip makes the row draggable (keeps inputs selectable)
  document.addEventListener('pointerdown', e => { const g = e.target.closest?.('.bs-grip'); const row = g?.closest('.bs-label, .bs-cfield'); if (row) row.draggable = true; });
  const undrag = () => document.querySelectorAll('.bs-label[draggable], .bs-cfield[draggable]').forEach(l => { if (!l.classList.contains('dragging')) l.draggable = false; });
  document.addEventListener('dragend', () => document.querySelectorAll('.bs-label[draggable], .bs-cfield[draggable]').forEach(l => l.draggable = false));
  document.addEventListener('pointerup', () => setTimeout(undrag, 0));

  // custom field type selector: show/enable options input only when type is "select"
  document.addEventListener('change', e => {
    const sel = e.target.closest?.('.bs-cfield select[name="type"], .bs-add-cfield select[name="type"]');
    if (!sel) return;
    const optsInput = sel.closest('form')?.querySelector('input[name="options"]');
    if (!optsInput) return;
    const isSel = sel.value === 'select';
    optsInput.hidden = !isSel;
    optsInput.disabled = !isSel;
    if (isSel && !optsInput.value.trim()) optsInput.focus();
  });

  // ---- member combobox ----
  const opts = c => [...c.querySelectorAll('li[role=option]')];
  function closeCombo(c) { c.querySelector('ul').hidden = true; c.querySelector('[role=combobox]').setAttribute('aria-expanded', 'false'); }
  function filter(c) {
    const q = c.querySelector('[role=combobox]').value.trim().toLowerCase(); let n = 0, first = null;
    opts(c).forEach(o => { const ok = !q || o.textContent.toLowerCase().includes(q); o.hidden = !ok; o.removeAttribute('aria-selected'); if (ok) { n++; first = first || o; } });
    c.querySelector('.bs-empty').hidden = n > 0;
    c.querySelector('ul').hidden = false; c.querySelector('[role=combobox]').setAttribute('aria-expanded', 'true');
    return first;
  }
  function pick(c, o) {
    const f = c.closest('form');
    c.querySelector('[name=userId]').value = o.dataset.user || ''; const g = c.querySelector('[name=groupId]'); if (g) g.value = o.dataset.group || '';
    c.querySelector('[role=combobox]').value = o.dataset.label; closeCombo(c); f.querySelector('[data-add]').disabled = false;
    (f.querySelector('select[name=role]') || f.querySelector('[data-add]')).focus(); // user-only pickers (project managers) have no role
  }
  document.addEventListener('input', e => {
    const inp = e.target.closest?.('[data-combo] [role=combobox]'); if (!inp) return;
    const c = inp.closest('[data-combo]');
    c.querySelector('[name=userId]').value = ''; const g = c.querySelector('[name=groupId]'); if (g) g.value = ''; c.closest('form').querySelector('[data-add]').disabled = true;
    const f = filter(c); if (f) f.setAttribute('aria-selected', 'true');
  });
  document.addEventListener('focusin', e => {
    const inp = e.target.closest?.('[data-combo] [role=combobox]'); if (!inp) return;
    const c = inp.closest('[data-combo]');
    if (!c.querySelector('[name=userId]').value && !c.querySelector('[name=groupId]')?.value) filter(c);
  });
  document.addEventListener('keydown', e => {
    const inp = e.target.closest?.('[data-combo] [role=combobox]'); if (!inp) return;
    const c = inp.closest('[data-combo]'); const vis = opts(c).filter(o => !o.hidden); const cur = vis.findIndex(o => o.getAttribute('aria-selected') === 'true');
    if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
      e.preventDefault(); if (c.querySelector('ul').hidden) filter(c);
      const n = e.key === 'ArrowDown' ? Math.min(vis.length - 1, cur + 1) : Math.max(0, cur - 1);
      vis.forEach(o => o.removeAttribute('aria-selected')); if (vis[n]) { vis[n].setAttribute('aria-selected', 'true'); vis[n].scrollIntoView({ block: 'nearest' }); }
    } else if (e.key === 'Enter' && !c.querySelector('ul').hidden) { e.preventDefault(); const t = vis[cur] || vis[0]; if (t) pick(c, t); }
    else if (e.key === 'Escape') closeCombo(c);
  });
  document.addEventListener('mousedown', e => { const o = e.target.closest?.('[data-combo] li[role=option]'); if (o) { e.preventDefault(); pick(o.closest('[data-combo]'), o); } });

  // ---- destination project combobox (server-backed autocomplete, matching card links) ----
  let projTimer = null, projSeq = 0;
  function projParts(el) {
    const f = el.closest?.('[data-proj-pick]'); if (!f) return null;
    return {
      f, input: f.querySelector('[data-proj-q]'), list: f.querySelector('[role=listbox]'),
      target: f.querySelector('input[name=projectId]'), submit: f.querySelector('[data-proj-submit]'),
      pub: f.querySelector('[data-proj-pub]'), status: f.querySelector('[data-proj-status]')
    };
  }
  const projOpts = p => [...p.list.querySelectorAll('li[role=option]')];
  function closeProj(p) {
    p.list.hidden = true;
    p.input.setAttribute('aria-expanded', 'false');
    p.input.removeAttribute('aria-activedescendant');
  }
  function setProjActive(p, i) {
    const os = projOpts(p);
    os.forEach((o, j) => o.setAttribute('aria-selected', j === i ? 'true' : 'false'));
    if (i >= 0 && os[i]) {
      p.input.setAttribute('aria-activedescendant', os[i].id);
      os[i].scrollIntoView({ block: 'nearest' });
    } else p.input.removeAttribute('aria-activedescendant');
  }
  function projActiveIdx(p) { return projOpts(p).findIndex(o => o.getAttribute('aria-selected') === 'true'); }
  function searchProj(p) {
    const mine = ++projSeq;
    const url = p.f.dataset.src + '?q=' + encodeURIComponent(p.input.value);
    fetch(url, { headers: { 'HX-Request': 'true' }, credentials: 'same-origin' })
      .then(r => r.ok ? r.text() : '')
      .then(html => {
        if (mine !== projSeq || !document.contains(p.list)) return;
        p.list.innerHTML = html;
        const n = projOpts(p).length;
        p.list.hidden = false;
        p.input.setAttribute('aria-expanded', 'true');
        setProjActive(p, n ? 0 : -1);
        if (p.status) p.status.textContent = n ? n + (n === 1 ? ' project' : ' projects') + ' found' : 'No matching projects';
      }).catch(() => {});
  }
  function pickProj(p, opt) {
    if (!opt || !opt.dataset.project) return;
    p.target.value = opt.dataset.project;
    p.input.value = opt.dataset.label || '';
    if (p.submit) p.submit.disabled = false;
    if (p.pub) p.pub.hidden = opt.dataset.public !== '1';
    closeProj(p);
    if (p.submit) p.submit.focus();
  }
  document.addEventListener('input', e => {
    const inp = e.target.closest?.('[data-proj-q]'); if (!inp) return;
    const p = projParts(inp); if (!p) return;
    p.target.value = '';
    if (p.submit) p.submit.disabled = true;
    if (p.pub) p.pub.hidden = true;
    clearTimeout(projTimer);
    projTimer = setTimeout(() => searchProj(p), 200);
  });
  document.addEventListener('focusin', e => {
    const inp = e.target.closest?.('[data-proj-q]'); if (!inp) return;
    const p = projParts(inp); if (!p) return;
    if (!p.target.value && p.list.hidden) searchProj(p);
  });
  document.addEventListener('keydown', e => {
    const inp = e.target.closest?.('[data-proj-q]'); if (!inp) return;
    const p = projParts(inp); if (!p) return;
    const os = projOpts(p), n = os.length, i = projActiveIdx(p);
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      if (p.list.hidden) { searchProj(p); return; }
      if (n) setProjActive(p, (i + 1) % n);
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      if (n) setProjActive(p, i <= 0 ? n - 1 : i - 1);
    } else if (e.key === 'Enter') {
      if (!p.list.hidden) { e.preventDefault(); if (i >= 0 && os[i]) pickProj(p, os[i]); }
      else if (!p.target.value) { e.preventDefault(); searchProj(p); }
    } else if (e.key === 'Escape' && !p.list.hidden) {
      e.preventDefault();
      closeProj(p);
    }
  });
  document.addEventListener('mousedown', e => {
    const opt = e.target.closest?.('[data-proj-pick] li[role=option]');
    if (!opt) return;
    e.preventDefault();
    const p = projParts(opt); if (p) pickProj(p, opt);
  });
})();
