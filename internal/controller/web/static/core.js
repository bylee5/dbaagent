// dba-agent web UI (docs/webui.md 3.2). No inline scripts (CSP script-src 'self'), no innerHTML.
'use strict';

// errors and CSP violations are kept for the screenshot test (test/e2e)
window.__errs = [];
window.addEventListener('error', function (e) { window.__errs.push('error: ' + e.message); });
document.addEventListener('securitypolicyviolation', function (e) {
  window.__errs.push('CSP ' + e.violatedDirective + ' ' + (e.blockedURI || 'inline') + ' ' + (e.sourceFile || '') + ':' + (e.lineNumber || ''));
});

// core: theme, helpers, list pages (filters, views, columns, selection, live parts), form helpers and the confirm dialog. Loaded first.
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

// ---------- helpers ----------
function $(sel, root) { return (root || document).querySelector(sel); }
function $$(sel, root) { return Array.prototype.slice.call((root || document).querySelectorAll(sel)); }
// engName is how the screens name an engine: the mssql engine shows as sqlserver.
function engName(e) { return e === 'mssql' ? 'sqlserver' : e; }

function el(tag, attrs, children) {
  var e = document.createElement(tag);
  Object.keys(attrs || {}).forEach(function (k) {
    if (k === 'text') e.textContent = attrs[k];
    else if (k === 'class') e.className = attrs[k];
    else e.setAttribute(k, attrs[k]);
  });
  (children || []).forEach(function (c) { if (c) e.appendChild(typeof c === 'string' ? document.createTextNode(c) : c); });
  return e;
}
function store(key, val) {
  try {
    if (val === undefined) return JSON.parse(localStorage.getItem(key) || 'null');
    localStorage.setItem(key, JSON.stringify(val));
  } catch (e) { return null; }
}
function csrf() { return document.body.dataset.csrf || ''; }

// api calls /api/v1 with the session's CSRF token. Background calls do not extend the idle limit.
function api(method, path, body, background) {
  var h = { 'Accept': 'application/json' };
  if (method !== 'GET') { h['Content-Type'] = 'application/json'; h['X-CSRF-Token'] = csrf(); }
  if (background) h['X-Background'] = '1';
  return fetch('/api' + path, { method: method, headers: h, credentials: 'same-origin',
    body: body === undefined ? undefined : JSON.stringify(body) }).then(function (r) {
    if (r.status === 401) { location.href = '/auth/login?m=expired'; throw new Error('login required'); }
    return r.json().catch(function () { return {}; }).then(function (j) {
      if (!r.ok) throw new Error(j.error || ('HTTP ' + r.status));
      return j;
    });
  });
}

function pad(n) { return (n < 10 ? '0' : '') + n; }
function stamp(d) {
  return d.getFullYear() + pad(d.getMonth() + 1) + pad(d.getDate()) + '-' + pad(d.getHours()) + pad(d.getMinutes());
}

// ---------- filter forms ----------
document.addEventListener('DOMContentLoaded', function () {
  $$('form[data-autosubmit]').forEach(function (f) {
    f.addEventListener('change', function (ev) {
      var t = ev.target;
      // boxes at once; a search field of the left panel when it is left (Enter submits too)
      if (t.type === 'checkbox' || (t.tagName === 'INPUT' && t.type !== 'hidden' && t.closest('.facets'))) submitFilters(f);
    });
    f.addEventListener('submit', function (ev) { ev.preventDefault(); submitFilters(f); });
  });
  $$('[data-autosubmit-select]').forEach(function (s) {
    s.addEventListener('change', function () { if (s.form) submitFilters(s.form); });
  });
});

// submitFilters leaves out facets with every box checked (no filter) and empty fields.
function submitFilters(f) {
  var off = [];
  $$('fieldset[data-all-is-none]', f).forEach(function (fs) {
    var boxes = $$('input[type=checkbox]', fs);
    if (boxes.length && boxes.every(function (b) { return b.checked; })) boxes.forEach(function (b) { off.push(b); });
  });
  Array.prototype.slice.call(f.elements).forEach(function (i) {
    if ((i.name === 'q' || i.name === 'group') && !i.value) off.push(i);
  });
  off.forEach(function (i) { i.disabled = true; });
  f.submit();
  off.forEach(function (i) { i.disabled = false; });
}

// ---------- saved views (browser only, docs/webui.md 6.1) ----------
document.addEventListener('DOMContentLoaded', function () {
  var bar = $('[data-views]');
  if (!bar) return;
  var key = 'dba.views.' + bar.dataset.views;
  var here = location.pathname + location.search;
  function draw() {
    var box = $('.user-views', bar);
    while (box.firstChild) box.removeChild(box.firstChild);
    (store(key) || []).forEach(function (v, i) {
      box.appendChild(el('a', { class: 'view', href: v.url, text: v.name }));
      var del = el('button', { type: 'button', class: 'view-del', title: v.name + ' 지우기', text: '×' });
      del.addEventListener('click', function () {
        var all = store(key) || []; all.splice(i, 1); store(key, all); draw();
      });
      box.appendChild(del);
    });
    $$('a.view', bar).forEach(function (a) {
      a.classList.toggle('on', a.getAttribute('href') === here);
    });
  }
  $('[data-save-view]', bar).addEventListener('click', function () {
    var name = (prompt('보기 이름') || '').trim();
    if (!name) return;
    var all = store(key) || [];
    all.push({ name: name.slice(0, 40), url: here });
    store(key, all);
    draw();
  });
  draw();
});

// ---------- column picker ----------
document.addEventListener('DOMContentLoaded', function () {
  var table = $('table[data-cols]');
  var picker = $('[data-col-picker]');
  if (!table || !picker) return;
  var key = 'dba.cols.' + table.dataset.cols;
  var hidden = store(key) || [];
  function apply() {
    $$('input', picker).forEach(function (c) {
      document.body.classList.toggle('hide-' + c.value, hidden.indexOf(c.value) >= 0);
      c.checked = hidden.indexOf(c.value) < 0;
    });
  }
  $('[data-columns]').addEventListener('click', function () { picker.hidden = !picker.hidden; });
  picker.addEventListener('change', function (ev) {
    var v = ev.target.value;
    hidden = hidden.filter(function (x) { return x !== v; });
    if (!ev.target.checked) hidden.push(v);
    store(key, hidden);
    apply();
  });
  apply();
});

// ---------- row selection and bulk actions ----------
function selectedHosts() {
  return $$('input[data-host]:checked').map(function (c) {
    var engines = (c.dataset.engines || c.dataset.engine || '').split(',').filter(Boolean);
    return { host: c.dataset.host, env: c.dataset.env, engine: engines[0] || '', engines: engines };
  });
}

document.addEventListener('DOMContentLoaded', function () {
  var t = $('[data-select-table]');
  if (!t) return;
  var boxes = [];
  function update() {
    boxes = $$('input[data-host]', t); // the table may have been refreshed
    var all = $('[data-select-all]', t);
    var n = 0;
    boxes.forEach(function (b) { b.closest('tr').classList.toggle('sel', b.checked); if (b.checked) n++; });
    $('[data-selected-count]', t).textContent = n ? n + '대 선택됨' : '선택 없음';
    $$('[data-bulk]', t).forEach(function (b) { b.disabled = n === 0; });
    if (all) all.checked = n > 0 && n === boxes.length;
  }
  t.addEventListener('change', function (ev) {
    if (ev.target.hasAttribute('data-select-all')) {
      $$('input[data-host]', t).forEach(function (b) { b.checked = ev.target.checked; });
    }
    update();
  });
  var clear = $('[data-clear-selection]', t);
  if (clear) clear.addEventListener('click', function () { boxes.forEach(function (b) { b.checked = false; }); update(); });
  $$('[data-bulk]', t).forEach(function (b) {
    b.addEventListener('click', function () { openBulk(b.dataset.bulk, selectedHosts()); });
  });
  update();
});

var bulkLabels = { agent_update: 'agent 업데이트', update: '엔진 업데이트', backup: 'DB백업 실행' };

// rolloutURL is the rollout review page for program updated on hosts (docs/package-view.md 5.3).
function rolloutURL(program, hosts) {
  var q = new URLSearchParams();
  q.set('a', 'update');
  hosts.forEach(function (h) { q.append('h', h); });
  return '/packages/' + encodeURIComponent(program) + '/review?' + q.toString();
}

// openBulk acts on the servers picked in the list. Updates become rollouts: the review page
// of one, or a choice when the servers run different engines (a server with several engines is
// under each). A backup is one job per server and engine.
function openBulk(kind, hosts) {
  var d = $('#bulk-dialog');
  if (!d || !hosts.length) return;
  var groups = {}, skipped = [];
  hosts.forEach(function (h) {
    if (kind === 'agent_update') { (groups['dba-agent'] = groups['dba-agent'] || []).push(h.host); return; }
    if (!h.engines.length) { skipped.push(h.host); return; }
    h.engines.forEach(function (k) { (groups[k] = groups[k] || []).push(h.host); });
  });
  var keys = Object.keys(groups);
  if (kind !== 'backup' && keys.length === 1 && !skipped.length) {
    location.href = rolloutURL(keys[0], groups[keys[0]]);
    return;
  }
  $('[data-bulk-title]', d).textContent = bulkLabels[kind] + ' · ' + hosts.length + '대';
  $('[data-bulk-desc]', d).textContent = kind === 'backup'
    ? '서버의 엔진마다 backup 실행을 지금 만듭니다.'
    : '엔진마다 롤아웃을 하나씩 만듭니다. 확인 화면에서 시작 시점과 진행 방식을 고릅니다.';
  var box = $('[data-bulk-plan]', d);
  clearNode(box);
  keys.forEach(function (k) {
    var rows = [el('div', {}, [el('b', { class: 'mono', text: engName(k) }), ' · ' + groups[k].length + '대']),
      el('div', { class: 'hosts mono small', text: groups[k].join(', ') })];
    if (kind !== 'backup') rows.push(el('a', { class: 'btn sm primary', href: rolloutURL(k, groups[k]), text: engName(k) + ' 확인 →' }));
    box.appendChild(el('div', { class: 'plan' }, rows));
  });
  if (skipped.length) box.appendChild(el('p', { class: 'muted small', text: '엔진이 없어 빠지는 서버: ' + skipped.join(', ') }));
  var go = $('[data-bulk-go]', d);
  var err = $('[data-bulk-error]', d);
  err.hidden = true;
  go.hidden = kind !== 'backup';
  go.disabled = !keys.length;
  go.onclick = function () {
    go.disabled = true;
    var calls = [];
    hosts.forEach(function (h) {
      h.engines.forEach(function (eng) {
        calls.push(function () { return api('POST', '/v1/jobs', { hostname: h.host, type: 'backup', params: { engine: eng } }); });
      });
    });
    calls.reduce(function (prev, c) { return prev.then(c); }, Promise.resolve()).then(function () {
      location.href = '/jobs';
    }).catch(function (e) {
      err.textContent = e.message;
      err.hidden = false;
      go.disabled = false;
    });
  };
  d.showModal();
}

// ---------- live parts: refreshed in the background while the tab is visible ----------
document.addEventListener('DOMContentLoaded', function () {
  var live = $$('[data-live]');
  if (!live.length) return;
  var every = parseInt(live[0].dataset.live, 10) || 10;
  setInterval(function () {
    if (document.hidden || $('dialog[open]') || $$('input[data-host]:checked').length) return;
    fetch(location.href, { headers: { 'X-Background': '1' }, credentials: 'same-origin' }).then(function (r) {
      if (r.redirected || r.status === 401) { location.href = '/auth/login?m=expired'; return null; }
      return r.ok ? r.text() : null;
    }).then(function (html) {
      if (!html) return;
      var doc = new DOMParser().parseFromString(html, 'text/html');
      live.forEach(function (old, i) {
        var fresh = old.id && doc.getElementById(old.id);
        if (fresh) { document.adoptNode(fresh); old.replaceWith(fresh); live[i] = fresh; }
      });
    }).catch(function () { /* keep the old content */ });
  }, every * 1000);
});

// ---------- shared by the form pages ----------
function rulesOf(node) {
  try { return JSON.parse((node && node.dataset.rules) || '{}'); } catch (e) { return {}; }
}
function clearNode(n) { while (n.firstChild) n.removeChild(n.firstChild); }
// datetime-local values are KST wall clock
function kstISO(v) { return v ? new Date(v + (v.length === 16 ? ':00' : '') + '+09:00').toISOString() : ''; }
function kstParts(d) { var k = new Date(d.getTime() + 9 * 3600e3); return k; }
function kstText(d) {
  var k = kstParts(d);
  return pad(k.getUTCMonth() + 1) + '-' + pad(k.getUTCDate()) + ' ' + pad(k.getUTCHours()) + ':' + pad(k.getUTCMinutes());
}
function kstRFC3339(d) {
  var k = kstParts(d);
  return k.getUTCFullYear() + '-' + pad(k.getUTCMonth() + 1) + '-' + pad(k.getUTCDate()) + 'T' +
    pad(k.getUTCHours()) + ':' + pad(k.getUTCMinutes()) + ':00+09:00';
}
// showFor shows the elements whose attr lists val, and hides the others
function showFor(root, attr, val) {
  $$('[' + attr + ']', root).forEach(function (x) { x.hidden = x.getAttribute(attr).split(' ').indexOf(val) < 0; });
}
function shortEVR(v) { return (v || '').replace(/^\d+:/, '').replace(/-.*$/, ''); }
function showErr(node, msg) { node.textContent = msg; node.hidden = !msg; }

// confirmBox asks in the page's confirm dialog (docs/webui.md 5.3): o.title, o.items (lines:
// what changes, its impact, that it cannot be undone), o.host (a hostname to type, prod), o.go
// (the button) and o.danger. It resolves to the typed hostname ('' when none) or null when
// the user goes back.
function confirmBox(o) {
  return new Promise(function (resolve) {
    var dlg = $('#confirm-dialog');
    if (!dlg) { // a page without the layout: the browser's own
      if (!confirm(o.title + '\n' + (o.items || []).join('\n'))) { resolve(null); return; }
      if (!o.host) { resolve(''); return; }
      var t = prompt('확인을 위해 서버 이름(' + o.host + ')을 입력하세요');
      resolve(t !== null && t.trim() === o.host ? t.trim() : null);
      return;
    }
    var done = false, finish = function (v) { if (!done) { done = true; resolve(v); } };
    $('[data-c-title]', dlg).textContent = o.title;
    dlg.classList.toggle('danger-dialog', !!(o.danger || o.host));
    var ul = $('[data-c-list]', dlg);
    clearNode(ul);
    (o.items || []).forEach(function (it) { ul.appendChild(typeof it === 'string' ? el('li', { text: it }) : el('li', {}, [it])); });
    var box = $('[data-c-confirm]', dlg), inp = $('input', box), go = $('[data-c-go]', dlg), err = $('[data-c-error]', dlg);
    box.hidden = !o.host;
    inp.value = '';
    showErr(err, '');
    $('[data-c-host]', dlg).textContent = o.host || '';
    go.textContent = o.go || '실행';
    go.className = 'btn ' + (o.danger || o.host ? 'danger' : 'primary');
    var ready = function () { go.disabled = !!o.host && inp.value.trim() !== o.host; };
    inp.oninput = ready;
    ready();
    go.onclick = function () { finish(o.host ? inp.value.trim() : ''); dlg.close(); };
    dlg.onclose = function () { finish(null); };
    $('form', dlg).onsubmit = function (ev) { // Enter in the hostname box is the button, not 돌아가기
      if (ev.submitter && ev.submitter.value === 'cancel') return;
      ev.preventDefault();
      if (!go.disabled) go.onclick();
    };
    dlg.showModal();
    if (o.host) inp.focus();
  });
}

// ---------- links that reload the same list keep where it was scrolled (job history panel) ----------
document.addEventListener('DOMContentLoaded', function () {
  var key = 'scroll:' + location.pathname.split('/')[1];
  var y = sessionStorage.getItem(key);
  if (y !== null) { sessionStorage.removeItem(key); window.scrollTo(0, parseInt(y, 10) || 0); }
  document.addEventListener('click', function (e) {
    var a = e.target.closest && e.target.closest('a[data-keep-scroll]');
    if (a && !e.ctrlKey && !e.metaKey && !e.shiftKey) sessionStorage.setItem(key, String(window.scrollY));
  });
});
