// dba-agent web UI, servers: server edit and review, the list's view switch, DB account rotation. Uses core.js (docs/webui.md 3.2).
'use strict';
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
