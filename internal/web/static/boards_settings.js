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
  // searchable categorized label icon picker (shared popover inside #set-labels)
  let icoTrigger = null;
  const getIcoPicker = () => document.getElementById('bs-ico-picker');
  const setTriggerPreview = (btn, val, kind, glyph) => {
    btn.classList.toggle('is-none', !val);
    btn.setAttribute('aria-label', val ? 'Icon: ' + val : 'Choose icon');
    btn.setAttribute('title', val ? 'Icon: ' + val : 'Icon');
    btn.textContent = '';
    if (kind === 'svg' && /^[a-z0-9-]+$/.test(val)) {
      const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
      svg.setAttribute('class', 'ico');
      svg.setAttribute('aria-hidden', 'true');
      const use = document.createElementNS('http://www.w3.org/2000/svg', 'use');
      use.setAttribute('href', '#li-' + val);
      svg.appendChild(use);
      btn.appendChild(svg);
    } else if (kind === 'sym' && glyph) {
      const sp = document.createElement('span');
      sp.setAttribute('class', 'lab-sym');
      sp.setAttribute('aria-hidden', 'true');
      sp.textContent = glyph;
      btn.appendChild(sp);
    } else {
      const sp = document.createElement('span');
      sp.setAttribute('aria-hidden', 'true');
      sp.textContent = '○';
      btn.appendChild(sp);
    }
  };
  const filterIcoPicker = picker => {
    if (!picker) return;
    const search = picker.querySelector('[data-ico-search]');
    const activeTab = picker.querySelector('[data-ico-tab].is-active')?.dataset.icoTab || 'all';
    const terms = (search?.value || '').trim().toLowerCase().split(/\s+/).filter(Boolean);
    let totalShown = 0;
    picker.querySelectorAll('[data-ico-cat]').forEach(group => {
      const catOK = activeTab === 'all' || group.dataset.icoCat === activeTab;
      let groupShown = 0;
      group.querySelectorAll('[data-ico-pick]').forEach(opt => {
        const hay = (opt.dataset.icoQ || '').toLowerCase();
        const show = catOK && terms.every(t => hay.includes(t));
        opt.hidden = !show;
        if (show) groupShown++;
      });
      group.hidden = groupShown === 0;
      totalShown += groupShown;
    });
    const empty = picker.querySelector('[data-ico-empty]');
    if (empty) empty.hidden = totalShown > 0;
  };
  const placeIcoPicker = (picker, trigger) => {
    if (!picker || !trigger || !trigger.isConnected) return;
    const r = trigger.getBoundingClientRect();
    const vw = window.innerWidth, vh = window.innerHeight;
    const pw = picker.offsetWidth || 360;
    const ph = picker.offsetHeight || 360;
    const topMin = Math.max(8, Math.ceil((document.querySelector('.topbar')?.getBoundingClientRect().bottom || 56) + 8));
    const left = Math.max(8, Math.min(r.left, vw - pw - 8));
    let top = r.bottom + 6;
    if (top + ph > vh - 8 && r.top - 6 - ph >= topMin) top = r.top - 6 - ph;
    else top = Math.max(topMin, Math.min(top, vh - ph - 8));
    picker.style.left = left + 'px';
    picker.style.top = top + 'px';
  };
  const closeIcoPicker = restoreFocus => {
    const picker = getIcoPicker();
    if (picker && !picker.hidden) picker.hidden = true;
    if (icoTrigger) {
      icoTrigger.setAttribute('aria-expanded', 'false');
      if (restoreFocus && icoTrigger.isConnected) icoTrigger.focus();
    }
    icoTrigger = null;
  };
  const openIcoPicker = trigger => {
    const picker = getIcoPicker();
    if (!picker) return;
    if (icoTrigger === trigger && !picker.hidden) { closeIcoPicker(false); return; }
    document.querySelectorAll('.bs-pop[open]').forEach(d => { d.open = false; });
    if (icoTrigger) icoTrigger.setAttribute('aria-expanded', 'false');
    icoTrigger = trigger;
    trigger.setAttribute('aria-expanded', 'true');
    const cur = trigger.closest('[data-ico-field]')?.querySelector('input[name="icon"]')?.value || '';
    picker.querySelectorAll('[data-ico-pick]').forEach(b => {
      const on = b.dataset.icoPick !== '' && b.dataset.icoPick === cur;
      b.classList.toggle('is-selected', on);
      b.setAttribute('aria-pressed', on ? 'true' : 'false');
    });
    const search = picker.querySelector('[data-ico-search]');
    if (search) search.value = '';
    picker.querySelectorAll('[data-ico-tab]').forEach(t => {
      const on = t.dataset.icoTab === 'all';
      t.classList.toggle('is-active', on);
      t.setAttribute('aria-pressed', on ? 'true' : 'false');
    });
    filterIcoPicker(picker);
    picker.hidden = false;
    placeIcoPicker(picker, trigger);
    if (search) search.focus();
  };

  document.addEventListener('htmx:afterSwap', () => {
    syncPanels();
    if (!icoTrigger || !icoTrigger.isConnected) closeIcoPicker(false);
  });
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
    if (a) { closeIcoPicker(false); e.preventDefault(); show(a.dataset.section, true); return; }
    const trig = e.target.closest?.('[data-ico-trigger]');
    if (trig) { e.preventDefault(); openIcoPicker(trig); return; }
    const tab = e.target.closest?.('[data-ico-tab]');
    if (tab) {
      const picker = getIcoPicker();
      picker?.querySelectorAll('[data-ico-tab]').forEach(t => {
        const on = t === tab;
        t.classList.toggle('is-active', on);
        t.setAttribute('aria-pressed', on ? 'true' : 'false');
      });
      filterIcoPicker(picker);
      return;
    }
    const pick = e.target.closest?.('[data-ico-pick]');
    if (pick && icoTrigger) {
      const field = icoTrigger.closest('[data-ico-field]');
      const inp = field?.querySelector('input[name="icon"]');
      const val = pick.dataset.icoPick || '';
      const kind = pick.dataset.icoKind || 'none';
      const glyph = pick.dataset.icoGlyph || '';
      setTriggerPreview(icoTrigger, val, kind, glyph);
      const triggerRef = icoTrigger;
      closeIcoPicker(false);
      if (inp) {
        inp.value = val;
        inp.dispatchEvent(new Event('change', { bubbles: true }));
      }
      if (triggerRef.isConnected) triggerRef.focus();
      return;
    }
    const picker = getIcoPicker();
    if (picker && !picker.hidden && !picker.contains(e.target)) closeIcoPicker(false);
    document.querySelectorAll('.bs-pop[open]').forEach(d => { if (!d.contains(e.target)) d.open = false; });
    document.querySelectorAll('[data-combo]').forEach(c => { if (!c.contains(e.target)) closeCombo(c); });
    document.querySelectorAll('[data-proj-pick]').forEach(f => { if (!f.contains(e.target)) { const p = projParts(f); if (p) closeProj(p); } });
  });
  // keep .bs-pop pickers mutually exclusive and update add-label summary previews cleanly
  document.addEventListener('toggle', e => {
    const d = e.target; if (!d || !d.classList?.contains('bs-pop') || !d.open) return;
    closeIcoPicker(false);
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
    }
    pop.open = false;
  });
  document.addEventListener('keydown', e => {
    if (e.key === 'Escape') {
      closeIcoPicker(true);
      document.querySelectorAll('.bs-pop[open]').forEach(d => { d.open = false; d.querySelector('summary').focus(); });
    }
  });
  window.addEventListener('resize', () => { const p = getIcoPicker(); if (p && !p.hidden && icoTrigger) placeIcoPicker(p, icoTrigger); });
  window.addEventListener('scroll', () => { const p = getIcoPicker(); if (p && !p.hidden && icoTrigger) placeIcoPicker(p, icoTrigger); }, true);

  // delete confirmation: type the board name & label icon live search
  document.addEventListener('input', e => {
    const search = e.target.closest?.('[data-ico-search]');
    if (search) { filterIcoPicker(search.closest('#bs-ico-picker')); return; }
    const i = e.target.closest?.('[data-del-in]'); if (!i) return;
    const box = i.closest('.bs-delete'); box.querySelector('[data-del]').disabled = i.value.trim() !== box.dataset.name;
  });
  document.addEventListener('search', e => {
    const search = e.target.closest?.('[data-ico-search]');
    if (search) filterIcoPicker(search.closest('#bs-ico-picker'));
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
