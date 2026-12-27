(function () {
  var root = document.documentElement;
  function getTheme() {
    try { return localStorage.getItem('weave-theme') || 'system'; } catch (_) { return 'system'; }
  }
  function applyTheme(mode) {
    if (mode === 'light' || mode === 'dark') root.setAttribute('data-theme', mode);
    else root.removeAttribute('data-theme');
    document.querySelectorAll('[data-theme-set]').forEach(function (b) {
      b.setAttribute('aria-pressed', String(b.dataset.themeSet === mode));
    });
  }
  applyTheme(getTheme());
  document.addEventListener('click', function (e) {
    var b = e.target.closest && e.target.closest('[data-theme-set]');
    if (!b) return;
    var mode = b.dataset.themeSet || 'system';
    try { localStorage.setItem('weave-theme', mode); } catch (_) {}
    applyTheme(mode);
  });

  var form = document.querySelector('[data-pi-form]');
  if (form) {
    form.addEventListener('submit', function () {
      var btn = form.querySelector('[data-pi-submit]');
      if (btn) {
        btn.disabled = true;
        btn.textContent = 'Submitting...';
      }
    });
  }
})();
