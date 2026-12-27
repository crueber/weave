// Number keys 1-5 switch board views from any view page (board, list, grid, calendar, map).
// The board page used to handle this inside boards_keys.js; the calendar and map pages do not load
// that file, so the shortcut silently stopped working there. Keep the mapping in one place.
(function () {
  var VIEWS = ['kanban', 'list', 'grid', 'calendar', 'map'];
  var W = window.Weave;

  function typing(el) {
    if (W && W.typing) return W.typing(el);
    return !!(el && (el.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName)));
  }

  document.addEventListener('keydown', function (e) {
    if (e.defaultPrevented || e.ctrlKey || e.metaKey || e.altKey || e.isComposing) return;
    if (e.key.length !== 1 || e.key < '1' || e.key > '5') return;
    if (typing(e.target)) return;
    if (document.querySelector('dialog[open], #boards-pop:not([hidden]), details.boards-menu[open], details.boards-dd[open], #boards-help[open], #popover-root .boards-menu-pop')) return; // a card/sheet/picker/menu owns the keyboard
    if (window.Boards && window.Boards.grab && window.Boards.grab.active) return;
    var link = document.querySelector('a[data-view="' + VIEWS[+e.key - 1] + '"]');
    if (!link) return;
    e.preventDefault();
    location.href = link.href;
  });
})();
