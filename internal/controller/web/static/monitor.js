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

// ---------- 로그수집: 원격 출처 S3·CloudWatch (docs/log-collection.md 9 ②) ----------
// The form builds an api.LogSource. Saving an enabled source runs a log_source_check first and
// saves only when it passes (dbactl log source add|set does the same).
function logSourceBody(f) {
  var e = f.elements, v = function (n) { return e[n] ? e[n].value.trim() : ''; };
  var kind = ($('[name=kind]:checked', f) || {}).value || 'cloudwatch';
  var hr = logHostRule(f, kind);
  var src = { name: v('name'), env: v('env'), kind: kind, format: v('format'), host_from: hr.host_from,
    skip_managed: e.skip_managed.checked, enabled: e.enabled.checked, collector: v('collector'), note: v('note'),
    location: { region: v('region') } };
  if (v('endpoint')) src.location.endpoint = v('endpoint');
  var iv = parseInt(v('interval_sec') || '0', 10);
  if (iv) src.location.interval_sec = iv;
  if (kind === 's3') {
    src.location.bucket = v('bucket');
    if (v('prefix')) src.location.prefix = v('prefix');
    if (v('encoding')) src.encoding = v('encoding');
  } else {
    var groups = v('groups').split(/\s+/).filter(Boolean);
    if (groups.length) src.location.groups = groups;
    if (v('group_prefix')) src.location.group_prefix = v('group_prefix');
    if (v('stream_prefix')) src.location.stream_prefix = v('stream_prefix');
  }
  if (v('start_at')) src.start_at = v('start_at');
  if (hr.host_by) src.host_by = hr.host_by;
  return src;
}

function reEsc(s) { return s.replace(/[.*+?^${}()|[\]\\\/]/g, '\\$&'); }

// logHostRule turns the form's 서버 이름 choice into host_from and host_by (docs/log-collection.md 3.6):
// group = the log group name (host_by group), stream_rest = the stream name after the stream
// prefix, key_part = the n-th path part of the S3 key, regex = what the person typed.
function logHostRule(f, kind) {
  var e = f.elements, mode = e.host_mode.value;
  if (kind === 'cloudwatch' && mode === 'group') return { host_from: '^(?P<host>.+)$', host_by: 'group' };
  if (kind === 'cloudwatch' && mode === 'stream_rest') return { host_from: '^' + reEsc(e.stream_prefix.value.trim()) + '(?P<host>.+)$' };
  if (kind === 's3' && mode === 'key_part') {
    var n = Math.max(1, parseInt(e.host_part.value || '1', 10));
    return { host_from: '^' + (n > 1 ? '(?:[^/]+/){' + (n - 1) + '}' : '') + '(?P<host>[^/]+)/' };
  }
  return { host_from: e.host_from.value.trim() };
}

// logHostMode finds the choice a saved source was made with; anything else is a regex.
function logHostMode(f, kind) {
  var e = f.elements, re = e.host_from.value.trim();
  if (f.dataset['new']) return kind === 's3' ? 'key_part' : 'group';
  if (kind === 'cloudwatch' && f.dataset.hostBy === 'group' && re === '^(?P<host>.+)$') return 'group';
  if (kind === 'cloudwatch' && !f.dataset.hostBy && re === '^' + reEsc(e.stream_prefix.value.trim()) + '(?P<host>.+)$') return 'stream_rest';
  var m = kind === 's3' && /^\^(?:\(\?:\[\^\/\]\+\/\)\{(\d+)\})?\(\?P<host>\[\^\/\]\+\)\/$/.exec(re);
  if (m) { e.host_part.value = m[1] ? parseInt(m[1], 10) + 1 : 1; return 'key_part'; }
  return 'regex';
}

// logSourceIAM is the read-only policy the collector's Instance Role needs for src (7.4).
function logSourceIAM(src) {
  var l = src.location || {}, st = [];
  if (src.kind === 's3') {
    var p = l.prefix || '';
    var list = { Effect: 'Allow', Action: 's3:ListBucket', Resource: 'arn:aws:s3:::' + l.bucket };
    if (p) list.Condition = { StringLike: { 's3:prefix': [p + '*'] } };
    st.push(list, { Effect: 'Allow', Action: 's3:GetObject', Resource: 'arn:aws:s3:::' + l.bucket + '/' + p + '*' });
  } else {
    var arn = function (g) { return 'arn:aws:logs:' + (l.region || '<리전>') + ':<계정ID>:log-group:' + g + ':*'; };
    var res = (l.groups || []).map(arn);
    if (l.group_prefix) res.push(arn(l.group_prefix + '*'));
    if (res.length) st.push({ Effect: 'Allow', Action: ['logs:FilterLogEvents', 'logs:DescribeLogStreams'], Resource: res.length === 1 ? res[0] : res });
    // the group list (찾아보기, a group prefix): names only, account-wide like the other sources (7.4)
    if (l.group_prefix || !res.length) st.push({ Effect: 'Allow', Action: 'logs:DescribeLogGroups', Resource: '*' });
  }
  return JSON.stringify({ Version: '2012-10-17', Statement: st }, null, 2);
}

var logStateKo = { ok: '정상', failing: '실패', absent: '없음', unmapped: '대응 없음', skipped: '건너뜀', waiting: '기다림' };

// logCheckDeny says whether a check error is AWS refusing the Role (the usual first failure).
function logCheckDeny(s) { return /AccessDenied|not authorized|UnauthorizedOperation|status code: 403|StatusCode: 403/i.test(s || ''); }

function renderLogCheck(out, res, src) {
  clearNode(out);
  out.hidden = false;
  var deny = logCheckDeny(res.error);
  out.appendChild(el('h2', { class: 'card-h' }, [res.ok ? '읽어 보기: 통과' : '읽어 보기: 실패',
    el('span', { class: 'muted small', text: ' · 보내거나 저장한 것 없음' })]));
  if (res.error) out.appendChild(el('p', { class: 'err', text: res.error }));
  var streams = res.streams || [];
  if (!streams.length && !res.error) out.appendChild(el('p', { class: 'muted', text: '읽을 스트림이 없습니다. 위치(그룹·접두어·버킷)와 지난 하루 사이에 로그가 있는지 확인하세요.' }));
  streams.forEach(function (s) {
    if (logCheckDeny(s.error)) deny = true;
    var bad = s.state === 'failing' || (s.parse_failed > 0 && s.parse_failed * 10 > s.rows + s.parse_failed);
    var head = el('p', { class: 'small' }, [el('span', { class: 'mono b', text: s.source }), ' ',
      el('span', { class: 'chip ' + (bad ? 'bad' : s.state === 'ok' ? 'ok' : 'off'), text: logStateKo[s.state] || s.state }),
      ' 줄 ' + (s.rows || 0) + (s.parse_failed ? ' · 해석 못 함 ' + s.parse_failed : '')]);
    out.appendChild(head);
    if (s.error) out.appendChild(el('p', { class: 'err small', text: s.error }));
    if (s.sample && s.sample.length) {
      var tb = el('tbody');
      s.sample.forEach(function (r) {
        var a = r.attrs || {}, extra = Object.keys(a).sort().map(function (k) { return k + '=' + a[k]; }).join(' ');
        tb.appendChild(el('tr', { class: a.parse === 'failed' ? 't-warn' : '' }, [el('td', { class: 'mono small nowrap', text: (r.ts || '').slice(0, 19) }),
          el('td', { class: 'mono small', text: r.host || '' }), el('td', { class: 'small', text: r.level || '' }),
          el('td', { class: 'mono small', text: r.text || '' }), el('td', { class: 'mono small muted', text: extra })]));
      });
      out.appendChild(el('div', { class: 'table-card scroll' }, [el('table', { class: 't' }, [
        el('thead', {}, [el('tr', {}, ['시각 (UTC)', '서버', '수준', '내용', 'attrs'].map(function (h) { return el('th', { scope: 'col', text: h }); }))]), tb])]));
    }
  });
  if (res.more) out.appendChild(el('p', { class: 'small muted', text: '스트림 ' + res.more + '개는 읽어 보지 않고 세기만 했습니다.' }));
  if (deny) showLogIAM(src, 'AWS가 읽기를 거부했습니다. controller 서버 Role에 아래 정책을 더한 뒤 다시 읽어 보세요.');
}

function showLogIAM(src, why) {
  var box = $('[data-iam]');
  if (!box) return;
  box.hidden = false;
  $('[data-iam-json]', box).textContent = (why ? '// ' + why + '\n' : '') +
    (src.location && src.location.endpoint ? '// 엔드포인트를 지정한 출처입니다. S3 호환 저장소라면 그 저장소의 권한을 확인하세요.\n' : '') + logSourceIAM(src);
}

// runLogCheck sends a log_source_check for src and waits for it (a stream may take 30s).
function runLogCheck(src, out) {
  if (out) { clearNode(out); out.hidden = false; out.appendChild(el('p', { class: 'muted', text: '담당 수집 agent가 읽어 보는 중입니다 (스트림마다 최대 30초)…' })); }
  return api('POST', '/v1/log-sources/' + encodeURIComponent(src.name) + '/check', src)
    .then(function (j) { return waitJob(j.id, 900); })
    .then(function (res) { res = res || {}; if (out) renderLogCheck(out, res, src); return res; });
}

document.addEventListener('DOMContentLoaded', function () {
  var f = $('form[data-log-source]');
  if (f) {
    var out = $('[data-check-out]'), err = $('[data-err]', f);
    var hostHelp = function () {
      var kind = ($('[name=kind]:checked', f) || {}).value, mode = f.elements.host_mode.value, hr = logHostRule(f, kind);
      $('[data-host-part]', f).hidden = mode !== 'key_part';
      $('[data-host-regex]', f).hidden = mode !== 'regex';
      var what = { group: '로그 그룹 이름이 서버 이름이 됩니다. 스트림 이름(예: DMS 태스크 ID)은 attrs.log_stream에 남습니다.',
        stream_rest: '로그 스트림 이름에서 접두어를 뺀 나머지가 서버 이름이 됩니다.',
        key_part: '객체 키를 /로 나눈 n번째 부분이 서버 이름이 됩니다(접두사도 셈).',
        regex: kind === 's3' ? '객체 키에 적용합니다.' : '로그 스트림 이름에 적용합니다.' }[mode] || '';
      $('[data-host-help]', f).textContent = what + (mode !== 'regex' ? ' 규칙: ' + hr.host_from : '');
    };
    var kindFields = function (first) {
      var kind = ($('[name=kind]:checked', f) || {}).value, sel = f.elements.host_mode;
      $$('fieldset[data-kind]', f).forEach(function (fs) { var on = fs.dataset.kind === kind; fs.hidden = !on; fs.disabled = !on; });
      $$('option[data-for]', sel).forEach(function (o) { o.hidden = o.disabled = o.dataset['for'] !== kind; });
      if (first === true) sel.value = logHostMode(f, kind);
      else if (sel.selectedOptions[0].disabled) sel.value = kind === 's3' ? 'key_part' : 'group';
      hostHelp();
    };
    $$('[name=kind]', f).forEach(function (r) { r.addEventListener('change', kindFields); });
    ['host_mode', 'host_part', 'stream_prefix', 'host_from'].forEach(function (n) {
      f.elements[n].addEventListener('input', hostHelp);
      f.elements[n].addEventListener('change', hostHelp);
    });
    kindFields(true);
    var chk = $('[data-log-source-check]', f);
    if (chk) chk.addEventListener('click', function () {
      if (!f.reportValidity()) return;
      chk.disabled = true; showErr(err, '');
      runLogCheck(logSourceBody(f), out).catch(function (x) { showErr(err, x.message); clearNode(out); out.hidden = true; })
        .then(function () { chk.disabled = false; });
    });
    var iam = $('[data-log-source-iam]', f);
    if (iam) iam.addEventListener('click', function () { showLogIAM(logSourceBody(f)); });
    f.addEventListener('submit', function (ev) {
      ev.preventDefault();
      var src = logSourceBody(f), btn = $('button[type=submit]', f), isNew = !!f.dataset['new'];
      if (isNew && src.name === 'new') { showErr(err, '"new"는 출처 이름으로 쓸 수 없습니다'); return; }
      btn.disabled = true; showErr(err, '');
      var checked = src.enabled ? runLogCheck(src, out).then(function (res) {
        if (!res.ok) throw new Error('읽어 보기가 실패해 저장하지 않았습니다. 원인을 고치거나 "켬"을 끄고 저장하세요.');
      }) : Promise.resolve();
      checked.then(function () {
        var where = src.kind === 's3' ? 's3://' + src.location.bucket + '/' + (src.location.prefix || '')
          : (src.location.groups || []).concat(src.location.group_prefix ? [src.location.group_prefix + '*'] : []).join(', ');
        return confirmBox({ title: '원격 출처 ' + src.name + '을(를) ' + (isNew ? '등록' : '저장') + '합니다', go: '저장',
          items: [src.env + ' · ' + src.kind + ' · ' + src.format, '위치: ' + where, '담당: ' + (src.collector || '없음'),
            src.enabled ? '저장하면 담당 수집 agent가 다음 계획(1분 안)부터 읽습니다' : '꺼진 채로 저장합니다'] });
      }).then(function (typed) {
        if (typed === null || typed === undefined) { btn.disabled = false; return; }
        return api('PUT', '/v1/log-sources/' + encodeURIComponent(src.name), src).then(function () {
          location.href = '/logs/policy?env=' + encodeURIComponent(src.env);
        });
      }).catch(function (x) { showErr(err, x.message); btn.disabled = false; });
    });
  }
  // the policy tab's list: turn a source on (after a check) or off, delete it
  $$('[data-log-source-toggle]').forEach(function (b) {
    b.addEventListener('click', function () {
      var name = b.dataset.logSourceToggle, on = !b.dataset.on, err = $('[data-err]', b.closest('tr'));
      b.disabled = true; showErr(err, '');
      api('GET', '/v1/log-sources/' + encodeURIComponent(name)).then(function (src) {
        src.enabled = on;
        if (!on) return src;
        return runLogCheck(src).then(function (res) {
          if (!res.ok) throw new Error('읽어 보기 실패: ' + (res.error || (res.streams || []).map(function (s) { return s.error; }).filter(Boolean)[0] || '해석하지 못한 줄이 많음') +
            ' (출처 이름을 눌러 읽어 보기 결과를 보세요)');
          return confirmBox({ title: '원격 출처 ' + name + '을(를) 켭니다', go: '켜기',
            items: ['읽어 보기 통과: 스트림 ' + (res.streams || []).length + '개', '담당 수집 agent가 다음 계획(1분 안)부터 읽습니다'] })
            .then(function (typed) { return typed === null ? null : src; });
        });
      }).then(function (src) {
        if (!src) { b.disabled = false; return; }
        return api('PUT', '/v1/log-sources/' + encodeURIComponent(name), src).then(function () { location.reload(); });
      }).catch(function (x) { showErr(err, x.message); b.disabled = false; });
    });
  });
  $$('[data-log-source-delete]').forEach(function (b) {
    b.addEventListener('click', function () {
      var name = b.dataset.logSourceDelete, err = $('[data-err]', b.closest('tr'));
      confirmBox({ title: '원격 출처 ' + name + '을(를) 지웁니다', go: '삭제', danger: true,
        items: ['읽은 위치도 함께 지웁니다. 다시 등록하면 처음 읽을 범위부터 다시 읽습니다', 'ClickHouse에 이미 들어간 로그는 그대로 남습니다'] }).then(function (typed) {
        if (typed === null) return;
        b.disabled = true;
        api('DELETE', '/v1/log-sources/' + encodeURIComponent(name)).then(function () { location.reload(); })
          .catch(function (x) { showErr(err, x.message); b.disabled = false; });
      });
    });
  });
});

// ---------- 로그수집: 원격 출처 찾아보기 (log_source_browse, docs/log-collection.md 9 ②) ----------
// The collector lists CloudWatch log groups (and a group's streams) or the S3 prefixes and objects
// under a prefix with its own role. A name picked goes into the form; nothing is saved here.
function runLogBrowse(req) {
  return api('POST', '/v1/log-sources/browse', req).then(function (j) { return waitJob(j.id, 120); })
    .then(function (res) { return res || {}; });
}

function fmtBytes(n) {
  if (!n) return '';
  var u = ['B', 'KiB', 'MiB', 'GiB', 'TiB'], i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return (i ? n.toFixed(1) : n) + ' ' + u[i];
}

document.addEventListener('DOMContentLoaded', function () {
  var f = $('form[data-log-source]');
  if (!f) return;
  var e = f.elements, err = $('[data-err]', f);
  var base = function (kind) {
    return { env: e.env.value, kind: kind, collector: e.collector.value,
      location: { region: e.region.value.trim(), endpoint: e.endpoint.value.trim() || undefined } };
  };
  var busy = function (out, text) { clearNode(out); out.hidden = false; out.appendChild(el('p', { class: 'muted small', text: text })); };
  var failed = function (out, msg, src) {
    clearNode(out);
    out.appendChild(el('p', { class: 'err small', text: msg }));
    if (logCheckDeny(msg)) showLogIAM(src, 'AWS가 목록 읽기를 거부했습니다. controller 서버 Role에 아래 정책을 더하세요.');
  };
  var groupsOf = function () { return e.groups.value.split(/\s+/).filter(Boolean); };

  function browseS3(out, prefix) {
    var req = base('s3');
    req.location.bucket = e.bucket.value.trim();
    if (prefix) req.location.prefix = prefix;
    busy(out, 's3://' + req.location.bucket + '/' + (prefix || '') + ' 를 읽는 중…');
    runLogBrowse(req).then(function (res) {
      if (res.error) { failed(out, res.error, { kind: 's3', location: req.location }); return; }
      clearNode(out);
      out.appendChild(el('p', { class: 'small mono', text: 's3://' + req.location.bucket + '/' + (prefix || '') + (res.more ? '  (일부만)' : '') }));
      var ul = el('ul');
      if (prefix) {
        var up = prefix.replace(/[^/]+\/$/, '');
        var b = el('button', { type: 'button', class: 'pick', text: '↑ 상위로' });
        b.addEventListener('click', function () { e.prefix.value = up; browseS3(out, up); });
        ul.appendChild(el('li', {}, [b]));
      }
      (res.prefixes || []).forEach(function (p) {
        var b = el('button', { type: 'button', class: 'pick mono', text: p });
        b.addEventListener('click', function () { e.prefix.value = p; browseS3(out, p); });
        ul.appendChild(el('li', {}, [b]));
      });
      (res.objects || []).slice(0, 50).forEach(function (o) {
        ul.appendChild(el('li', {}, [el('span', { class: 'mono', text: o.name.slice((prefix || '').length) }),
          el('span', { class: 'muted', text: fmtBytes(o.bytes) + (o.last ? ' · ' + (o.last + '').slice(0, 19).replace('T', ' ') + ' UTC' : '') })]));
      });
      if (!ul.children.length) ul.appendChild(el('li', { class: 'muted', text: '아무것도 없습니다' }));
      out.appendChild(ul);
    }).catch(function (x) { failed(out, x.message, { kind: 's3', location: req.location }); });
  }

  $$('[data-browse]', f).forEach(function (btn) {
    btn.addEventListener('click', function () {
      var out = $('[data-browse-out="s3"]', f);
      showErr(err, '');
      if (!e.region.value.trim()) { showErr(err, '리전을 먼저 넣으세요'); return; }
      if (!e.bucket.value.trim()) { showErr(err, '버킷 이름을 넣으세요 (버킷 목록은 읽지 않습니다)'); return; }
      browseS3(out, e.prefix.value.trim());
    });
  });

  // a group's newest streams, under the chips (helps pick the stream prefix)
  function showStreams(group) {
    var box = $('[data-stream-out]', f);
    busy(box, group + '의 스트림을 읽는 중…');
    var req = base('cloudwatch');
    req.group = group;
    if (e.stream_prefix.value.trim()) req.location.stream_prefix = e.stream_prefix.value.trim();
    runLogBrowse(req).then(function (res) {
      if (res.error) { failed(box, res.error, { kind: 'cloudwatch', location: { region: req.location.region, groups: [group] } }); return; }
      clearNode(box);
      var ss = res.streams || [];
      box.appendChild(el('p', { class: 'small', text: group + '의 스트림 ' + ss.length + '개' + (res.more ? ' 이상' : '') + ' (최근 것부터)' }));
      var ul = el('ul');
      ss.slice(0, 20).forEach(function (s) {
        ul.appendChild(el('li', {}, [el('span', { class: 'mono', text: s.name }), el('span', { class: 'muted', text: s.last ? (s.last + '').slice(0, 19).replace('T', ' ') + ' UTC' : '' })]));
      });
      box.appendChild(ul);
    }).catch(function (x) { failed(box, x.message, {}); });
  }

  // ---- 로그 그룹 고르기: a search box whose list opens on focus and narrows as one types ----
  var combo = $('[data-group-combo]', f), chips = $('[data-group-chips]', f);
  var setGroups = function (gs) { e.groups.value = gs.join('\n'); drawChips(); };
  function drawChips() {
    clearNode(chips);
    groupsOf().forEach(function (g) {
      var kids = [el('span', { class: 'mono', text: g })];
      if (combo) {
        var st = el('button', { type: 'button', class: 'chip-btn', text: '스트림', 'aria-label': g + ' 스트림 보기' });
        st.addEventListener('click', function () { showStreams(g); });
        var x = el('button', { type: 'button', class: 'chip-btn', text: '×', 'aria-label': g + ' 빼기' });
        x.addEventListener('click', function () { setGroups(groupsOf().filter(function (n) { return n !== g; })); if (list && !list.hidden) drawList(); });
        kids.push(st, x);
      }
      chips.appendChild(el('li', { class: 'chip' }, kids));
    });
  }
  drawChips();
  if (!combo) return;
  var search = $('[data-group-search]', combo), list = $('.combo-list', combo), reload = $('[data-group-reload]', combo);
  // the list read from the collector, by where it was read (env, region, endpoint, collector)
  var cache = { key: '', groups: null, more: false, loading: null, error: '' }, extra = {}, active = -1, timer = null;
  var keyOf = function () { return [e.env.value, e.region.value.trim(), e.endpoint.value.trim(), e.collector.value].join('|'); };
  function load(force) {
    var k = keyOf();
    if (!force && cache.key === k && (cache.groups || cache.loading)) return cache.loading || Promise.resolve();
    if (!e.region.value.trim()) { cache = { key: '', groups: null, error: '리전을 먼저 넣으세요' }; drawList(); return Promise.resolve(); }
    cache = { key: k, groups: null, more: false, error: '' };
    extra = {};
    drawList();
    cache.loading = runLogBrowse(base('cloudwatch')).then(function (res) {
      if (keyOf() !== k) return;
      cache.loading = null;
      if (res.error) {
        cache.error = res.error;
        if (logCheckDeny(res.error)) showLogIAM({ kind: 'cloudwatch', location: { region: e.region.value.trim() } }, 'AWS가 로그 그룹 목록 읽기를 거부했습니다. controller 서버 Role에 아래 정책을 더하세요.');
      } else {
        cache.groups = res.groups || [];
        cache.more = !!res.more;
      }
      drawList();
    }).catch(function (x) { cache.loading = null; cache.error = x.message; drawList(); });
    return cache.loading;
  }
  // more names from CloudWatch's own search, when the first list was cut at 1,000
  function searchMore(q) {
    if (!cache.more || !q || extra[q]) return;
    extra[q] = { loading: true };
    var req = base('cloudwatch');
    req.pattern = q;
    runLogBrowse(req).then(function (res) { extra[q] = { groups: res.groups || [], error: res.error }; drawList(); })
      .catch(function (x) { extra[q] = { groups: [], error: x.message }; drawList(); });
  }
  function matches() {
    var q = search.value.trim(), ql = q.toLowerCase(), seen = {}, out = [];
    var add = function (g) { if (!seen[g.name] && g.name.toLowerCase().indexOf(ql) >= 0) { seen[g.name] = true; out.push(g); } };
    (cache.groups || []).forEach(add);
    if (extra[q] && extra[q].groups) extra[q].groups.forEach(add);
    return out;
  }
  function open() { list.hidden = false; search.setAttribute('aria-expanded', 'true'); load(false); drawList(); }
  function close() { list.hidden = true; search.setAttribute('aria-expanded', 'false'); active = -1; }
  function toggle(name) {
    var cur = groupsOf(), i = cur.indexOf(name);
    if (i >= 0) cur.splice(i, 1); else cur.push(name);
    setGroups(cur);
    drawList();
  }
  function drawList() {
    if (list.hidden) return;
    clearNode(list);
    var note = function (t, cls) { list.appendChild(el('li', { class: 'combo-note ' + (cls || 'muted'), role: 'presentation', text: t })); };
    if (cache.error) { note(cache.error, 'err'); return; }
    if (!cache.groups) { note('담당 수집 agent가 로그 그룹을 읽는 중입니다…'); return; }
    var q = search.value.trim(), ms = matches(), on = groupsOf();
    ms.slice(0, 300).forEach(function (g, i) {
      var sel = on.indexOf(g.name) >= 0;
      var li = el('li', { class: 'combo-item' + (sel ? ' on' : '') + (i === active ? ' active' : ''), role: 'option', id: 'grp-opt-' + i,
        'aria-selected': sel ? 'true' : 'false' }, [el('span', { class: 'mono', text: (sel ? '✓ ' : '') + g.name }), el('span', { class: 'muted small', text: fmtBytes(g.bytes) })]);
      li.addEventListener('mousedown', function (ev) { ev.preventDefault(); toggle(g.name); });
      list.appendChild(li);
    });
    if (ms.length > 300) note('앞의 300개만 보입니다. 글자를 더 넣어 좁히세요.');
    if (!ms.length) note(q ? '"' + q + '"가 든 로그 그룹이 없습니다' : '로그 그룹이 없습니다');
    if (cache.more) {
      var x = extra[q];
      note(!q ? '목록이 1,000개에서 끊겼습니다. 글자를 넣으면 CloudWatch에서 더 찾습니다(대소문자 구분).'
        : x && x.loading ? 'CloudWatch에서 "' + q + '"를 더 찾는 중…' : x && x.error ? x.error : '');
    }
    search.setAttribute('aria-activedescendant', active >= 0 ? 'grp-opt-' + active : '');
  }
  search.addEventListener('focus', open);
  search.addEventListener('click', open);
  search.addEventListener('blur', function () { setTimeout(close, 150); });
  search.addEventListener('input', function () {
    active = -1;
    if (list.hidden) open(); else drawList();
    clearTimeout(timer);
    var q = search.value.trim();
    timer = setTimeout(function () { searchMore(q); drawList(); }, 600);
  });
  search.addEventListener('keydown', function (ev) {
    var n = Math.min(matches().length, 300);
    if (ev.key === 'ArrowDown') { ev.preventDefault(); if (list.hidden) open(); active = Math.min(active + 1, n - 1); drawList(); }
    else if (ev.key === 'ArrowUp') { ev.preventDefault(); active = Math.max(active - 1, 0); drawList(); }
    else if (ev.key === 'Enter') { ev.preventDefault(); if (active >= 0 && active < n) toggle(matches()[active].name); }
    else if (ev.key === 'Escape') { close(); }
  });
  reload.addEventListener('click', function () { load(true); search.focus(); });
  // a new place to read from: the list read before no longer holds
  ['env', 'region', 'endpoint', 'collector'].forEach(function (n) { e[n].addEventListener('change', function () { cache.key = ''; }); });
});

// ---------- 얼럿설정 (docs/webui.md 6.17): every change is saved at once ----------
document.addEventListener('DOMContentLoaded', function () {
  var page = $('[data-alert-rules]');
  if (!page) return;
  var env = page.dataset.env, err = $('[data-rule-err]', page);
  function reload() { // core.js scrolls back to where the list was
    sessionStorage.setItem('scroll:alerts', String(window.scrollY));
    location.reload();
  }
  $$('[data-rule]', page).forEach(function (row) {
    var kind = row.dataset.rule, on = $('[data-rule-on]', row), rep = $('[data-rule-repeat]', row), min = $('[data-rule-min]', row);
    function save() {
      showErr(err, '');
      var body = { env: env, kind: kind, enabled: on.checked, repeat_sec: rep.value === '' ? null : parseInt(rep.value, 10) };
      if (min) body.min_severity = min.value;
      api('PUT', '/v1/alerts/rules', body).then(reload).catch(function (x) { showErr(err, x.message); });
    }
    on.addEventListener('change', function () {
      if (on.checked || env !== 'prod') { save(); return; }
      confirmBox({ title: 'prod에서 "' + row.dataset.title + '" 알림을 끕니다', go: '끄기', danger: true,
        items: ['critical이어도 Slack으로 가지 않습니다', '얼럿로그에는 계속 남습니다'] }).then(function (ok) {
        if (ok === null) { on.checked = true; return; }
        save();
      });
    });
    rep.addEventListener('change', save);
    if (min) min.addEventListener('change', save);
    var reset = $('[data-rule-reset]', row);
    if (reset) reset.addEventListener('click', function () {
      showErr(err, '');
      api('DELETE', '/v1/alerts/rules?env=' + env + '&kind=' + encodeURIComponent(kind)).then(reload).catch(function (x) { showErr(err, x.message); });
    });
  });
});
