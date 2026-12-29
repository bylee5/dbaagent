// dba-agent web UI, backups: DB백업·파일백업, PITR, policies and schedules, manual backups, restore and storage. Uses core.js (docs/webui.md 3.2).
'use strict';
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

// ---------- restore page (docs/backup-redesign.md 10) ----------
document.addEventListener('DOMContentLoaded', function () {
  $$('[data-old-clean]').forEach(function (b) {
    b.addEventListener('click', function () {
      var host = b.dataset.host, path = b.dataset.oldClean;
      confirmBox({ title: host + '의 과거 데이터 디렉터리를 지웁니다', go: '삭제', danger: true, host: b.dataset.confirm ? host : '',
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
