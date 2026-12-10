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

var bulkLabels = { agent_update: 'agent 업데이트', update: '엔진 업데이트', tool_update: '도구 업데이트', backup: '백업 실행' };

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
    var k = kind === 'agent_update' || kind === 'tool_update' ? h.env : h.env + '/' + h.engine;
    if (!plans[k]) plans[k] = { env: h.env, engine: h.engine, hosts: [] };
    plans[k].hosts.push(h.host);
  });
  var list = Object.keys(plans).map(function (k) { return plans[k]; });
  $('[data-bulk-title]', d).textContent = bulkLabels[kind] + ' · ' + hosts.length + '대';
  $('[data-bulk-desc]', d).textContent = kind === 'backup'
    ? '서버마다 backup Job을 지금 만듭니다.'
    : 'env마다 예약을 하나씩 만들어 지금 실행합니다. 한 번에 1대씩, 실패하면 멈춥니다. 버전은 저장소의 최신입니다.' +
      (kind === 'tool_update' ? ' 서버에 설치된 도구(mysql-shell, mongodb-tools, mongosh)를 모두 올리고, DB는 다시 시작하지 않습니다.' : '');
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
    if (pe.env.tagName === 'SELECT') {
      var filter = function () {
        $$('option[data-env]', pe.host).forEach(function (o) {
          o.hidden = o.dataset.env !== pe.env.value;
          if (o.hidden && o.selected) pe.host.value = '';
        });
      };
      pe.env.addEventListener('change', filter);
      filter();
    }
    var num = function (n) { return parseInt(pe[n].value, 10) || 0; };
    pf.addEventListener('submit', function (ev) {
      ev.preventDefault();
      var body = { env: pe.env.value, hostname: pe.host.value, engine: pe.engine.value, enabled: pe.enabled.checked,
        cron: pe.cron.value.trim(), tz: pe.tz.value, threads: num('threads'),
        retention: { daily: num('daily'), weekly: num('weekly'), monthly: num('monthly') }, binlog_days: num('binlog_days') };
      api('PUT', '/v1/backup-policies', body).then(function () { location.href = '/policies'; })
        .catch(function (x) { showErr(perr, x.message); });
    });
    var del = $('[data-policy-delete]', pf);
    if (del) del.addEventListener('click', function () {
      if (!confirm('이 정책을 지울까요? ' + (pe.host.value ? 'env 기본 정책' : '기본값') + '이 적용됩니다.')) return;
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
      location.href = '/policies?schedule=' + encodeURIComponent(sc.id) + '#schedules';
    }).catch(function (x) { showErr(serr, x.message); });
  });
});

// ---------- new job (docs/webui.md 5.3, 6.3) ----------
var jobTerminal = ['SUCCEEDED', 'FAILED', 'ROLLED_BACK', 'EXPIRED', 'CANCELED'];

function waitJob(id, tries) {
  return new Promise(function (resolve, reject) {
    (function poll(n) {
      api('GET', '/v1/jobs/' + encodeURIComponent(id), undefined, true).then(function (d) {
        var j = d.job;
        if (j.state === 'SUCCEEDED') return resolve(j.result);
        if (jobTerminal.indexOf(j.state) >= 0) return reject(new Error(j.state + (j.message ? ': ' + j.message : '')));
        if (n <= 0) return reject(new Error('agent가 응답하지 않습니다 (' + id + ')'));
        setTimeout(function () { poll(n - 1); }, 1000);
      }).catch(reject);
    })(tries);
  });
}

// pkgVersions lists a repository as host sees it: a pkg_versions job, or one that finished in
// the last 10 minutes for the same host and repository.
function pkgVersions(host, repo) {
  return api('GET', '/v1/jobs?host=' + encodeURIComponent(host) + '&limit=100', undefined, true).then(function (js) {
    var cut = Date.now() - 10 * 60e3;
    var hit = (js || []).filter(function (j) {
      return j.type === 'pkg_versions' && j.params && j.params.repo === repo && j.state === 'SUCCEEDED' &&
        Date.parse(j.finished_at || j.created_at) > cut;
    })[0];
    if (hit) return hit.result;
    return api('POST', '/v1/jobs', { hostname: host, type: 'pkg_versions', params: { repo: repo },
      not_after: new Date(Date.now() + 10 * 60e3).toISOString() }).then(function (j) { return waitJob(j.id, 60); });
  });
}

document.addEventListener('DOMContentLoaded', function () {
  var page = $('[data-newjob-page]');
  if (!page) return;
  var f = $('[data-newjob]', page), e = f.elements, rules = rulesOf(page), user = page.dataset.user;
  var msg = $('[data-rule-msg]', f), next = $('[data-next]', f), cmd = $('[data-cmd]', f), vnote = $('[data-versions-note]', f);
  var wantBackup = f.dataset.backup;
  var versionKey = '', backupKey = '';

  function type() { return $('input[name=type]:checked', f).value; }
  function info(sel) {
    var o = sel.options[sel.selectedIndex];
    return o ? { host: o.value, env: o.dataset.env, engine: o.dataset.engine || '', version: o.dataset.version || '',
      repo: o.dataset.repo || '', offline: !!o.dataset.offline } : null;
  }
  function restoreLike(t) { return t === 'restore' || t === 'restore_test'; }
  function rule(t, h) {
    if (!h) return null;
    var src = info(e.source);
    return rules[t + '|' + h.env + '|' + (t === 'restore' ? e.mode.value : '') + '|' +
      (restoreLike(t) ? (src ? src.env : h.env) : '')] || null;
  }

  function loadVersions() {
    var t = type(), h = info(e.host);
    if (['install', 'update', 'agent_update', 'tool_update'].indexOf(t) < 0 || !h) return;
    var tool = e.tool.options[e.tool.selectedIndex];
    var repo = t === 'agent_update' ? f.dataset.agentRepo : t === 'install' ? e.repo.value.trim() :
      t === 'tool_update' ? (tool && tool.value ? tool.dataset.repo : '') : h.repo;
    var key = t + '|' + h.host + '|' + repo;
    if (key === versionKey) return;
    versionKey = key;
    var sel = e.version;
    clearNode(sel);
    sel.appendChild(el('option', { value: '', text: '저장소의 최신' }));
    e.version.disabled = t === 'tool_update' && !repo;
    if (!repo) { vnote.textContent = t === 'tool_update' ? '도구를 하나 고르면 버전을 고를 수 있습니다' : '저장소를 정할 수 없습니다'; return; }
    vnote.textContent = h.host + '에서 ' + repo + ' 목록을 불러오는 중…';
    pkgVersions(h.host, repo).then(function (res) {
      if (versionKey !== key) return;
      var vs = (res.versions || []).slice().reverse(); // newest first
      vs.forEach(function (v, i) {
        var label = v.evr + (i === 0 ? ' · 최신' : '') + (v.evr === res.installed ? ' · 설치됨' : '');
        var o = el('option', { value: v.evr });
        if (v.backup && v.backup.ok) label += ' · ' + (v.backup.tool ? v.backup.tool + ' 호환' : '백업 도구 있음');
        if (v.backup && !v.backup.ok) { label += ' · 백업 도구 없음' + (v.backup.need ? ' (' + v.backup.need + ')' : ''); o.disabled = true; }
        o.textContent = label;
        sel.appendChild(o);
      });
      vnote.textContent = res.name + ' · ' + res.repo + (res.installed ? ' · 설치됨 ' + res.installed : '') + ' · ' + vs.length + '개' +
        (vs.some(function (v) { return v.backup && !v.backup.ok; }) ? ' · 백업 도구가 없는 버전은 고를 수 없습니다 (D15)' : '');
      render();
    }).catch(function (x) {
      if (versionKey === key) vnote.textContent = '목록을 불러오지 못했습니다: ' + x.message + ' · 비워 두면 최신으로 갑니다';
    });
  }

  function loadBackups() {
    var t = type(), s = info(e.source);
    if (!restoreLike(t) || !s) return;
    var key = t + '|' + s.host;
    if (key === backupKey) return;
    backupKey = key;
    var sel = e.backup;
    clearNode(sel);
    sel.appendChild(el('option', { value: '', text: t === 'restore_test' ? '최신 성공 백업 (실행 시점)' : '고르세요' }));
    api('GET', '/v1/backups?host=' + encodeURIComponent(s.host) + '&status=ok&limit=50', undefined, true).then(function (bs) {
      if (backupKey !== key) return;
      (bs || []).forEach(function (b) {
        var m = b.manifest;
        sel.appendChild(el('option', { value: b.id, 'data-engine': m.engine,
          text: kstText(new Date(m.started_at)) + ' · ' + b.id + (b.verified_at ? ' · 시험 통과' : '') }));
      });
      if (!bs || !bs.length) sel.options[0].textContent = '성공한 백업이 없습니다';
      if (wantBackup) {
        sel.value = wantBackup;
        if (sel.value !== wantBackup) sel.selectedIndex = 0;
        wantBackup = '';
      }
      render();
    }).catch(function (x) { sel.options[0].textContent = '불러오지 못함: ' + x.message; });
  }

  function build() {
    var t = type(), h = info(e.host), src = info(e.source), p = null;
    var r = { hostname: h ? h.host : '', type: t };
    switch (t) {
      case 'install':
        p = { engine: e.engine.value, repo: e.repo.value.trim() };
        if (e.version.value) p.version = e.version.value;
        var st = {};
        e.settings.value.split('\n').forEach(function (l) {
          var i = l.indexOf('=');
          if (i > 0) st[l.slice(0, i).trim()] = l.slice(i + 1).trim();
        });
        if (Object.keys(st).length) p.settings = st;
        if (e.no_binlog.checked) p.no_binlog = true;
        break;
      case 'update':
        p = { engine: h ? h.engine : '' };
        if (e.version.value) p.version = e.version.value;
        if (e.allow_downgrade.checked) p.allow_downgrade = true;
        break;
      case 'agent_update':
        if (e.version.value) p = { version: e.version.value };
        if (e.allow_downgrade.checked) { p = p || {}; p.allow_downgrade = true; }
        break;
      case 'backup':
        p = { engine: h ? h.engine : '' };
        break;
      case 'tool_update':
        if (e.tool.value) p = { tool: e.tool.value };
        if (e.tool.value && e.version.value) p.version = e.version.value;
        if (e.allow_downgrade.checked) { p = p || {}; p.allow_downgrade = true; }
        break;
      case 'restore':
      case 'restore_test':
        var bo = e.backup.options[e.backup.selectedIndex];
        p = { engine: (bo && bo.dataset.engine) || (src ? src.engine : ''), source_host: src ? src.host : '', source_env: src ? src.env : '' };
        if (e.backup.value) p.backup_id = e.backup.value;
        if (e.until.value) p.until = kstISO(e.until.value);
        if (t === 'restore') {
          p.mode = e.mode.value;
          if (p.mode === 'partial') p.include = e.include.value.split(',').map(function (s) { return s.trim(); }).filter(Boolean);
        }
        break;
    }
    if (p) r.params = p;
    var nb = e.not_before.value ? new Date(kstISO(e.not_before.value)) : null;
    if (nb) r.not_before = nb.toISOString();
    if (e.not_after.value) r.not_after = new Date((nb || new Date()).getTime() + parseInt(e.not_after.value, 10) * 3600e3).toISOString();
    return r;
  }

  function render() {
    var t = type(), h = info(e.host);
    showFor(f, 'data-for', t);
    $$('[data-mode]', f).forEach(function (x) { if (!x.hidden) x.hidden = e.mode.value !== x.dataset.mode; });
    $('[data-host-label]', f).textContent = t === 'restore_test' ? '시험 서버 (데이터가 지워집니다)' : t === 'restore' ? '복구할 서버' : '대상 서버';
    var needEngine = t === 'update' || t === 'backup' || t === 'tool_update';
    $$('option', e.host).forEach(function (o) { o.disabled = needEngine && !o.dataset.engine; });
    var r = rule(t, h), stop = [], warn = [];
    if (!h) stop.push('고를 수 있는 서버가 없습니다');
    else {
      if (r && r.err) stop.push(r.err);
      else if (r && !r.ok) stop.push(h.env + '에서 ' + r.role + ' 역할이 필요합니다');
      if (needEngine && !h.engine) stop.push(h.host + '에는 엔진이 없습니다');
      if (t === 'install' && h.engine) stop.push(h.host + '에는 이미 ' + h.engine + '가 있습니다');
      var src = info(e.source);
      if (t === 'restore_test' && src && src.host === h.host) stop.push('원본과 다른 서버를 시험 서버로 고르세요');
      if (restoreLike(t) && src && h.engine && src.engine !== h.engine) stop.push(h.host + '는 ' + h.engine + ' 서버입니다. 원본은 ' + src.engine);
      if (t === 'restore_test' && h.env === 'prod') warn.push('prod 서버 ' + h.host + '의 데이터가 지워집니다');
      if (h.offline) warn.push(h.host + '는 오프라인입니다. 다시 연결되면 시작합니다');
    }
    if (t === 'restore' && !e.backup.value) stop.push('원본 백업을 고르세요');
    if (t === 'install' && !e.repo.value.trim()) stop.push('저장소를 입력하세요');
    showErr(msg, stop.concat(warn).join(' · '));
    msg.className = stop.length ? 'err' : 'note-warn';
    next.disabled = stop.length > 0;

    var req = build();
    var parts = ['dbactl job create --type ' + t, '--host ' + req.hostname];
    if (req.params) parts.push("--params '" + JSON.stringify(req.params) + "'");
    if (req.not_before) parts.push('--not-before ' + kstRFC3339(new Date(req.not_before)));
    if (e.not_after.value) parts.push('--not-after ' + (req.not_before ? kstRFC3339(new Date(req.not_after)) : '+' + e.not_after.value));
    if (r && r.confirm) parts.push('--confirm ' + req.hostname);
    cmd.textContent = parts.join(' ');
  }

  function what(t, h, req) {
    var p = req.params || {};
    switch (t) {
      case 'install': return p.engine + ' ' + (p.version ? shortEVR(p.version) : p.repo + '의 최신') + ' 설치';
      case 'update': return h.engine + ' ' + shortEVR(h.version) + ' → ' + (p.version ? shortEVR(p.version) : '최신');
      case 'agent_update': return 'dba-agent → ' + (p.version ? shortEVR(p.version) : '최신');
      case 'backup': return h.engine + ' 전체 백업';
      case 'tool_update': return p.tool ? p.tool + ' → ' + (p.version ? shortEVR(p.version) : '최신') : '설치된 도구 모두 → 저장소 최신';
      case 'restore': return p.source_host + '의 백업 ' + (p.backup_id || '') + (p.until ? ', ' + kstText(new Date(p.until)) + ' KST까지 PITR' : '') + ' · ' + p.mode;
      case 'restore_test': return p.source_host + '의 ' + (p.backup_id ? '백업 ' + p.backup_id : '최신 백업') + (p.until ? ', ' + kstText(new Date(p.until)) + ' KST까지 PITR' : '') + '으로 시험';
    }
    return t;
  }
  function impact(t, h, req) {
    var p = req.params || {};
    switch (t) {
      case 'install': return (p.engine === 'mongodb' ? 'mongod' : 'mysqld') + '를 설치하고 시작합니다. 만든 비밀번호는 controller에 맡겨집니다';
      case 'update': return h.engine === 'mongodb' ? 'mongod가 다시 시작됩니다' : 'mysqld가 다시 시작되고 binlog 수집이 잠시 멈춥니다';
      case 'agent_update': return 'dba-agent만 다시 시작됩니다. DB는 영향이 없습니다';
      case 'tool_update': return '도구 패키지만 바꿉니다. DB는 다시 시작하지 않습니다. 백업·복구가 돌고 있으면 끝난 뒤 바꿉니다';
      case 'backup': return h.engine === 'mysql' ? '서비스는 멈추지 않습니다. 시작할 때 잠깐 쓰기를 잠가 일관된 시점을 잡습니다' : '서비스는 멈추지 않습니다';
      case 'restore':
        if (p.mode === 'in-place') return '지금 데이터 디렉터리를 옆으로 옮기고 백업으로 바꿉니다. 그동안 서비스가 멈춥니다';
        if (p.mode === 'partial') return '고른 스키마·테이블만 실행 중인 서버에 불러옵니다';
        return '응용 스키마가 없는 서버에 백업을 불러옵니다';
      case 'restore_test': return h.host + '의 데이터를 지우고 백업을 불러온 뒤 점검합니다';
    }
    return '';
  }

  var dlg = $('#confirm-dialog');
  f.addEventListener('submit', function (ev) {
    ev.preventDefault();
    if (next.disabled) return;
    var t = type(), h = info(e.host), r = rule(t, h) || {}, req = build(), later = !!req.not_before;
    $('[data-c-title]', dlg).textContent = h.env + ' 서버에 ' + t + '를 ' + (later ? '예약합니다' : '실행합니다');
    dlg.classList.toggle('danger-dialog', !!r.confirm);
    var ul = $('[data-c-list]', dlg);
    clearNode(ul);
    ul.appendChild(el('li', {}, ['대상 ', el('b', { class: 'mono', text: h.host }), ' · ' + what(t, h, req)]));
    ul.appendChild(el('li', { text: (later ? kstText(new Date(req.not_before)) + ' KST에 시작' : '지금 시작') +
      (req.not_after ? ', ' + kstText(new Date(req.not_after)) + '까지 시작하지 못하면 만료' : '') }));
    ul.appendChild(el('li', { text: impact(t, h, req) }));
    ul.appendChild(el('li', {}, ['감사 로그에 ', el('b', { text: user + ' (웹)' }), '으로 남습니다']));
    var box = $('[data-c-confirm]', dlg), inp = $('input', box), go = $('[data-c-go]', dlg), err = $('[data-c-error]', dlg);
    box.hidden = !r.confirm;
    inp.value = '';
    showErr(err, '');
    $('[data-c-host]', dlg).textContent = h.host;
    go.textContent = later ? '예약' : '실행';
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

  f.addEventListener('change', function () { loadVersions(); loadBackups(); render(); });
  f.addEventListener('input', render);
  // a restore test needs a server other than its source
  if (type() === 'restore_test' && e.host.value === e.source.value) {
    var src0 = info(e.source), cands = $$('option', e.host).filter(function (o) {
      return src0 && o.value !== src0.host && o.dataset.engine === src0.engine;
    });
    var other = cands.filter(function (o) { return o.dataset.env !== 'prod'; })[0] || cands[0];
    if (other) e.host.value = other.value;
  }
  render();
  loadVersions();
  loadBackups();
});
