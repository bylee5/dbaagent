// dba-agent web UI (docs/webui.md 3.2). No inline scripts (CSP script-src 'self'), no innerHTML.
'use strict';

// errors and CSP violations are kept for the screenshot test (test/e2e)
window.__errs = [];
window.addEventListener('error', function (e) { window.__errs.push('error: ' + e.message); });
document.addEventListener('securitypolicyviolation', function (e) {
  window.__errs.push('CSP ' + e.violatedDirective + ' ' + (e.blockedURI || 'inline') + ' ' + (e.sourceFile || '') + ':' + (e.lineNumber || ''));
});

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
    f.addEventListener('change', function (ev) { if (ev.target.type === 'checkbox') submitFilters(f); });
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
    return { host: c.dataset.host, env: c.dataset.env, engine: c.dataset.engine };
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

var bulkLabels = { agent_update: 'agent 업데이트', update: '엔진 업데이트', backup: '백업 실행' };

// openBulk shows what will be created: updates become one schedule per env (and engine),
// run now, one host at a time, stopping at the first failure (docs/webui.md 6.1).
function openBulk(kind, hosts) {
  var d = $('#bulk-dialog');
  if (!d || !hosts.length) return;
  var confirmEnvs = (d.dataset.confirmEnvs || '').split(',').filter(Boolean);
  var now = new Date();
  var plans = {};
  var skipped = [];
  hosts.forEach(function (h) {
    if (kind !== 'agent_update' && !h.engine) { skipped.push(h.host); return; }
    var k = kind === 'agent_update' ? h.env : h.env + '/' + h.engine;
    if (!plans[k]) plans[k] = { env: h.env, engine: h.engine, hosts: [] };
    plans[k].hosts.push(h.host);
  });
  var list = Object.keys(plans).map(function (k) { return plans[k]; });
  $('[data-bulk-title]', d).textContent = bulkLabels[kind] + ' · ' + hosts.length + '대';
  $('[data-bulk-desc]', d).textContent = kind === 'backup'
    ? '서버마다 backup Job을 지금 만듭니다.'
    : 'env마다 예약을 하나씩 만들어 지금 실행합니다. 한 번에 1대씩, 실패하면 멈춥니다. 버전은 저장소의 최신입니다.';
  var box = $('[data-bulk-plan]', d);
  while (box.firstChild) box.removeChild(box.firstChild);
  list.forEach(function (p) {
    p.name = 'web-' + kind.replace('_', '-') + '-' + p.env + (kind === 'update' ? '-' + p.engine : '') + '-' + stamp(now);
    var rows = [el('div', {}, [el('span', { class: 'chip env-' + p.env, text: p.env }),
      kind === 'backup' ? null : el('span', { class: 'mono', text: p.name })]),
      el('div', { class: 'hosts mono small', text: p.hosts.join(', ') })];
    if (kind !== 'backup' && confirmEnvs.indexOf(p.env) >= 0) {
      p.input = el('input', { class: 'input mono', placeholder: p.name, 'aria-label': p.env + ' 확인' });
      rows.push(el('label', { class: 'field' }, [el('span', { class: 'small', text: p.env + '는 예약 이름을 그대로 입력해야 만들어집니다' }), p.input]));
    }
    box.appendChild(el('div', { class: 'plan' }, rows));
  });
  if (skipped.length) box.appendChild(el('p', { class: 'muted small', text: '엔진이 없어 빠지는 서버: ' + skipped.join(', ') }));
  var go = $('[data-bulk-go]', d);
  var err = $('[data-bulk-error]', d);
  err.hidden = true;
  function ready() {
    go.disabled = !list.length || list.some(function (p) { return p.input && p.input.value.trim() !== p.name; });
  }
  box.oninput = ready;
  ready();
  go.onclick = function () {
    go.disabled = true;
    var at = new Date().toISOString();
    var calls = [];
    list.forEach(function (p) {
      if (kind === 'backup') {
        p.hosts.forEach(function (h) {
          calls.push(function () { return api('POST', '/v1/jobs', { hostname: h, type: 'backup', params: { engine: p.engine } }); });
        });
      } else {
        var body = { name: p.name, run_at: at, job_type: kind, target: { env: p.env, hosts: p.hosts }, max_parallel: 1 };
        if (kind === 'update') body.params = { engine: p.engine };
        if (p.input) body.confirm = p.input.value.trim();
        calls.push(function () { return api('POST', '/v1/schedules', body); });
      }
    });
    calls.reduce(function (prev, c) { return prev.then(c); }, Promise.resolve()).then(function () {
      location.href = kind === 'backup' ? '/jobs' : '/policies#schedules';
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

// ---------- job detail: poll a running job's new events every 2s (docs/webui.md 6.2, 10) ----------
document.addEventListener('DOMContentLoaded', function () {
  var cancel = $('[data-cancel-job]');
  if (cancel) cancel.addEventListener('click', function () {
    if (!confirm(cancel.dataset.cancelJob + ' Job을 취소할까요?')) return;
    cancel.disabled = true;
    api('POST', '/v1/jobs/' + encodeURIComponent(cancel.dataset.cancelJob) + '/cancel').then(function () {
      location.reload();
    }).catch(function (e) { alert(e.message); cancel.disabled = false; });
  });

  var box = $('[data-job-live]');
  if (!box) return;
  var id = box.dataset.job;
  var seen = parseInt(box.dataset.events, 10) || 0;
  var log = $('[data-log]', box);
  var timer = setInterval(function () {
    if (document.hidden) return;
    api('GET', '/v1/jobs/' + encodeURIComponent(id) + '?after=' + seen, undefined, true).then(function (d) {
      var ev = d.events || [];
      if (ev.length) {
        var follow = log.scrollTop + log.clientHeight >= log.scrollHeight - 4;
        if (seen === 0) log.textContent = '';
        ev.forEach(function (e) { log.appendChild(document.createTextNode(logLine(e) + '\n')); });
        seen += ev.length;
        if (follow) log.scrollTop = log.scrollHeight;
      }
      if (['SUCCEEDED', 'FAILED', 'ROLLED_BACK', 'EXPIRED', 'CANCELED'].indexOf(d.job.state) >= 0) {
        clearInterval(timer);
        location.reload();
      }
    }).catch(function () { /* try again next tick */ });
  }, 2000);
});

function logLine(e) {
  var t = new Date(e.time);
  var s = t.toLocaleTimeString('en-GB', { timeZone: 'Asia/Seoul', hour12: false }) + ' ';
  if (e.state) s += e.state + '  ';
  s += e.message || '';
  if (e.progress > 0) s += '  ' + Math.floor(e.progress * 100) + '%';
  return s.replace(/\s+$/, '');
}

// ---------- config history: two checked copies are compared ----------
document.addEventListener('DOMContentLoaded', function () {
  var t = $('table[data-compare]');
  if (!t) return;
  var order = $$('input[type=checkbox]:checked', t).map(function (c) { return c.value; });
  t.addEventListener('change', function (ev) {
    var c = ev.target;
    order = order.filter(function (v) { return v !== c.value; });
    if (c.checked) order.push(c.value);
    while (order.length > 2) {
      var drop = order.shift();
      $$('input[type=checkbox]', t).forEach(function (x) { if (x.value === drop) x.checked = false; });
    }
    if (order.length === 2) {
      var u = new URL(location.href);
      u.searchParams.set('from', order[0]);
      u.searchParams.set('to', order[1]);
      u.searchParams.delete('key');
      if (u.searchParams.get('view') === 'file') u.searchParams.delete('view');
      location.href = u.pathname + u.search;
    }
  });
});

// ---------- backups: is the chosen point inside a PITR span? ----------
document.addEventListener('DOMContentLoaded', function () {
  var box = $('[data-pitr-pick]');
  if (!box) return;
  var host = $('[data-pitr-host]', box), at = $('[data-pitr-at]', box), state = $('[data-pitr-state]', box);
  function update() {
    var opt = host.options[host.selectedIndex];
    var ranges = [];
    try { ranges = JSON.parse(opt.dataset.ranges || '[]'); } catch (e) { /* none */ }
    var iso = '';
    state.className = 'chip';
    if (!at.value) {
      state.textContent = '시점을 고르세요';
    } else {
      var t = new Date(at.value + (at.value.length === 16 ? ':00' : '') + '+09:00');
      iso = t.toISOString().replace('.000Z', 'Z');
      var ok = ranges.some(function (r) { return new Date(r.from) <= t && t <= new Date(r.to); });
      state.textContent = ok ? '이 시점으로 복구 가능' : '이 시점은 로그가 없어 복구할 수 없음';
      state.className = 'chip ' + (ok ? 'ok' : 'bad');
    }
    $$('[data-pitr-go]', box).forEach(function (a) {
      a.href = '/jobs/new?type=' + a.dataset.pitrGo + '&source=' + encodeURIComponent(host.value) +
        (iso ? '&until=' + encodeURIComponent(iso) : '');
    });
  }
  host.addEventListener('change', update);
  at.addEventListener('input', update);
  update();
});
