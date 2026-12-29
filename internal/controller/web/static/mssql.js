// dba-agent web UI, sqlserver: patch and install on Windows hosts. Uses core.js (docs/webui.md 3.2).
'use strict';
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
