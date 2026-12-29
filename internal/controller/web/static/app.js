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

// ---------- job detail: poll a running job's new events every 2s (docs/webui.md 6.2, 10) ----------
document.addEventListener('DOMContentLoaded', function () {
  var cancel = $('[data-cancel-job]');
  if (cancel) cancel.addEventListener('click', function () {
    if (!confirm(cancel.dataset.cancelJob + ' 실행을 취소할까요?')) return;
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

var jobStateKo = { PENDING: '대기', ACCEPTED: '수락됨', PRECHECK: '사전 점검', RUNNING: '실행 중', POSTCHECK: '사후 점검',
  SUCCEEDED: '성공', FAILED: '실패', ROLLED_BACK: '롤백됨', EXPIRED: '만료', CANCELED: '취소됨' };

function logLine(e) {
  var t = new Date(e.time);
  var s = t.toLocaleTimeString('en-GB', { timeZone: 'Asia/Seoul', hour12: false }) + ' ';
  if (e.state) s += (jobStateKo[e.state] || e.state) + '  ';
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
      state.textContent = ok ? '이 시점으로 DB복구 가능' : '이 시점은 로그가 없어 DB복구할 수 없음';
      state.className = 'chip ' + (ok ? 'ok' : 'bad');
    }
    $$('[data-pitr-go]', box).forEach(function (a) {
      a.href = '/restore?source=' + encodeURIComponent(host.value) + (a.dataset.pitrGo === 'restore_test' ? '&test=1' : '') +
        (iso ? '&until=' + encodeURIComponent(iso) : '');
    });
  }
  host.addEventListener('change', update);
  at.addEventListener('input', update);
  update();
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

// ---------- policies and schedules (docs/webui.md 6.6) ----------
document.addEventListener('DOMContentLoaded', function () {
  $$('[data-cron-preview]').forEach(function (inp) {
    var form = inp.form, out = $('[data-cron-next]', form), timer;
    function run() {
      var tz = form.elements.tz ? form.elements.tz.value : 'Asia/Seoul';
      fetch('/policies/cron?expr=' + encodeURIComponent(inp.value) + '&tz=' + encodeURIComponent(tz),
        { credentials: 'same-origin', headers: { 'X-Background': '1' } }).then(function (r) { return r.json(); }).then(function (j) {
        clearNode(out);
        if (j.error) out.appendChild(el('span', { class: 't-bad', text: j.error }));
        else out.textContent = '다음 실행: ' + j.next.join(' · ');
      }).catch(function () { /* keep the old line */ });
    }
    inp.addEventListener('input', function () { clearTimeout(timer); timer = setTimeout(run, 300); });
    if (!out.textContent.trim()) run();
  });

  var pf = $('[data-policy-form]');
  if (pf) {
    var pe = pf.elements, perr = $('[data-form-error]', pf);
    var num = function (n) { return parseInt(pe[n].value, 10) || 0; };
    pf.addEventListener('submit', function (ev) {
      ev.preventDefault();
      var body = { env: pe.env.value, hostname: pe.host.value, engine: pe.engine.value, enabled: pe.enabled.checked,
        method: pe.method.value, mode: pe.mode.value, pitr: pe.pitr.checked,
        cron: pe.cron.value.trim(), tz: pe.tz.value, threads: num('threads'),
        retention: { daily: num('daily'), weekly: num('weekly'), monthly: num('monthly') }, binlog_days: num('binlog_days'),
        location: pe.location.value, storage: pe.location.value === 'local' ? '' : pe.storage.value,
        local_path: pe.local_path.value.trim(), local_keep: num('local_keep'), local_max_gb: num('local_max_gb'),
        incr_cron: pe.incr_cron.value.trim(), incr_max: num('incr_max') };
      api('PUT', '/v1/backup-policies', body).then(function () { location.href = '/policies'; })
        .catch(function (x) { showErr(perr, x.message); });
    });
    var del = $('[data-policy-delete]', pf);
    if (del) del.addEventListener('click', function () {
      if (!confirm(pe.host.value + '의 백업정책을 지울까요? 자동 DB백업과 PITR이 모두 꺼집니다.')) return;
      api('DELETE', '/v1/backup-policies?env=' + encodeURIComponent(pe.env.value) + '&host=' +
        encodeURIComponent(pe.host.value) + '&engine=' + encodeURIComponent(pe.engine.value))
        .then(function () { location.href = '/policies'; }).catch(function (x) { showErr(perr, x.message); });
    });
  }

  $$('[data-schedule-toggle]').forEach(function (b) {
    b.addEventListener('click', function () {
      b.disabled = true;
      api('POST', '/v1/schedules/' + encodeURIComponent(b.dataset.scheduleToggle) + (b.dataset.enable === '1' ? '/enable' : '/disable'))
        .then(function () { location.reload(); }).catch(function (x) { alert(x.message); b.disabled = false; });
    });
  });

  var sf = $('[data-schedule-form]');
  if (!sf) return;
  var rules = rulesOf($('[data-rules]'));
  var se = sf.elements, serr = $('[data-form-error]', sf), cbox = $('[data-confirm-box]', sf);
  function srcEnv() {
    var o = se.source_host.options[se.source_host.selectedIndex];
    return o ? o.dataset.env : '';
  }
  function when() { return $('input[name=when]:checked', sf).value; }
  function sync() {
    var t = se.job_type.value, env = se.env.value;
    showFor(sf, 'data-show-for', t);
    showFor(sf, 'data-when', when());
    $$('.host-picks [data-env]', sf).forEach(function (l) {
      l.hidden = l.dataset.env !== env;
      if (l.hidden) $('input', l).checked = false;
    });
    var r = rules[t + '|' + env + '||' + (t === 'restore_test' ? (srcEnv() || env) : '')] || {};
    cbox.hidden = !r.confirm;
    showErr(serr, r.err || (r.role && !r.ok ? env + '에서 ' + r.role + ' 역할이 필요합니다' : ''));
  }
  sf.addEventListener('change', sync);
  sync();
  sf.addEventListener('submit', function (ev) {
    ev.preventDefault();
    var t = se.job_type.value, env = se.env.value;
    var hosts = $$('input[name=hosts]:checked', sf).map(function (c) { return c.value; });
    if (t === 'restore_test' && !hosts.length) { showErr(serr, 'restore_test는 시험 서버를 골라야 합니다 (데이터가 지워집니다)'); return; }
    var body = { name: se.name.value.trim(), job_type: t, tz: 'Asia/Seoul', target: { env: env, hosts: hosts },
      max_parallel: parseInt(se.max_parallel.value, 10) || 1, no_halt: !se.halt.checked };
    if (when() === 'cron') body.cron = se.cron.value.trim();
    else body.run_at = kstISO(se.run_at.value);
    if (t !== 'agent_update') body.params = { engine: se.engine.value };
    if (t === 'restore_test') { body.params.source_host = se.source_host.value; body.params.source_env = srcEnv(); }
    if (!cbox.hidden) body.confirm = se.confirm.value.trim();
    api('POST', '/v1/schedules', body).then(function (sc) {
      location.href = '/policies?tab=schedules&schedule=' + encodeURIComponent(sc.id) + '#schedules';
    }).catch(function (x) { showErr(serr, x.message); });
  });
});

// ---------- backups, manual backups and job waiting (docs/webui.md 6.3, 6.4) ----------
var jobTerminal = ['SUCCEEDED', 'FAILED', 'ROLLED_BACK', 'EXPIRED', 'CANCELED'];

// manual backups: delete (docs/backup-redesign.md 3)
document.addEventListener('DOMContentLoaded', function () {
  $$('[data-backup-copy]').forEach(function (b) {
    b.addEventListener('click', function () {
      b.disabled = true;
      api('POST', '/v1/backups/' + encodeURIComponent(b.dataset.backupCopy) + '/copy', { storage: '' })
        .then(function (j) { location.href = '/jobs/' + encodeURIComponent(j.id); })
        .catch(function (x) { alert(x.message); b.disabled = false; });
    });
  });
  $$('[data-backup-delete]').forEach(function (b) {
    b.addEventListener('click', function () {
      var id = b.dataset.backupDelete;
      confirmBox({ title: b.dataset.host + '의 ' + (b.dataset.kind === 'auto' ? '자동' : '수동') + ' DB백업을 지웁니다', go: '삭제', danger: true,
        items: ['DB백업 ' + id, 'S3 사본은 바로, 로컬 사본은 agent가 지웁니다', '되돌릴 수 없습니다'] }).then(function (ok) {
        if (ok === null) return;
        b.disabled = true;
        api('DELETE', '/v1/backups/' + encodeURIComponent(id)).then(function () { location.reload(); })
          .catch(function (x) { alert(x.message); b.disabled = false; });
      });
    });
  });
});

// conf backup: manual conf backups and policies (docs/conf-backup-redesign.md 10)
document.addEventListener('DOMContentLoaded', function () {
  var bf = $('[data-conf-backup-form]');
  if (bf) bf.addEventListener('submit', function (ev) {
    ev.preventDefault();
    var err = $('[data-form-error]', bf), note = bf.elements.note.value.trim();
    if (!note) { showErr(err, '메모를 쓰세요: 왜 남기는지'); return; }
    var btn = $('button', bf);
    btn.disabled = true;
    api('POST', '/v1/conf/backups', { hostname: bf.elements.host.value, note: note }).then(function (cs) {
      location.href = cs.job_id ? '/jobs/' + encodeURIComponent(cs.job_id) : '/config?tab=manual';
    }).catch(function (x) { showErr(err, x.message); btn.disabled = false; });
  });
  $$('[data-conf-delete]').forEach(function (b) {
    b.addEventListener('click', function () {
      var id = b.dataset.confDelete;
      confirmBox({ title: b.dataset.host + '의 수동 파일백업을 지웁니다', go: '삭제', danger: true,
        items: [id + ' (' + b.dataset.note + ')', '사본이 바로 지워집니다', '되돌릴 수 없습니다'] }).then(function (ok) {
        if (ok === null) return;
        b.disabled = true;
        api('DELETE', '/v1/conf/backups/' + encodeURIComponent(id)).then(function () { location.reload(); })
          .catch(function (x) { alert(x.message); b.disabled = false; });
      });
    });
  });

  // write a file back from a copy (docs/conf-backup-redesign.md 13)
  var rf = $('[data-conf-restore]');
  if (rf) rf.addEventListener('submit', function (ev) {
    ev.preventDefault();
    var err = $('[data-form-error]', rf), el = rf.elements, host = rf.dataset.host;
    var key = $('input[name=key]:checked', rf);
    if (!key) { showErr(err, '사본을 고르세요'); return; }
    var mode = $('input[name=mode]:checked', rf), restart = !!mode && mode.value === 'restart';
    var body = { hostname: host, key: key.value, restart: restart };
    if (el.confirm) {
      if (el.confirm.value.trim() !== host) { showErr(err, '서버 이름 ' + host + '을(를) 그대로 입력하세요'); return; }
      body.confirm = el.confirm.value.trim();
    }
    if (!confirm(host + '의 파일을 이 사본으로 다시 쓸까요?' + (restart ? ' 쓰고 나서 서비스를 재시작합니다.' : ''))) return;
    var btn = $('button', rf);
    btn.disabled = true;
    api('POST', '/v1/conf/restores', body).then(function (j) {
      location.href = '/jobs/' + encodeURIComponent(j.id);
    }).catch(function (x) { showErr(err, x.message); btn.disabled = false; });
  });

  // one server's per-file policy (docs/conf-backup-redesign.md 5.5)
  var ff = $('[data-conf-files-form]');
  if (ff) {
    var fall = $('[data-cf-all]', ff), ferr = $('[data-form-error]', ff), fwarn = $('[data-cf-admin-off]', ff);
    var rows = function () { return $$('[data-cf-row]', ff); };
    var box = function (tr) { return $('input[name=on]', tr); };
    var newlyOff = function () {
      return rows().filter(function (tr) { return !tr.hasAttribute('data-pkg-off') && tr.dataset.was === 'on' && !box(tr).checked; });
    };
    var fsync = function () {
      rows().forEach(function (tr) { tr.classList.toggle('off', !box(tr).checked); });
      if (fwarn) fwarn.hidden = !(fwarn.hasAttribute('data-admin-only') && newlyOff().length > 0);
      if (fall) {
        var live = rows().filter(function (tr) { return !box(tr).disabled; });
        fall.checked = live.length > 0 && live.every(function (tr) { return box(tr).checked; });
      }
    };
    if (fall) fall.addEventListener('change', function () {
      rows().forEach(function (tr) { if (!box(tr).disabled) box(tr).checked = fall.checked; });
      fsync();
    });
    ff.addEventListener('change', fsync);
    fsync();
    ff.addEventListener('submit', function (ev) {
      ev.preventDefault();
      var files = [];
      rows().forEach(function (tr) {
        var r = { path: tr.dataset.path };
        // a file of a package left out keeps its own rule as it was
        r.off = tr.hasAttribute('data-pkg-off') ? tr.dataset.was === 'off' : !box(tr).checked;
        var n = $('select[name=notify]', tr).value;
        if (n) r.notify = n;
        var d = parseInt($('input[name=keep_days]', tr).value, 10), m = parseInt($('input[name=keep_min]', tr).value, 10);
        if (d > 0) r.keep_days = d;
        if (m > 0) r.keep_min = m;
        if (r.off || r.notify || r.keep_days || r.keep_min) files.push(r);
      });
      var off = newlyOff();
      if (off.length && !confirm('다음 파일을 파일백업에서 뺄까요? 이후 바뀌어도 사본을 남기지 않습니다.\n' +
        off.map(function (tr) { return tr.dataset.path; }).join('\n'))) return;
      var btn = $('button', ff);
      btn.disabled = true;
      api('POST', '/v1/conf-policies/apply', { hosts: [ff.dataset.host], policy: { files: files }, fields: ['files'] }).then(function () {
        location.reload();
      }).catch(function (x) { showErr(ferr, x.message); btn.disabled = false; });
    });
  }

  var pf = $('[data-conf-policy-form]');
  if (!pf) return;
  var pe = pf.elements, perr = $('[data-form-error]', pf), all = $('[data-conf-all]', pf);
  function picked() { return $$('input[name=hosts]:checked', pf); }
  function sync() {
    var n = picked().length, cnt = $('[data-conf-count]', pf), warn = $('[data-conf-admin-off]', pf);
    if (pe.location) {
      var lv = pe.location.value;
      $$('[data-loc-s3]', pf).forEach(function (el) { el.hidden = !(lv === 's3' || lv === 'both'); });
      $$('[data-loc-local]', pf).forEach(function (el) { el.hidden = !(lv === 'local' || lv === 'both'); });
      var note = $('[data-loc-note]', pf); if (note) note.hidden = !lv;
    }
    if (cnt) cnt.textContent = n + '대 선택';
    var less = (pe.enabled && pe.enabled.value === 'off') || (pe.off_mode && pe.off_mode.value === 'set' && $$('input[name=off]:checked', pf).length > 0);
    if (warn) warn.hidden = !(less && picked().some(function (c) { return c.hasAttribute('data-admin-off'); }));
  }
  if (all) all.addEventListener('change', function () {
    $$('input[name=hosts]', pf).forEach(function (c) { c.checked = all.checked; });
    sync();
  });
  pf.addEventListener('change', sync);
  sync();
  pf.addEventListener('submit', function (ev) {
    ev.preventDefault();
    if (!pe.enabled) return;
    var hosts = picked().map(function (c) { return c.value; });
    if (!hosts.length) { showErr(perr, '서버를 고르세요'); return; }
    var pol = {}, fields = [];
    if (pe.enabled.value) { pol.enabled = pe.enabled.value === 'on'; fields.push('enabled'); }
    ['interval_min', 'keep_days', 'keep_min'].forEach(function (n) {
      if (pe[n].value !== '') { pol[n] = parseInt(pe[n].value, 10) || 0; fields.push(n); }
    });
    if (pe.notify.value !== '-') { pol.notify = pe.notify.value; fields.push('notify'); }
    if (pe.location && pe.location.value) {
      var loc = pe.location.value;
      pol.location = loc; fields.push('location');
      if (loc !== 'local') { pol.storage = pe.storage.value; fields.push('storage'); }
      if (loc !== 's3') {
        pol.local_path = pe.local_path.value.trim();
        pol.local_keep = parseInt(pe.local_keep.value, 10) || 0;
        pol.local_max_mb = parseInt(pe.local_max_mb.value, 10) || 0;
        fields.push('local_path', 'local_keep', 'local_max_mb');
      }
      if (loc === 'local' && !confirm(hosts.length + '대의 파일 사본을 서버 디스크에만 둡니다. 서버를 잃으면 사본도 잃습니다. 계속할까요?')) return;
    }
    if (pe.off_mode && pe.off_mode.value === 'set') {
      pol.off = $$('input[name=off]:checked', pf).map(function (c) { return c.value; }); fields.push('off');
    }
    if (pe.extra_paths_mode && pe.extra_paths_mode.value === 'set') {
      pol.extra_paths = pe.extra_paths.value.split('\n').map(function (l) { return l.trim(); }).filter(Boolean); fields.push('extra_paths');
      // text files: no keys to mask (docs/conf-backup-redesign.md 3.2)
      var text = pol.extra_paths.filter(function (p) { return !/\.(cnf|ini|ya?ml|env)$/.test(p) && p.indexOf('/etc/sysconfig/') !== 0; });
      if (text.length && !confirm('text 형식 파일은 값을 가리지 않고 그대로 보관합니다:\n' + text.join('\n') + '\n비밀이 없는 파일만 넣으세요. 계속할까요?')) return;
    }
    if (pe.extra_keys_mode && pe.extra_keys_mode.value === 'set') {
      pol.extra_keys = pe.extra_keys.value.split(',').map(function (k) { return k.trim(); }).filter(Boolean); fields.push('extra_keys');
    }
    if (!fields.length) { showErr(perr, '바꿀 항목을 고르세요'); return; }
    if (pol.enabled === false && !confirm(hosts.length + '대의 파일백업을 끌까요? 이후 파일 변경은 사본을 남기지 않습니다.')) return;
    api('POST', '/v1/conf-policies/apply', { hosts: hosts, policy: pol, fields: fields }).then(function () {
      location.href = '/policies?tab=file&' + hosts.map(function (h) { return 'host=' + encodeURIComponent(h); }).join('&');
    }).catch(function (x) { showErr(perr, x.message); });
  });
});

function waitJob(id, tries) {
  return new Promise(function (resolve, reject) {
    (function poll(n) {
      api('GET', '/v1/jobs/' + encodeURIComponent(id), undefined, true).then(function (d) {
        var j = d.job;
        if (j.state === 'SUCCEEDED') return resolve(j.result);
        if (jobTerminal.indexOf(j.state) >= 0) return reject(new Error((jobStateKo[j.state] || j.state) + (j.message ? ': ' + j.message : '')));
        if (n <= 0) return reject(new Error('agent가 응답하지 않습니다 (' + id + ')'));
        setTimeout(function () { poll(n - 1); }, 1000);
      }).catch(reject);
    })(tries);
  });
}

// the manual backup page (docs/webui.md 6.3): a backup job, confirmed in a dialog
document.addEventListener('DOMContentLoaded', function () {
  var page = $('[data-backupnew-page]');
  if (!page) return;
  var f = $('[data-backupnew]', page), e = f.elements, rules = rulesOf(page), user = page.dataset.user;
  var msg = $('[data-rule-msg]', f), next = $('[data-next]', f), cmd = $('[data-cmd]', f);

  function info() {
    var o = e.host.options[e.host.selectedIndex];
    return o ? { host: o.value, env: o.dataset.env, engine: o.dataset.engine || '', offline: !!o.dataset.offline } : null;
  }
  function rule(h) { return h ? rules['backup|' + h.env + '||'] || null : null; }

  function build() {
    var h = info();
    var p = { engine: h ? h.engine : '', method: e.method.value, note: e.note.value.trim(), location: e.location.value };
    if (p.location !== 'local' && e.storage.value) p.storage = e.storage.value;
    if (p.location !== 's3' && e.local_path.value.trim() && e.local_path.value.trim() !== '/backup') p.local_path = e.local_path.value.trim();
    var r = { hostname: h ? h.host : '', type: 'backup', params: p };
    var nb = e.not_before.value ? new Date(kstISO(e.not_before.value)) : null;
    if (nb) r.not_before = nb.toISOString();
    if (e.not_after.value) r.not_after = new Date((nb || new Date()).getTime() + parseInt(e.not_after.value, 10) * 3600e3).toISOString();
    return r;
  }

  function render() {
    var h = info();
    var phys = $('[data-mysql-only]', e.method);
    if (phys) {
      phys.disabled = !(h && (h.engine === 'mysql' || h.engine === 'postgresql'));
      if (phys.disabled && e.method.value === 'physical') e.method.value = 'logical';
    }
    var ms = h && h.engine === 'mssql', nat = $('[data-mssql-only]', e.method), logi = $('option[value=logical]', e.method);
    if (nat && logi) { // mssql takes only its own BACKUP DATABASE (docs/windows-mssql.md 5.2)
      nat.disabled = !ms;
      logi.disabled = !!ms;
      if (ms) e.method.value = 'native';
      else if (e.method.value === 'native') e.method.value = 'logical';
    }
    var r = rule(h), stop = [], warn = [];
    if (!h) stop.push('엔진이 설치된 서버가 없습니다');
    else {
      if (r && r.err) stop.push(r.err);
      else if (r && !r.ok) stop.push(h.env + '에서 ' + r.role + ' 역할이 필요합니다');
      if (h.offline) warn.push(h.host + '는 오프라인입니다. 다시 연결되면 시작합니다');
    }
    if (!e.note.value.trim()) stop.push('메모를 적으세요 (왜 DB백업하는지)');
    showErr(msg, stop.concat(warn).join(' · '));
    msg.className = stop.length ? 'err' : 'note-warn';
    next.disabled = stop.length > 0;

    var req = build(), p = req.params;
    var parts = ['dbactl backup run --host ' + req.hostname, '--engine ' + p.engine, "--note '" + p.note.replace(/'/g, '') + "'"];
    if (p.method !== 'logical') parts.push('--method ' + p.method);
    if (p.location !== 's3') parts.push('--location ' + p.location);
    if (p.storage) parts.push('--storage ' + p.storage);
    if (p.local_path) parts.push('--local-path ' + p.local_path);
    if (req.not_before || e.not_after.value) parts = ['dbactl job create --type backup --host ' + req.hostname, "--params '" + JSON.stringify(p) + "'"].concat(
      req.not_before ? ['--not-before ' + kstRFC3339(new Date(req.not_before))] : [],
      e.not_after.value ? ['--not-after ' + (req.not_before ? kstRFC3339(new Date(req.not_after)) : '+' + e.not_after.value)] : []);
    if (r && r.confirm) parts.push('--confirm ' + req.hostname);
    cmd.textContent = parts.join(' ');
  }

  var dlg = $('#confirm-dialog');
  f.addEventListener('submit', function (ev) {
    ev.preventDefault();
    if (next.disabled) return;
    var h = info(), r = rule(h) || {}, req = build(), p = req.params, later = !!req.not_before;
    $('[data-c-title]', dlg).textContent = h.env + ' 서버의 수동 DB백업을 ' + (later ? '예약합니다' : '시작합니다');
    dlg.classList.toggle('danger-dialog', !!r.confirm);
    var ul = $('[data-c-list]', dlg);
    clearNode(ul);
    ul.appendChild(el('li', {}, ['대상 ', el('b', { class: 'mono', text: h.host }), ' · ' + engName(h.engine) + ' 수동 전체 DB백업 (' + ({ physical: '물리', native: '네이티브' }[p.method] || '논리') + ', ' +
      ({ s3: 'S3', local: '로컬', both: '로컬+S3' }[p.location] || 'S3') + (p.storage ? ' ' + p.storage : '') + ') · 메모: ' + p.note]));
    ul.appendChild(el('li', { text: (later ? kstText(new Date(req.not_before)) + ' KST에 시작' : '지금 시작') +
      (req.not_after ? ', ' + kstText(new Date(req.not_after)) + '까지 시작하지 못하면 만료' : '') }));
    ul.appendChild(el('li', { text: (h.engine === 'mysql' ? '서비스는 멈추지 않습니다. 시작할 때 잠깐 쓰기를 잠가 일관된 시점을 잡습니다' : h.engine === 'mssql' ? '서비스는 멈추지 않습니다. 로그 백업 사슬은 끊지 않습니다(COPY_ONLY)' : '서비스는 멈추지 않습니다') + '. 직접 지울 때까지 남습니다' }));
    ul.appendChild(el('li', {}, ['감사 로그에 ', el('b', { text: user + ' (웹)' }), '으로 남습니다']));
    var box = $('[data-c-confirm]', dlg), inp = $('input', box), go = $('[data-c-go]', dlg), err = $('[data-c-error]', dlg);
    box.hidden = !r.confirm;
    inp.value = '';
    showErr(err, '');
    $('[data-c-host]', dlg).textContent = h.host;
    go.textContent = later ? '예약' : '시작';
    go.className = 'btn ' + (r.confirm ? 'danger' : 'primary');
    var ready = function () { go.disabled = !!r.confirm && inp.value.trim() !== h.host; };
    inp.oninput = ready;
    ready();
    go.onclick = function () {
      go.disabled = true;
      var body = build();
      if (r.confirm) body.confirm = inp.value.trim();
      api('POST', '/v1/jobs', body).then(function (j) { location.href = '/jobs/' + encodeURIComponent(j.id); })
        .catch(function (x) { showErr(err, x.message); go.disabled = false; });
    };
    dlg.showModal();
    if (r.confirm) inp.focus();
  });

  f.addEventListener('change', render);
  f.addEventListener('input', render);
  render();
});

// the config apply page (docs/config-apply.md 10): a config_apply job, confirmed in a dialog
document.addEventListener('DOMContentLoaded', function () {
  var page = $('[data-configapply-page]');
  if (!page) return;
  var f = $('[data-configapply]', page), e = f.elements, rules = rulesOf(page), user = page.dataset.user;
  var presets = {};
  try { presets = JSON.parse(page.dataset.presets || '{}'); } catch (x) { presets = {}; }
  var msg = $('[data-rule-msg]', f), next = $('[data-next]', f), cmd = $('[data-cmd]', f);
  var help = {
    mysql: 'my.cnf [mysqld] 옵션. 동적 변수는 SET GLOBAL로 바로, 나머지는 재시작이 필요합니다. 예: long_query_time=2',
    postgresql: 'conf.d/zz-config-apply.conf에 씁니다. reload로 반영되고 shared_buffers·max_connections 등은 재시작이 필요합니다. 예: work_mem=8MB',
    mongodb: 'mongod.conf 점 표기 키. setParameter.*, systemLog.verbosity, operationProfiling.slowOpThresholdMs는 바로, 나머지는 재시작이 필요합니다. 예: operationProfiling.slowOpThresholdMs=250',
    mssql: 'sp_configure 옵션. 대부분 RECONFIGURE로 바로, user connections 같은 일부는 서비스 재시작(SQL Server Agent 포함)이 필요합니다. 예: cost threshold for parallelism=30'
  };

  function info() {
    var o = e.host.options[e.host.selectedIndex];
    return o ? { host: o.value, env: o.dataset.env, engine: o.dataset.engine || '', offline: !!o.dataset.offline } : null;
  }
  function parseSet() {
    var set = {}, bad = [];
    e.set.value.split('\n').forEach(function (l) {
      l = l.trim();
      if (!l || l.charAt(0) === '#') return;
      var i = l.indexOf('=');
      if (i <= 0) { bad.push(l); return; }
      set[l.slice(0, i).trim()] = l.slice(i + 1).trim();
    });
    return { set: set, bad: bad };
  }
  function restart() { return !!e.restart.checked; }
  // other servers of the same engine: picking any makes a rollout (docs/config-apply.md 10.1)
  var more = $('[data-more-hosts]', f), moreList = $('[data-more-list]', f);
  function fillMore() {
    var h = info();
    clearNode(moreList);
    var n = 0;
    Array.prototype.forEach.call(e.host.options, function (o) {
      if (!h || o.value === h.host || o.dataset.engine !== h.engine || h.engine === 'mssql') return;
      n++;
      moreList.appendChild(el('label', { class: 'facet' }, [el('input', { type: 'checkbox', name: 'more', value: o.value }), ' ' + o.textContent]));
    });
    more.hidden = n === 0;
  }
  function others() {
    return Array.prototype.map.call(f.querySelectorAll('input[name=more]:checked'), function (c) { return c.value; });
  }
  function reviewURL() {
    var h = info(), q = new URLSearchParams(), set = parseSet().set;
    q.append('a', 'config');
    [h.host].concat(others()).forEach(function (x) { q.append('h', x); });
    Object.keys(set).sort().forEach(function (k) { q.append('s', k + '=' + set[k]); });
    if (restart()) q.append('restart', '1');
    return '/packages/' + encodeURIComponent(h.engine) + '/review?' + q.toString();
  }
  function rule(h) { return h ? rules[h.env + '|' + restart()] || null : null; }
  function build() {
    var h = info(), p = { engine: h ? h.engine : '', set: parseSet().set };
    if (restart()) p.restart = true;
    var r = { hostname: h ? h.host : '', type: 'config_apply', params: p };
    var nb = e.not_before.value ? new Date(kstISO(e.not_before.value)) : null;
    if (nb) r.not_before = nb.toISOString();
    if (e.not_after.value) r.not_after = new Date((nb || new Date()).getTime() + parseInt(e.not_after.value, 10) * 3600e3).toISOString();
    return r;
  }
  function fillPresets() {
    var h = info(), cur = e.preset.value;
    while (e.preset.options.length > 1) e.preset.remove(1);
    Object.keys(presets).sort().forEach(function (n) {
      if (h && presets[n].engine === h.engine) e.preset.appendChild(el('option', { value: n, text: n }));
    });
    e.preset.value = presets[cur] && h && presets[cur].engine === h.engine ? cur : '';
    $('[data-preset-field]', f).hidden = e.preset.options.length <= 1;
  }
  function render() {
    var h = info();
    $('[data-engine-help]', f).textContent = h ? help[h.engine] || '' : '';
    $('[data-restart-field]', f).hidden = !h;
    var r = rule(h), ps = parseSet(), stop = [], warn = [];
    if (!h) stop.push('agent가 관리하는 엔진이 있는 서버가 없습니다');
    else {
      if (r && r.err) stop.push(r.err);
      else if (r && !r.ok) stop.push(h.env + '에서 ' + r.role + ' 역할이 필요합니다');
      if (h.offline) warn.push(h.host + '는 오프라인입니다. 다시 연결되면 시작합니다');
    }
    if (ps.bad.length) stop.push('이름=값 형식이 아닌 줄: ' + ps.bad.join(', '));
    else if (!Object.keys(ps.set).length) stop.push('바꿀 값을 적으세요');
    var roll = others().length > 0;
    if (roll && e.not_before.value) stop.push('롤아웃은 시작 칸을 비우고 다음 화면에서 시작 시점(즉시·각 서버의 유지관리 시간)을 고르세요');
    showErr(msg, stop.concat(warn).join(' · '));
    msg.className = stop.length ? 'err' : 'note-warn';
    next.disabled = stop.length > 0;
    next.textContent = roll ? '다음: 롤아웃 확인 (' + (others().length + 1) + '대)' : '다음: 확인';

    var req = build(), p = req.params;
    var parts = ['dbactl conf apply ' + req.hostname, '--engine ' + p.engine];
    Object.keys(p.set).sort().forEach(function (k) { parts.push("--set '" + (k + '=' + p.set[k]).replace(/'/g, '') + "'"); });
    if (p.restart) parts.push('--restart');
    if (req.not_before) parts.push('--not-before ' + kstRFC3339(new Date(req.not_before)));
    if (r && r.confirm) parts.push('--confirm ' + req.hostname);
    cmd.textContent = parts.join(' ');
  }

  e.preset.addEventListener('change', function () {
    var pr = presets[e.preset.value];
    if (pr) e.set.value = Object.keys(pr.set).sort().map(function (k) { return k + '=' + pr.set[k]; }).join('\n');
  });
  e.host.addEventListener('change', fillPresets);
  e.host.addEventListener('change', function () { fillMore(); render(); });
  fillMore();

  var dlg = $('#confirm-dialog');
  f.addEventListener('submit', function (ev) {
    ev.preventDefault();
    if (next.disabled) return;
    if (others().length) { location.href = reviewURL(); return; }
    var h = info(), r = rule(h) || {}, req = build(), p = req.params, later = !!req.not_before;
    $('[data-c-title]', dlg).textContent = h.env + ' 서버의 ' + engName(h.engine) + ' 설정을 ' + (later ? '바꾸도록 예약합니다' : '바꿉니다');
    dlg.classList.toggle('danger-dialog', !!r.confirm);
    var ul = $('[data-c-list]', dlg);
    clearNode(ul);
    ul.appendChild(el('li', {}, ['대상 ', el('b', { class: 'mono', text: h.host }), ' · ' + h.engine]));
    Object.keys(p.set).sort().forEach(function (k) { ul.appendChild(el('li', { class: 'mono', text: k + ' = ' + p.set[k] })); });
    ul.appendChild(el('li', { text: p.restart ? '재시작이 필요한 값이면 서비스를 재시작합니다(그동안 접속이 끊깁니다)' :
      '재시작이 필요한 값이 있으면 아무것도 바꾸지 않고 실패합니다' }));
    ul.appendChild(el('li', { text: (later ? kstText(new Date(req.not_before)) + ' KST에 시작' : '지금 시작') +
      (req.not_after ? ', ' + kstText(new Date(req.not_after)) + '까지 시작하지 못하면 만료' : '') }));
    ul.appendChild(el('li', {}, ['감사 로그에 ', el('b', { text: user + ' (웹)' }), '으로 남습니다']));
    var box = $('[data-c-confirm]', dlg), inp = $('input', box), go = $('[data-c-go]', dlg), err = $('[data-c-error]', dlg);
    box.hidden = !r.confirm;
    inp.value = '';
    showErr(err, '');
    $('[data-c-host]', dlg).textContent = h.host;
    go.textContent = later ? '예약' : '적용';
    go.className = 'btn ' + (r.confirm ? 'danger' : 'primary');
    var ready = function () { go.disabled = !!r.confirm && inp.value.trim() !== h.host; };
    inp.oninput = ready;
    ready();
    go.onclick = function () {
      go.disabled = true;
      var body = build();
      if (r.confirm) body.confirm = inp.value.trim();
      api('POST', '/v1/jobs', body).then(function (j) { location.href = '/jobs/' + encodeURIComponent(j.id); })
        .catch(function (x) { showErr(err, x.message); go.disabled = false; });
    };
    dlg.showModal();
    if (r.confirm) inp.focus();
  });

  f.addEventListener('change', render);
  f.addEventListener('input', render);
  fillPresets();
  render();
});

// the mask set page (docs/masking.md 5): rules as dbactl mask set --rule writes them
function parseMaskRule(engine, line) {
  var i = line.indexOf('=');
  if (i <= 0) throw new Error(line + ': db.table.column=방법 형식이 아닙니다');
  var path = line.slice(0, i).trim(), method = line.slice(i + 1).trim(), value = '';
  var j = method.indexOf(':');
  if (j >= 0) { value = method.slice(j + 1); method = method.slice(0, j); }
  var p = path.split('.'), r = { method: method };
  if (value) r.value = value;
  if ((engine === 'postgresql' || engine === 'mssql') && p.length === 4) { r.db = p[0]; r.table = p[1] + '.' + p[2]; r.column = p[3]; }
  else if (engine === 'mongodb' && p.length >= 3) { r.db = p[0]; r.table = p[1]; r.column = p.slice(2).join('.'); }
  else if (p.length === 3) { r.db = p[0]; r.table = p[1]; r.column = p[2]; }
  else throw new Error(line + ': db.table.column 형식이 아닙니다');
  return r;
}
document.addEventListener('DOMContentLoaded', function () {
  var f = $('[data-mask-form]');
  if (!f) return;
  var e = f.elements, err = $('[data-mask-err]', f);
  f.addEventListener('submit', function (ev) {
    ev.preventDefault();
    showErr(err, '');
    var name = e.name.value.trim(), rules = [];
    try {
      e.rules.value.split('\n').forEach(function (l) {
        l = l.trim();
        if (l && l.charAt(0) !== '#') rules.push(parseMaskRule(e.engine.value, l));
      });
    } catch (x) { showErr(err, x.message); return; }
    if (!name) { showErr(err, '이름을 적으세요'); return; }
    if (!rules.length) { showErr(err, '규칙이 없습니다'); return; }
    var save = $('[data-mask-save]', f);
    save.disabled = true;
    api('PUT', '/v1/mask-sets/' + encodeURIComponent(name), { engine: e.engine.value, rules: rules, note: e.note.value.trim() })
      .then(function () { location.href = '/masks?name=' + encodeURIComponent(name); })
      .catch(function (x) { showErr(err, x.message); save.disabled = false; });
  });
  var del = $('[data-mask-delete]', f);
  if (del) del.addEventListener('click', function () {
    var name = e.name.value.trim();
    confirmBox({ title: '마스킹 묶음 ' + name + '을(를) 지웁니다', go: '삭제', danger: true, items: ['되돌릴 수 없습니다'] }).then(function (ok) {
      if (ok === null) return;
      api('DELETE', '/v1/mask-sets/' + encodeURIComponent(name))
        .then(function () { location.href = '/masks'; })
        .catch(function (x) { showErr(err, x.message); });
    });
  });
});

// ---------- server edit (docs/server-edit.md 2.2): actions per program, versions from one job ----------
document.addEventListener('DOMContentLoaded', function () {
  var mf = $('[data-maint]');
  if (mf) {
    var host = mf.dataset.maint, medit = $('[data-maint-edit]', mf);
    if (medit) medit.addEventListener('click', function () { $('[data-maint-form]', mf).hidden = false; medit.hidden = true; });
    var save = function (win) {
      api('PUT', '/v1/agents/' + encodeURIComponent(host) + '/maintenance', { window: win }).then(function () {
        location.reload();
      }).catch(function (x) { alert(x.message); });
    };
    mf.addEventListener('submit', function (ev) { ev.preventDefault(); save(mf.elements.window.value.trim()); });
    var mdef = $('[data-maint-default]', mf);
    if (mdef) mdef.addEventListener('click', function () { save(''); });
  }
  // major upgrade check and FCV (docs/major-upgrade.md 7)
  var xf = $('[data-major-check]');
  if (xf) {
    var merr = $('[data-major-err]', xf), xhost = xf.dataset.majorCheck;
    var go = function (body) {
      merr.hidden = true;
      api('POST', '/v1/jobs', body).then(function (j) { location.href = '/jobs/' + encodeURIComponent(j.id); })
        .catch(function (x) { merr.textContent = x.message; merr.hidden = false; });
    };
    xf.addEventListener('submit', function (ev) {
      ev.preventDefault();
      var t = (xf.elements.target.value || '').split('@');
      go({ hostname: xhost, type: 'upgrade_check', params: { program: t[0], repo: t[1] } });
    });
    var fb = $('[data-fcv]', xf);
    if (fb) fb.addEventListener('click', function () {
      var c = prompt('MongoDB featureCompatibilityVersion을 실행 중인 메이저로 올립니다. 올린 뒤에는 이전 메이저로 돌아갈 수 없습니다.\n계속하려면 서버 이름 ' + xhost + '을 입력하세요.');
      if (c === null) return;
      go({ hostname: xhost, type: 'mongodb_fcv', params: {}, confirm: c.trim() });
    });
  }

  // server page: automatic minor upgrade (docs/server-maintenance.md 3)
  var af = $('[data-auto-upgrade]');
  if (af) {
    var aedit = $('[data-auto-edit]', af);
    if (aedit) aedit.addEventListener('click', function () { $('[data-auto-form]', af).hidden = false; aedit.hidden = true; });
    af.addEventListener('submit', function (ev) {
      ev.preventDefault();
      api('PUT', '/v1/agents/' + encodeURIComponent(af.dataset.autoUpgrade) + '/auto-upgrade', { mode: af.elements.mode.value }).then(function () {
        location.reload();
      }).catch(function (x) { alert(x.message); });
    });
  }
  // server page: pending maintenance (docs/server-maintenance.md 4)
  var pf = $('[data-pending]');
  if (pf) {
    var pend = function () {
      var n = $$('[data-pending-pick]', pf).filter(function (c) { return c.checked; }).length;
      $$('[data-pending-go]', pf).forEach(function (b) { b.disabled = n === 0; });
    };
    pf.addEventListener('change', pend);
    pend();
  }

  var f = $('[data-edit]');
  if (!f) return;
  var msg = $('[data-versions-msg]', f), down = $('[data-down]', f);
  // repo -> PkgVersionsResult; the agent's inventory gives most of them (docs/server-maintenance.md 5)
  var results = JSON.parse(f.dataset.versions || '{}');
  var rows = $$('[data-row]', f);

  function fill(row) {
    var act = $('[data-action]', row).value;
    var vsel = $('[data-version]', row), rsel = $('[data-repo-select]', row), msel = $('[data-major-select]', row);
    if (rsel) { rsel.disabled = act !== 'install'; vsel.dataset.repo = rsel.value; }
    // a major upgrade picks its repository; the versions are that repository's
    if (msel) { msel.hidden = msel.disabled = act !== 'major'; vsel.dataset.repo = act === 'major' ? msel.value : vsel.dataset.home; }
    vsel.disabled = act !== 'install' && act !== 'update' && act !== 'major';
    // the first option names the newest of the row's own repository: not that of a major's target
    var first = vsel.options[0];
    if (first.dataset.label === undefined) first.dataset.label = first.textContent;
    first.textContent = act === 'major' ? '저장소 최신' : first.dataset.label;
    var res = results[vsel.dataset.repo];
    if (!res || res.error) {
      if (vsel.dataset.filled !== vsel.dataset.repo) while (vsel.options.length > 1) vsel.remove(1);
      return;
    }
    vsel.dataset.filled = vsel.dataset.repo;
    var keep = vsel.value, inst = row.dataset.installed ? res.installed : '';
    while (vsel.options.length > 1) vsel.options[1].parentNode.removeChild(vsel.options[1]);
    var vs = (res.versions || []).slice().reverse(); // newest first
    vs.forEach(function (v, i) {
      if (act === 'update' && inst && !down.checked && cmpNewer(v.evr, inst) <= 0) return;
      var label = v.label ? v.label + (v.evr === inst ? ' · 설치됨' : '')
        : v.evr + (i === 0 ? ' · 최신' : '') + (v.evr === inst ? ' · 설치됨' : '');
      var o = el('option', { value: v.evr });
      if (!keep && v.recommended && (act !== 'update' || !inst || cmpNewer(v.evr, inst) > 0)) o.selected = true;
      if (v.backup && !v.backup.ok) { if (!v.label) label += ' · DB백업 도구 없음'; if (v.backup.need) label += ' (' + v.backup.need + ')'; o.disabled = true; }
      o.textContent = label;
      if (v.evr === keep || shortEVR(v.evr) === keep) o.selected = true;
      vsel.appendChild(o);
    });
  }
  function fillAll() { rows.forEach(fill); }
  f.addEventListener('change', function () { fillAll(); });
  fillAll();

  var all = JSON.parse(f.dataset.repos || '[]');
  function known() {
    var at = Object.keys(results).map(function (k) { return results[k].at; }).filter(Boolean).sort();
    return at.length ? 'agent가 ' + at[0] + '에 조회한 목록 · ' : '';
  }
  // ask the agent: the repositories the inventory does not list, or all of them again
  function ask(repos) {
    if (!repos.length) { msg.textContent = known(); return; }
    msg.textContent = f.dataset.host + '에서 ' + repos.join(', ') + ' 버전 목록을 불러오는 중… (비워 두면 저장소 최신)';
    api('POST', '/v1/jobs', { hostname: f.dataset.host, type: 'pkg_versions', params: { repos: repos },
      not_after: new Date(Date.now() + 10 * 60e3).toISOString() }).then(function (j) { return waitJob(j.id, 90); }).then(function (res) {
      var bad = [];
      (res.results || []).forEach(function (r) {
        if (r.error) { bad.push(r.repo + ': ' + r.error); if (!results[r.repo]) results[r.repo] = r; return; }
        var old = results[r.repo];
        if (old && old.versions) { // keep the labels (권장, 사용 중); the agent's answer is the list
          var lab = {};
          old.versions.forEach(function (v) { lab[v.evr] = v; });
          r.versions.forEach(function (v) { if (lab[v.evr]) { v.label = lab[v.evr].label; } });
        }
        results[r.repo] = r;
      });
      msg.textContent = bad.length ? '일부 목록을 불러오지 못했습니다 · ' + bad.join(' · ') : '방금 조회한 목록';
      fillAll();
    }).catch(function (x) { msg.textContent = '버전 목록을 불러오지 못했습니다: ' + x.message + ' · 비워 두면 저장소 최신으로 갑니다'; });
  }
  ask(all.filter(function (r) { return !results[r]; }));
  var reload = $('[data-versions-reload]', f);
  if (reload) reload.addEventListener('click', function () { ask(all); });
});

// cmpNewer compares two EVRs roughly (digits as numbers); the server checks again.
function cmpNewer(a, b) {
  var pa = (a || '').split(/[^0-9]+/).filter(Boolean), pb = (b || '').split(/[^0-9]+/).filter(Boolean);
  for (var i = 0; i < Math.max(pa.length, pb.length); i++) {
    var x = parseInt(pa[i] || '0', 10), y = parseInt(pb[i] || '0', 10);
    if (x !== y) return x < y ? -1 : 1;
  }
  return 0;
}

// ---------- server review (docs/server-edit.md 2.3): apply the change ----------
document.addEventListener('DOMContentLoaded', function () {
  var page = $('[data-review]');
  if (!page) return;
  var f = $('[data-apply]', page), err = $('[data-apply-err]', f);
  function cmds() {
    var w = $('input[name=when]:checked', f), cb = f.elements.conf_backup;
    var on = !cb || cb.checked;
    $$('[data-cmd-for]', f).forEach(function (c) {
      c.hidden = !w || c.dataset.cmdFor !== w.value;
      // the commands are planned with the file backup; dbactl takes it unless told not to
      if (c.dataset.base === undefined) c.dataset.base = c.textContent;
      c.textContent = on ? c.dataset.base : c.dataset.base.replace(/^(dbactl change apply \S+ \S+ \S+ \S+)/, '$1 --no-conf-backup');
      if (f.elements.db_backup && f.elements.db_backup.checked) c.textContent = c.textContent.replace(/^(dbactl change apply \S+ \S+ \S+ \S+)/, '$1 --db-backup');
    });
    // the file backup step's row, and the step numbers after it
    var n = 0;
    $$('tbody tr', page).forEach(function (tr) {
      var skip = tr.hasAttribute('data-conf-step') && !on;
      tr.hidden = skip;
      var no = $('[data-step-no]', tr);
      if (!skip && no) no.textContent = String(++n);
    });
  }
  f.addEventListener('change', cmds);
  f.addEventListener('change', function () {
    var db = f.elements.db_backup, note = $('[data-db-backup-note]', f);
    if (db && note) note.hidden = !db.checked;
  });
  cmds();
  f.addEventListener('submit', function (ev) {
    ev.preventDefault();
    var w = $('input[name=when]:checked', f), btn = $('[data-apply-btn]', f);
    if (!w) { showErr(err, '시작 시점을 고르세요'); return; }
    var body = { hostname: page.dataset.host, items: JSON.parse(page.dataset.items || '[]'), when: w.value,
      conf_backup: !f.elements.conf_backup || f.elements.conf_backup.checked,
      db_backup: !!(f.elements.db_backup && f.elements.db_backup.checked) };
    if (f.elements.confirm) body.confirm = f.elements.confirm.value.trim();
    btn.disabled = true;
    showErr(err, '');
    api('POST', '/v1/changes', body).then(function (c) {
      location.href = '/changes/' + encodeURIComponent(c.id);
    }).catch(function (x) { showErr(err, x.message); btn.disabled = false; });
  });
});

// ---------- change progress (docs/server-edit.md 2.4) ----------
document.addEventListener('DOMContentLoaded', function () {
  document.addEventListener('click', function (ev) {
    var b = ev.target.closest && ev.target.closest('[data-cancel-change]');
    if (!b) return;
    if (!confirm('배포 ' + b.dataset.cancelChange + '의 시작하지 않은 단계를 취소할까요? 실행 중인 단계는 끝까지 갑니다.')) return;
    b.disabled = true;
    api('POST', '/v1/changes/' + encodeURIComponent(b.dataset.cancelChange) + '/cancel').then(function () {
      location.reload();
    }).catch(function (x) { alert(x.message); b.disabled = false; });
  });
});

// ---------- server list: remember the status | packages view (docs/package-view.md 3) ----------
document.addEventListener('DOMContentLoaded', function () {
  var nav = $('[data-server-view]');
  if (!nav) return;
  var links = $$('a', nav);
  links.forEach(function (a, i) {
    a.addEventListener('click', function () { store('dba.serverView', i === 1 ? 'packages' : 'status'); });
  });
  var q = new URLSearchParams(location.search);
  if (!q.has('view') && nav.dataset.serverView === 'status' && store('dba.serverView') === 'packages') {
    location.href = links[1].href;
  }
});

// ---------- package page: version bar widths (CSP: no style attributes) ----------
document.addEventListener('DOMContentLoaded', function () {
  $$('[data-flex]').forEach(function (e) { e.style.flex = e.dataset.flex; });
});

// ---------- package page: pick servers for a rollout (docs/package-view.md 5.2) ----------
document.addEventListener('DOMContentLoaded', function () {
  var f = $('[data-pick-form]');
  if (!f || !$('[data-pick-action]', f)) return;
  var boxes = $$('input[data-pick]', f), all = $('[data-pick-all]', f);
  var act = $('[data-pick-action]', f), vsel = $('[data-pick-version]', f), down = $('[data-pick-down]', f);
  var fit = $('[data-pick-fit]', f), msg = $('[data-pick-msg]', f), go = $('[data-pick-go]', f);
  // the agents' version lists merged by repository (docs/server-maintenance.md 5)
  var results = JSON.parse(f.dataset.versions || '{}'), loading = {};
  function picked() { return boxes.filter(function (b) { return b.checked; }); }
  function repoOf(ps) {
    var r = ps.length ? ps[0].dataset.repo : '';
    return ps.every(function (b) { return b.dataset.repo === r; }) ? r : '';
  }
  function fillVersions(ps) {
    var a = act.value, withVer = a === 'install' || a === 'update';
    $$('[data-pick-vbox]', f).forEach(function (e) { e.hidden = !withVer; });
    vsel.disabled = !withVer;
    if (!withVer) return;
    var repo = repoOf(ps), res = results[repo], keep = vsel.value;
    while (vsel.options.length > 1) vsel.options[1].parentNode.removeChild(vsel.options[1]);
    if (!repo) { msg.textContent = ps.length ? '저장소가 다른 서버가 섞여 있어 저장소 최신만 고를 수 있습니다' : ''; return; }
    if (!res) { msg.textContent = ''; return; }
    msg.textContent = res.error ? '버전 목록을 불러오지 못했습니다: ' + res.error : '';
    (res.versions || []).slice().reverse().forEach(function (v, i) {
      var o = el('option', { value: v.evr, text: v.label || (v.evr + (i === 0 ? ' · 최신' : '')) });
      if (v.evr === keep || (!keep && v.recommended)) o.selected = true;
      vsel.appendChild(o);
    });
  }
  // the version list comes from one of the picked servers, the lowest env first
  function loadVersions() {
    var ps = picked(), repo = repoOf(ps);
    if (!repo || results[repo] || loading[repo] || vsel.disabled) return;
    var rank = { dev: 0, stg: 1, prod: 2 };
    var host = ps.slice().sort(function (a, b) { return rank[a.dataset.env] - rank[b.dataset.env]; })[0].value;
    loading[repo] = true;
    msg.textContent = host + '에서 ' + repo + ' 버전 목록을 불러오는 중… (비워 두면 저장소 최신)';
    api('POST', '/v1/jobs', { hostname: host, type: 'pkg_versions', params: { repos: [repo] },
      not_after: new Date(Date.now() + 10 * 60e3).toISOString() }).then(function (j) { return waitJob(j.id, 90); }).then(function (res) {
      (res.results || []).forEach(function (r) { results[r.repo] = r; });
      loading[repo] = false;
      fillVersions(picked());
    }).catch(function (x) { loading[repo] = false; msg.textContent = '버전 목록을 불러오지 못했습니다: ' + x.message; });
  }
  function update() {
    var ps = picked(), a = act.value;
    var ok = ps.filter(function (b) { return (' ' + b.dataset.actions + ' ').indexOf(' ' + a + ' ') >= 0; }).length;
    $('[data-pick-n]', f).textContent = ps.length;
    fit.textContent = ps.length && ok < ps.length ? '가능 ' + ok + '대 / 제외 ' + (ps.length - ok) + '대' : '';
    go.disabled = ok === 0;
    boxes.forEach(function (b) { b.closest('tr').classList.toggle('sel', b.checked); });
    if (all) all.checked = ps.length > 0 && ps.length === boxes.length;
    fillVersions(ps);
  }
  f.addEventListener('change', function (ev) {
    if (ev.target === all) boxes.forEach(function (b) { b.checked = all.checked; });
    update();
  });
  vsel.addEventListener('focus', loadVersions);
  vsel.addEventListener('mousedown', loadVersions);
  if (down) down.addEventListener('change', update);
  update();
});

// ---------- rollout review: create it (docs/package-view.md 5.3) ----------
document.addEventListener('DOMContentLoaded', function () {
  var page = $('[data-rollout-review]');
  if (!page) return;
  var f = $('[data-rollout-apply]', page), err = $('[data-apply-err]', f), btn = $('[data-apply-btn]', f);
  var conf = f.elements.confirm, canApply = !btn.disabled;
  function show() {
    var w = $('input[name=when]:checked', f), v = w ? w.value : '';
    $$('[data-cmd-for]', f).forEach(function (c) { c.hidden = c.dataset.cmdFor !== v; });
    $$('[data-for-when]', page).forEach(function (t) { t.hidden = t.dataset.forWhen !== v; });
    btn.disabled = !canApply || (conf && conf.value.replace(/\s/g, '') !== conf.dataset.confirm);
  }
  f.addEventListener('change', show);
  f.addEventListener('input', show);
  show();
  f.addEventListener('submit', function (ev) {
    ev.preventDefault();
    var w = $('input[name=when]:checked', f);
    if (!w) { showErr(err, '시작 시점을 고르세요'); return; }
    var body = JSON.parse(page.dataset.request || '{}');
    body.when = w.value;
    body.max_parallel = parseInt(f.elements.max_parallel.value, 10) || 1;
    body.continue_on_failure = f.elements.on_failure.value === 'continue';
    body.no_env_order = !f.elements.env_order.checked;
    if (f.elements.confirm) body.confirm = f.elements.confirm.value.trim();
    btn.disabled = true;
    showErr(err, '');
    api('POST', '/v1/rollouts', body).then(function (ro) {
      location.href = '/rollouts/' + encodeURIComponent(ro.id);
    }).catch(function (x) { showErr(err, x.message); btn.disabled = false; });
  });
});

// ---------- rollout progress: cancel ----------
document.addEventListener('DOMContentLoaded', function () {
  document.addEventListener('click', function (ev) {
    var b = ev.target.closest && ev.target.closest('[data-cancel-rollout]');
    if (!b) return;
    if (!confirm('롤아웃 ' + b.dataset.cancelRollout + '의 끝나지 않은 서버를 모두 취소할까요? 실행 중인 단계는 끝까지 갑니다.')) return;
    b.disabled = true;
    api('POST', '/v1/rollouts/' + encodeURIComponent(b.dataset.cancelRollout) + '/cancel').then(function () {
      location.reload();
    }).catch(function (x) { alert(x.message); b.disabled = false; });
  });
});

// ---------- package page: recommended versions (docs/server-maintenance.md 6) ----------
document.addEventListener('DOMContentLoaded', function () {
  $$('[data-recommend]').forEach(function (f) {
    f.addEventListener('submit', function (ev) {
      ev.preventDefault();
      api('PUT', '/v1/recommendations', { program: f.dataset.program, repo: f.dataset.repo, version: f.elements.version.value }).then(function () {
        location.reload();
      }).catch(function (x) { alert(x.message); });
    });
    var clr = $('[data-recommend-clear]', f);
    if (clr) clr.addEventListener('click', function () {
      if (!confirm(f.dataset.program + ' ' + f.dataset.repo + '의 권장 버전을 해제할까요? 자동 마이너 업그레이드도 이 저장소에서는 멈춥니다.')) return;
      api('DELETE', '/v1/recommendations/' + encodeURIComponent(f.dataset.program) + '/' + encodeURIComponent(f.dataset.repo)).then(function () {
        location.reload();
      }).catch(function (x) { alert(x.message); });
    });
  });
});

// ---------- server page: DB 계정 (docs/credential-rotate.md 6) ----------
document.addEventListener('DOMContentLoaded', function () {
  $$('[data-cred-rotate]').forEach(function (b) {
    b.addEventListener('click', function () {
      var host = b.dataset.host, engine = b.dataset.credRotate;
      confirmBox({ title: host + '의 ' + engName(engine) + ' 계정 비밀번호를 모두 새로 바꿉니다', go: '바꾸기', host: b.dataset.confirm ? host : '',
        items: ['escrow에 먼저 맡기고 DB·로컬 파일·exporter 순서로 바꿉니다', '실패하면 이전 비밀번호로 되돌립니다'] }).then(function (typed) {
        if (typed === null) return;
        b.disabled = true;
        api('POST', '/v1/jobs', { hostname: host, type: 'credential_rotate', params: { engine: engine }, confirm: typed })
          .then(function (j) { location.href = '/jobs/' + encodeURIComponent(j.id); })
          .catch(function (x) { alert(x.message); b.disabled = false; });
      });
    });
  });
});

// ---------- restore page (docs/backup-redesign.md 10) ----------
document.addEventListener('DOMContentLoaded', function () {
  $$('[data-old-clean]').forEach(function (b) {
    b.addEventListener('click', function () {
      var host = b.dataset.host, path = b.dataset.oldClean;
      confirmBox({ title: host + '의 옛 데이터 디렉터리를 지웁니다', go: '삭제', danger: true, host: b.dataset.confirm ? host : '',
        items: [path, '되돌릴 수 없습니다'] }).then(function (typed) {
        if (typed === null) return;
        b.disabled = true;
        api('POST', '/v1/jobs', { hostname: host, type: 'restore_cleanup', params: { paths: [path] }, confirm: typed })
          .then(function (j) { location.href = '/jobs/' + encodeURIComponent(j.id); })
          .catch(function (x) { alert(x.message); b.disabled = false; });
      });
    });
  });

  var f = $('[data-restore-form]');
  if (!f) return;
  var e = f.elements, plan = null;
  var box = $('[data-plan]', f), list = $('[data-plan-checks]', f), sum = $('[data-plan-summary]', f);
  var cbox = $('[data-plan-confirm]', f), go = $('[data-plan-go]', f), err = $('[data-form-error]', f);
  var want = e.backup.dataset.want;
  function key() { return e.source.value; }
  function srcOpt() { return e.source.options[e.source.selectedIndex]; }
  function filterBackups() {
    var k = key(), first = null;
    $$('option', e.backup).forEach(function (o) {
      o.hidden = o.dataset.key !== k;
      o.disabled = o.hidden;
      if (!o.hidden && !first) first = o;
    });
    if (want) {
      e.backup.value = want;
      want = '';
    }
    var cur = e.backup.options[e.backup.selectedIndex];
    if ((!cur || cur.hidden) && first) e.backup.value = first.value;
  }
  function mode() { var m = $('input[name=mode]:checked', f); return m ? m.value : 'new-host'; }
  function sync() {
    var test = e.test.checked, eng = key().split('|')[1] || '';
    $$('[data-not-test]', f).forEach(function (x) { x.hidden = test; });
    var ms = eng === 'mssql'; // mssql: databases, not tables (docs/windows-mssql.md 5.3)
    $$('[data-mssql]', f).forEach(function (x) { x.hidden = !ms; });
    $$('[data-not-mssql]', f).forEach(function (x) { x.hidden = ms; });
    var cm = $('input[name=mode]:checked', f);
    if (cm && cm.parentNode.hidden) $('input[name=mode][value=new-host]', f).checked = true;
    $('[data-partial]', f).hidden = test || !(ms || mode() === 'partial');
    $('[data-include-label]', f).textContent = ms ? '대상 DB (쉼표로, 비우면 전부: shop, crm)' : eng === 'postgresql' ? '대상 DB (쉼표로: shop, crm)' : '대상 (쉼표로: app, app.users)';
    $('[data-target-label]', f).textContent = test ? '시험 서버 (데이터가 지워집니다)' : 'DB복구할 서버';
    $$('option', e.target).forEach(function (o) {
      o.disabled = (' ' + o.dataset.engines).indexOf(' ' + eng + ' ') < 0;
    });
    var t = e.target.options[e.target.selectedIndex];
    if (t && t.disabled) {
      var ok = $$('option', e.target).filter(function (o) { return !o.disabled; })[0];
      if (ok) e.target.value = ok.value;
    }
    plan = null;
    box.hidden = true;
    go.disabled = true;
  }
  function request() {
    var src = key().split('|'), r = { backup_id: e.backup.value, source_host: src[0], source_env: (srcOpt() || {}).dataset ? srcOpt().dataset.env : '' };
    if (e.until.value) r.until = kstISO(e.until.value);
    if (!e.test.checked) {
      r.mode = mode();
      if (r.mode === 'partial' || (key().split('|')[1] === 'mssql' && e.include.value.trim())) r.include = e.include.value.split(',').map(function (s) { return s.trim(); }).filter(Boolean);
      if (e.mask_set && e.mask_set.value) r.mask_set = e.mask_set.value;
      if (e.no_mask && e.no_mask.checked) r.no_mask = true;
    }
    return { hostname: e.target.value, restore: r, test: e.test.checked };
  }
  var label = { ok: '✓', warn: '!', error: '✕' };
  $('[data-plan-check]', f).addEventListener('click', function () {
    showErr(err, '');
    api('POST', '/v1/restores/plan', request()).then(function (p) {
      plan = p;
      list.textContent = '';
      p.checks.forEach(function (c) {
        var li = document.createElement('li');
        li.className = 'check-' + c.level;
        li.textContent = label[c.level] + ' ' + c.message;
        list.appendChild(li);
      });
      var bits = [];
      if (p.copy) bits.push('읽을 사본: ' + p.copy);
      if (p.chain && p.chain.length > 1) bits.push('체인 ' + p.chain.length + '개');
      if (p.bytes) bits.push('읽을 크기 ' + Math.round(p.bytes / 1048576) + ' MiB');
      if (p.role) bits.push('필요 권한 ' + p.role);
      sum.textContent = bits.join(' · ');
      cbox.hidden = !p.confirm;
      box.hidden = false;
      go.disabled = !p.ok;
    }).catch(function (x) { box.hidden = false; showErr(err, x.message); });
  });
  go.addEventListener('click', function () {
    if (!plan) return;
    var req = request(), p = plan.params || {}, params;
    if (req.test) {
      params = { engine: p.engine, source_host: p.source_host, source_env: p.source_env, backup_id: p.backup_id };
      if (p.until) params.until = p.until;
    } else {
      params = p;
    }
    go.disabled = true;
    api('POST', '/v1/jobs', { hostname: req.hostname, type: plan.job_type, params: params, confirm: e.confirm.value.trim() })
      .then(function (j) { location.href = '/jobs/' + encodeURIComponent(j.id); })
      .catch(function (x) { showErr(err, x.message); go.disabled = false; });
  });
  e.source.addEventListener('change', function () { filterBackups(); sync(); });
  ['backup', 'until', 'target', 'include', 'mask_set', 'no_mask'].forEach(function (n) { if (e[n]) e[n].addEventListener('change', sync); });
  e.test.addEventListener('change', sync);
  $$('input[name=mode]', f).forEach(function (x) { x.addEventListener('change', sync); });
  filterBackups();
  sync();
});

// ---------- storage page (docs/backup-redesign.md 11) ----------
document.addEventListener('DOMContentLoaded', function () {
  var sf = $('[data-storage-form]');
  if (sf) {
    var se = sf.elements, serr = $('[data-form-error]', sf);
    sf.addEventListener('submit', function (ev) {
      ev.preventDefault();
      var body = {};
      ['name', 'bucket', 'region', 'prefix', 'endpoint', 'sse', 'kms_key', 'note'].forEach(function (n) { body[n] = se[n].value.trim(); });
      api('PUT', '/v1/storages', body).then(function () { location.href = '/storage'; })
        .catch(function (x) { showErr(serr, x.message); });
    });
  }
  $$('[data-storage-delete]').forEach(function (b) {
    b.addEventListener('click', function () {
      var name = b.dataset.storageDelete;
      confirmBox({ title: '저장소 ' + name + '을(를) 지웁니다', go: '삭제', danger: true, items: ['버킷의 데이터는 그대로 둡니다'] }).then(function (ok) {
        if (ok === null) return;
        b.disabled = true;
        api('DELETE', '/v1/storages/' + encodeURIComponent(name)).then(function () { location.reload(); })
          .catch(function (x) { alert(x.message); b.disabled = false; });
      });
    });
  });
  var host = $('[data-check-host]'), path = $('[data-check-path]');
  $$('[data-storage-check]').forEach(function (b) {
    b.addEventListener('click', function () {
      if (!host || !host.value) { alert('확인할 서버가 없습니다'); return; }
      var p = { location: b.dataset.location };
      if (p.location === 'local') p.local_path = (path && path.value.trim()) || '/backup';
      else if (b.dataset.storageCheck && b.dataset.storageCheck !== 'default') p.storage = b.dataset.storageCheck;
      b.disabled = true;
      api('POST', '/v1/jobs', { hostname: host.value, type: 'storage_check', params: p })
        .then(function (j) { location.href = '/jobs/' + encodeURIComponent(j.id); })
        .catch(function (x) { alert(x.message); b.disabled = false; });
    });
  });
});

// ---------- 진단 (docs/diag.md 9) ----------
document.addEventListener('DOMContentLoaded', function () {
  var cap = $('form[data-diag-capture]');
  if (cap) {
    cap.addEventListener('submit', function (ev) {
      ev.preventDefault();
      var err = $('[data-err]', cap), btn = $('button[type=submit]', cap);
      var body = { hostname: cap.elements.hostname.value, engine: cap.elements.engine.value, note: cap.elements.note.value.trim() };
      if (cap.elements.run_time_sec.value) body.run_time_sec = parseInt(cap.elements.run_time_sec.value, 10);
      btn.disabled = true; showErr(err, '');
      api('POST', '/v1/diag/captures', body).then(function (j) { location.href = '/jobs/' + encodeURIComponent(j.id); })
        .catch(function (x) { showErr(err, x.message); btn.disabled = false; });
    });
  }
  $$('[data-diag-delete]').forEach(function (b) {
    b.addEventListener('click', function () {
      var id = b.dataset.diagDelete, host = b.dataset.host;
      confirmBox({ title: '진단 수집 ' + id + '을(를) 지웁니다', go: '삭제', danger: true, host: host,
        items: ['묶음과 행을 모두 지웁니다', '되돌릴 수 없습니다'] }).then(function (typed) {
        if (typed === null) return;
        b.disabled = true;
        api('DELETE', '/v1/diag/captures/' + encodeURIComponent(id)).then(function () { location.reload(); })
          .catch(function (x) { alert(x.message); b.disabled = false; });
      });
    });
  });
  var pol = $('form[data-diag-policy]');
  if (pol) {
    // a preset picked in the name box of a new row fills the rest of the row
    pol.addEventListener('input', function (ev) {
      var el = ev.target;
      if (el.name !== 't_name' || el.defaultValue) return;
      var o = $$('#diag-presets option', pol).filter(function (x) { return x.value === el.value; })[0];
      if (!o) return;
      var tr = el.closest('tr'), g = function (n) { return $('[name=' + n + ']', tr); };
      g('t_source').value = o.dataset.source;
      g('t_var').value = o.dataset['var'];
      g('t_op').value = o.dataset.op;
      g('t_value').value = o.dataset.value;
      g('t_cycles').value = o.dataset.cycles;
      g('t_delta').checked = 'delta' in o.dataset;
    });
    pol.addEventListener('submit', function (ev) {
      ev.preventDefault();
      var err = $('[data-err]', pol), btn = $('button[type=submit]', pol), f = pol.elements;
      var num = function (n) { return parseInt(f[n].value, 10); };
      var p = { enabled: f.enabled.checked, interval_sec: num('interval_sec'), run_time_sec: num('run_time_sec'),
        cooldown_sec: num('cooldown_sec'), max_per_hour: num('max_per_hour'), keep_days: num('keep_days'),
        notify: f.notify.value, options: { lsof: f.lsof.checked, pmap: f.pmap.checked }, triggers: [] };
      $$('tr[data-trigger]', pol).forEach(function (tr) {
        var g = function (n) { return $('[name=' + n + ']', tr); };
        var name = g('t_name').value.trim();
        if (!name) return;
        var t = { name: name, source: g('t_source').value, op: g('t_op').value, value: parseFloat(g('t_value').value || '0'),
          cycles: parseInt(g('t_cycles').value || '1', 10) };
        var v = g('t_var').value.trim();
        if (v) t['var'] = v;
        if (g('t_delta').checked) t.delta = true;
        p.triggers.push(t);
      });
      btn.disabled = true; showErr(err, '');
      api('PUT', '/v1/diag/policies/' + encodeURIComponent(pol.dataset.diagPolicy) + '?engine=' + encodeURIComponent(pol.dataset.engine), p)
        .then(function () { location.href = '/diag?tab=policy&host=' + encodeURIComponent(pol.dataset.diagPolicy); })
        .catch(function (x) { showErr(err, x.message); btn.disabled = false; });
    });
  }
});

// ---------- 로그수집: 서버 정책 (docs/log-collection.md 9 ②) ----------
document.addEventListener('DOMContentLoaded', function () {
  $$('[data-log-policy-save]').forEach(function (b) {
    b.addEventListener('click', function () {
      var tr = b.closest('tr'), host = tr.dataset.logPolicy, err = $('[data-err]', tr);
      var num = function (n) { return parseInt($('[name=' + n + ']', tr).value || '0', 10); };
      var p = { enabled: $('[name=enabled]', tr).checked, sources: [],
        backfill_hours: num('backfill_hours'), max_lines_per_sec: num('max_lines_per_sec') };
      $$('[name=src]', tr).forEach(function (c) { if (c.checked) p.sources.push(c.value); });
      b.disabled = true; showErr(err, '');
      api('PUT', '/v1/log-policies/' + encodeURIComponent(host), p)
        .then(function () { location.reload(); })
        .catch(function (x) { showErr(err, x.message); b.disabled = false; });
    });
  });
});

// ---------- mssql patch (docs/mssql-patch.md 5.3) ----------
document.addEventListener('DOMContentLoaded', function () {
  $$('form[data-mspatch]').forEach(function (f) {
    var host = f.dataset.mspatch, list = f.querySelector('[data-mspatch-checks]'),
      go = f.querySelector('[data-mspatch-go]'), planned = null;
    function req() {
      return { hostname: host, kb: f.kb.value, backup_before: f.backup.value, reboot: f.reboot.value,
        at: f.at.value, allow_branch_change: f.branch.checked };
    }
    function show(pl) {
      list.textContent = '';
      (pl.checks || []).forEach(function (c) {
        var li = document.createElement('li');
        li.className = c.level === 'error' ? 't-bad' : (c.level === 'warn' ? 't-warn' : '');
        li.textContent = (c.level === 'error' ? '오류 ' : c.level === 'warn' ? '주의 ' : '') + c.name + ': ' + c.message;
        list.appendChild(li);
      });
    }
    f.addEventListener('change', function () { go.disabled = true; planned = null; });
    f.querySelector('[data-mspatch-plan]').addEventListener('click', function () {
      api('POST', '/v1/mssql/patches?dry_run=1', req()).then(function (pl) {
        show(pl); planned = pl; go.disabled = !pl.ok;
      }).catch(function (x) { alert(x.message); });
    });
    go.addEventListener('click', function () {
      if (!planned || !planned.ok) return;
      var r = req();
      confirmBox({ title: host + '에 ' + r.kb + '를 적용합니다', go: '적용', danger: true, host: planned.confirm || f.dataset.confirm ? host : '',
        items: ['sqlserver가 멈췄다 다시 뜹니다', '실패해도 자동으로 되돌리지 않습니다'] }).then(function (typed) {
        if (typed === null) return;
        if (typed) r.confirm = typed;
        go.disabled = true;
        api('POST', '/v1/mssql/patches', r).then(function (pl) {
          var jobs = pl.jobs || [];
          location.href = jobs.length ? '/jobs/' + encodeURIComponent(jobs[jobs.length - 1].id) : '/jobs?host=' + encodeURIComponent(host);
        }).catch(function (x) { alert(x.message); go.disabled = false; });
      });
    });
  });
});

// ---------- mssql install (docs/mssql-install.md 5) ----------
document.addEventListener('DOMContentLoaded', function () {
  $$('form[data-msinstall]').forEach(function (f) {
    var host = f.dataset.msinstall, list = f.querySelector('[data-msinstall-checks]'),
      go = f.querySelector('[data-msinstall-go]'), planned = null;
    function req() {
      return { hostname: host, major: parseInt(f.major.value, 10), edition: f.edition.value, patch: f.patch.value,
        instance: f.instance.value.trim(), root: f.root.value.trim(), port: parseInt(f.port.value, 10) || 0, firewall: f.firewall.checked };
    }
    function show(pl) {
      list.textContent = '';
      (pl.checks || []).forEach(function (c) {
        var li = document.createElement('li');
        li.className = c.level === 'error' ? 't-bad' : (c.level === 'warn' ? 't-warn' : '');
        li.textContent = (c.level === 'error' ? '오류 ' : c.level === 'warn' ? '주의 ' : '') + c.name + ': ' + c.message;
        list.appendChild(li);
      });
    }
    f.addEventListener('input', function () { go.disabled = true; planned = null; });
    f.addEventListener('change', function () { go.disabled = true; planned = null; });
    f.querySelector('[data-msinstall-plan]').addEventListener('click', function () {
      api('POST', '/v1/mssql/installs?dry_run=1', req()).then(function (pl) {
        show(pl); planned = pl; go.disabled = !pl.ok;
      }).catch(function (x) { alert(x.message); });
    });
    go.addEventListener('click', function () {
      if (!planned || !planned.ok) return;
      var r = req();
      confirmBox({ title: host + '에 sqlserver ' + r.major + ' ' + r.edition + '를 설치합니다', go: '설치', host: planned.confirm || f.dataset.confirm ? host : '',
        items: ['실패해도 자동으로 되돌리지 않습니다'] }).then(function (typed) {
        if (typed === null) return;
        if (typed) r.confirm = typed;
        go.disabled = true;
        api('POST', '/v1/mssql/installs', r).then(function (pl) {
          location.href = pl.job ? '/jobs/' + encodeURIComponent(pl.job.id) : '/jobs?host=' + encodeURIComponent(host);
        }).catch(function (x) { alert(x.message); go.disabled = false; });
      });
    });
  });
});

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
