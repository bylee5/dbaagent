// dba-agent web UI (docs/webui.md 3.2). No inline scripts (CSP script-src 'self'), no innerHTML.
'use strict';

// ---------- theme: applied before first paint, so this file loads in <head> without defer ----------
(function () {
  var saved = null;
  try { saved = localStorage.getItem('dba.theme'); } catch (e) { /* storage disabled */ }
  var t = saved || (window.matchMedia && matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light');
  document.documentElement.dataset.theme = t;
})();

document.addEventListener('DOMContentLoaded', function () {
  var t = document.documentElement.dataset.theme;
  document.querySelectorAll('.theme input[name=theme]').forEach(function (r) {
    r.checked = r.value === t;
    r.addEventListener('change', function () {
      document.documentElement.dataset.theme = r.value;
      try { localStorage.setItem('dba.theme', r.value); } catch (e) { /* storage disabled */ }
    });
  });
});
