// dba-agent web UI demo (test/e2e/demo_test.go): stands in for the controller in the browser.
// Links and filter forms open the saved pages, API reads answer from recorded data, and
// writes change nothing. Loaded before app.js.
'use strict';
(function () {
  var D = window.DEMO || { pages: {}, api: {}, versions: {} };
  var BASE = 'https://demo.invalid';

  function norm(u) {
    var x = new URL(u, BASE + demoSelf());
    var parts = [];
    x.searchParams.forEach(function (v, k) { parts.push([k, v]); });
    parts.sort(function (a, b) { return a[0] < b[0] ? -1 : a[0] > b[0] ? 1 : a[1] < b[1] ? -1 : a[1] > b[1] ? 1 : 0; });
    var q = parts.map(function (p) {
      return encodeURIComponent(p[0]).replace(/%20/g, '+') + '=' + encodeURIComponent(p[1]).replace(/%20/g, '+');
    }).join('&');
    return { key: x.pathname + (q ? '?' + q : ''), path: x.pathname, hash: x.hash };
  }

  window.demoSelf = function () {
    var m = document.querySelector('meta[name="demo-path"]');
    return m ? m.getAttribute('content') : '/servers';
  };

  // demoGo opens the saved page for a controller URL
  window.demoGo = function (u) {
    var n = norm(u);
    if (n.path === '/auth/login' || n.path === '/auth/logout') { say('데모에는 로그인이 없습니다'); return; }
    var f = D.pages[n.key];
    if (!f && n.key.replace(/%2C/gi, ',') !== n.key) f = D.pages[n.key.replace(/%2C/gi, ',')];
    if (!f) {
      f = D.pages[n.path];
      if (f) later('이 조건의 화면은 데모에 담지 않아 기본 화면을 보여줍니다');
    }
    if (!f) { say('데모에 없는 화면입니다: ' + n.path); return; }
    location.href = f + n.hash;
  };

  // ---------- messages ----------
  var box;
  function say(msg) {
    if (!document.body) { document.addEventListener('DOMContentLoaded', function () { say(msg); }); return; }
    if (!box) {
      box = document.createElement('div');
      box.setAttribute('role', 'status');
      box.style.cssText = 'position:fixed;left:50%;bottom:24px;transform:translateX(-50%);z-index:2147483647;max-width:min(560px,92vw);' +
        'padding:10px 16px;border-radius:8px;background:#1f2937;color:#fff;font:14px/1.45 system-ui,sans-serif;box-shadow:0 6px 24px rgba(0,0,0,.25);transition:opacity .2s';
      document.body.appendChild(box);
    }
    box.textContent = msg;
    box.style.opacity = '1';
    clearTimeout(box.t);
    box.t = setTimeout(function () { box.style.opacity = '0'; }, 4200);
  }
  function later(msg) { try { sessionStorage.setItem('demo.say', msg); } catch (e) { /* none */ } }
  document.addEventListener('DOMContentLoaded', function () {
    var m = null;
    try { m = sessionStorage.getItem('demo.say'); sessionStorage.removeItem('demo.say'); } catch (e) { /* none */ }
    if (m) say(m);
  });

  window.alert = function (m) { say(String(m)); };
  window.confirm = function (m) { say(String(m) + ' → 데모에서는 예로 답합니다'); return true; };
  window.prompt = function () { return '내 보기'; };

  // ---------- navigation ----------
  document.addEventListener('click', function (ev) {
    var a = ev.target.closest && ev.target.closest('a[href]');
    if (!a) return;
    var h = a.getAttribute('href');
    if (h.charAt(0) !== '/') return;
    ev.preventDefault();
    demoGo(h);
  });
  function formURL(f) {
    var q = new URLSearchParams();
    new FormData(f).forEach(function (v, k) { if (typeof v === 'string') q.append(k, v); });
    var action = f.getAttribute('action') || new URL(demoSelf(), BASE).pathname;
    var s = q.toString();
    return action + (s ? '?' + s : '');
  }
  HTMLFormElement.prototype.submit = function () {
    if ((this.getAttribute('method') || 'get').toLowerCase() === 'get') demoGo(formURL(this));
    else say('데모에서는 보내지 않습니다');
  };
  document.addEventListener('submit', function (ev) {
    if (ev.defaultPrevented) return; // app.js handled it
    ev.preventDefault();
    var f = ev.target;
    if ((f.getAttribute('method') || 'get').toLowerCase() === 'get') demoGo(formURL(f));
    else say('데모에서는 보내지 않습니다');
  });

  // ---------- API ----------
  var made = {}, seq = 0;
  function json(o, status) {
    return Promise.resolve(new Response(JSON.stringify(o), { status: status || 200, headers: { 'Content-Type': 'application/json' } }));
  }
  function versions(repo) {
    var r = D.versions[repo];
    if (r) return r;
    return { repo: repo, name: repo, versions: [] };
  }
  window.fetch = function (input, opt) {
    opt = opt || {};
    var method = (opt.method || 'GET').toUpperCase();
    var x = new URL(typeof input === 'string' ? input : input.url, BASE + demoSelf());
    var p = x.pathname, full = p + x.search, body = null;
    try { body = opt.body ? JSON.parse(opt.body) : null; } catch (e) { body = null; }
    if (p === '/policies/cron') return json({ next: ['데모에서는 계산하지 않습니다'] });
    if (p.indexOf('/api/') !== 0) return Promise.reject(new Error('demo: no controller')); // live refresh keeps the page
    if (method === 'GET') {
      if (D.api[full]) return json(D.api[full]);
      if (p === '/api/v1/jobs' || p === '/api/v1/backups') return json([]);
      var mj = p.match(/^\/api\/v1\/jobs\/([^/]+)$/);
      if (mj) {
        var id = decodeURIComponent(mj[1]);
        if (made[id]) return json({ job: { id: id, state: 'SUCCEEDED', result: made[id] }, events: [] });
        return json({ job: { id: id, state: 'RUNNING' }, events: [] });
      }
      return json({ error: '데모에 없는 데이터입니다' }, 404);
    }
    if (method === 'POST' && p === '/api/v1/jobs') {
      if (body && body.type === 'pkg_versions') {
        var vid = 'demo-pv-' + (++seq);
        made[vid] = versions(body.params && body.params.repo);
        return json({ id: vid, state: 'PENDING' });
      }
      later('데모: 실행을 만들지 않았습니다. 실행 중인 실행이력 화면을 대신 보여줍니다');
      return json({ id: 'j-running', state: 'PENDING' });
    }
    if (method === 'POST' && p === '/api/v1/schedules') {
      later('데모: 예약을 만들지 않았습니다 (' + ((body && body.name) || '') + ')');
      return json({ id: 's-stg-rt', name: 'stg-restore-test' });
    }
    later('데모: 아무것도 바꾸지 않았습니다');
    return json({});
  };

  // ---------- demo badge and tour ----------
  var tour = [
    ['/servers', '서버 목록', '문제 칩, 업데이트 있음 표시, 열 고르기'],
    ['/servers?problem=offline&problem=backup&problem=cert&problem=exporter&problem=job', '문제 있는 서버만', '오프라인, DB백업 늦음, 인증서 만료 임박'],
    ['/servers/db-prod-01', '서버 상세', '프로그램 버전, 유지관리, DB백업·최근 오류 로그 카드'],
    ['/servers/db-prod-01/edit', '서버 수정', '프로그램마다 설치·업그레이드·중지 고르기'],
    ['/packages', '패키지', '패키지별 설치 서버, 롤아웃'],
    ['/jobs/j-running', '실행 중인 실행', '진행률과 이벤트 로그'],
    ['/backups', 'DB백업 · PITR', 'DB복구 가능 구간 막대, 시점 고르기'],
    ['/restore', 'DB복구', '원본 → 대상·방식 → 사전 확인'],
    ['/config?engine=mysql&host=db-prod-01&view=diff', '파일백업', 'my.cnf 파일 diff'],
    ['/policies', '백업정책', '백업정책, 예약과 실행 기록'],
    ['/diag', '서버진단', '서버별 수집 막대, 수집 상세'],
    ['/logs', '로그분석', 'error 로그 검색, slow query, 로그인 실패, 변경 그래프'],
    ['/logs?kind=security&tab=changes', '보안 사건', '계정 추가·권한 변경·DROP'],
    ['/alerts', '얼럿로그', 'Slack으로 보낸 알림과 AI 요약'],
    ['/audit', '감사로그', '누가 무엇을 했는지']
  ];
  document.addEventListener('DOMContentLoaded', function () {
    var wrap = document.createElement('div');
    wrap.id = 'demo-tour';
    wrap.style.cssText = 'position:fixed;right:16px;bottom:16px;z-index:2147483646;font:14px/1.45 system-ui,sans-serif';
    var panel = document.createElement('div');
    panel.hidden = true;
    panel.style.cssText = 'width:min(340px,86vw);max-height:70vh;overflow:auto;margin-bottom:8px;padding:12px 14px;border-radius:10px;' +
      'background:#fff;color:#14161a;border:1px solid #d0d4da;box-shadow:0 10px 30px rgba(0,0,0,.18)';
    var h = document.createElement('div');
    h.style.cssText = 'font-weight:600;margin-bottom:4px';
    h.textContent = '둘러보기';
    panel.appendChild(h);
    var note = document.createElement('div');
    note.style.cssText = 'color:#555;font-size:13px;margin-bottom:8px';
    note.textContent = '예시 데이터로 그린 실제 화면입니다. admin(alice)으로 로그인한 상태이고, 버튼을 눌러도 아무것도 실행하지 않습니다.';
    panel.appendChild(note);
    tour.forEach(function (t) {
      var a = document.createElement('a');
      a.href = t[0];
      a.style.cssText = 'display:block;padding:7px 8px;border-radius:6px;color:inherit;text-decoration:none';
      a.onmouseenter = function () { a.style.background = '#eef2f6'; };
      a.onmouseleave = function () { a.style.background = ''; };
      var b = document.createElement('div');
      b.style.fontWeight = '600';
      b.textContent = t[1];
      var s = document.createElement('div');
      s.style.cssText = 'color:#666;font-size:13px';
      s.textContent = t[2];
      a.appendChild(b);
      a.appendChild(s);
      panel.appendChild(a);
    });
    var btn = document.createElement('button');
    btn.type = 'button';
    btn.textContent = '데모 · 둘러보기';
    btn.setAttribute('aria-expanded', 'false');
    btn.style.cssText = 'display:block;margin-left:auto;padding:10px 16px;min-height:44px;border:0;border-radius:999px;cursor:pointer;' +
      'background:#0b5d63;color:#fff;font:600 14px system-ui,sans-serif;box-shadow:0 6px 20px rgba(0,0,0,.2)';
    btn.onclick = function () {
      panel.hidden = !panel.hidden;
      btn.setAttribute('aria-expanded', String(!panel.hidden));
    };
    wrap.appendChild(panel);
    wrap.appendChild(btn);
    document.body.appendChild(wrap);
    var first = false;
    try { first = !sessionStorage.getItem('demo.seen'); sessionStorage.setItem('demo.seen', '1'); } catch (e) { first = false; }
    if (first) btn.onclick();
  });
})();
