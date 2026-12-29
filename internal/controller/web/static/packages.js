// dba-agent web UI, packages: the package page, rollouts and recommended versions. Uses core.js (docs/webui.md 3.2).
'use strict';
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
