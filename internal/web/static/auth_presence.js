// Presence heartbeat: reports online/idle/away to the server every 90s while the tab is visible.
(function () {
  if (window.__weavePresence) return; window.__weavePresence = true;
  var last = Date.now(), state = '';
  ['mousemove', 'keydown', 'pointerdown', 'scroll', 'touchstart'].forEach(function (ev) {
    addEventListener(ev, function () { last = Date.now(); }, { passive: true });
  });
  function current() { return document.hidden ? 'away' : (Date.now() - last > 5 * 60 * 1000 ? 'idle' : 'online'); }
  function beat(fromVis) {
    if (document.hidden && !fromVis) return;
    state = current();
    if (window.htmx) {
      var req = htmx.ajax('POST', '/ui/presence', { values: { state: state }, swap: 'none', headers: { 'X-Weave-Background': '1' } });
      if (req && req.catch) req.catch(function () {});
    }
  }
  document.addEventListener('visibilitychange', function () { beat(true); });
  addEventListener('pagehide', function () { navigator.sendBeacon && navigator.sendBeacon('/ui/presence', new URLSearchParams({ state: 'offline' })); });
  setInterval(function () { beat(false); }, 90000); beat(false);
})();
