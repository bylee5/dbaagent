// dba-agent web UI, monitoring: 서버진단 and 로그수집. Uses core.js (docs/webui.md 3.2).
'use strict';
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
