// dba-agent web UI, jobs: a running job's events and a change's progress. Uses core.js (docs/webui.md 3.2).
'use strict';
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
