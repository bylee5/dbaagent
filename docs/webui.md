# dba-agent 웹 UI 설계 (M7)

- 상태: v0.4 (2026-12-29), UX 개편(6장 머리말 "개편 순서": 메뉴 묶음 → 확인할 것 → 서버 허브 → 상세 패널·검토 틀 → 용어·app.js). v0.3 (2026-12-28), 6.0 표 규칙 추가. v0.2 (2026-12-10), M7 구현 완료. 운영 절차는 [operations.md 5장](operations.md#5-웹-ui)
- 관련: [DESIGN.md](DESIGN.md) D2, D19, 3.3(운영자 API와 웹 UI), 3.6(환경별 안전 규칙), 11.1 M7
- 시안: [webui/screens/](webui/screens/)(화이트)와 [webui/screens/dark/](webui/screens/dark/)(어두운)의 PNG, [webui/mockups/](webui/mockups/)의 HTML. HTML은 브라우저로 열면 상단 탭으로 화면을 옮겨 다니고, 오른쪽 위에서 테마를 바꿀 수 있다. 데이터는 모두 예시다.

---

## 1. 목표와 범위

dbactl로 하던 조회와 Job 생성을 브라우저에서도 할 수 있게 한다. **웹 UI는 기능을 새로 만들지 않는다.** 이미 있는 운영자 API와 권한 모델을 그대로 쓰고, 화면은 그 위에 얹는다(D2).

| 하는 것 | 하지 않는 것 (dbactl로만) |
|---|---|
| agent·인벤토리, 실행(Job), DB백업·PITR 범위, 파일백업 이력·diff, 백업정책·예약, 스토리지, 진단, 감사 로그 조회 | 비밀 조회(`secret get`), vault `rekey`·`export` |
| 서버 수정(change)·패키지 롤아웃, 권장 버전, 서버의 유지관리 시간·자동 마이너 업그레이드 | 역할 부여(`role set`), 웹 계정 관리(`web user`) |
| 수동 DB백업, DB복구·DB복구 시험, DB백업 삭제·S3 복사, 수동 파일백업·파일 복원, 진단 수집, 실행 취소 | agent 등록 토큰 발급, 호환표(`dbactl compat`) 수정, 보존 주기 수동 실행(`retention run`) |
| 백업정책·파일백업 정책·진단 정책 바꾸기, 예약 만들기·켜기·끄기, S3 저장소 추가·수정·삭제 | Datadog API 키(`datadog key set`), env의 자동 업그레이드 기본값(`auto-upgrade env`) |
| 로그인(ID·비밀번호 + TOTP), 내 비밀번호 변경, OTP 등록 | |

dbactl만 할 수 있는 동작은 사고가 났을 때 피해가 크거나 자주 쓰지 않는 것이다. 필요해지면 하나씩 웹에 연다.

## 2. 원칙

1. **같은 API, 같은 권한.** 웹 요청은 dbactl과 같은 핸들러를 지난다. 권한 확인, `confirm`, 감사 로그, Slack 알림이 한 곳에만 있다.
2. **폐쇄망에서 동작한다.** 글꼴, CSS, JS, QR 생성까지 모두 controller 바이너리에 넣는다(`go:embed`). 브라우저가 controller 말고 다른 곳으로 요청하지 않는다. TOTP도 인터넷이 필요 없다(4.4).
3. **빌드 도구를 늘리지 않는다.** npm, 번들러, 프런트엔드 프레임워크를 쓰지 않는다. Go 빌드 하나로 끝난다(D1).
4. **보기 전용 사용자에게는 버튼을 보이지 않는다.** 그래도 권한은 서버가 판단한다. 화면에서 버튼을 숨기는 것은 편의일 뿐이다.

## 3. 구성

### 3.1 리스너와 TLS

```
브라우저 ──HTTPS──▶ controller  web 리스너 (예: :8444)
                                ├─ /            화면 (서버 렌더링 HTML)
                                ├─ /static/     CSS·JS·글꼴 (embed)
                                ├─ /auth/       로그인·OTP·로그아웃·비밀번호 변경
                                └─ /api/v1/     운영자 API (allowlist, 세션 인증)
dbactl ────unix socket──▶ controller  운영자 API (기존 그대로, SO_PEERCRED)
agent  ────mTLS────────▶ controller  agent API (기존 그대로)
```

- web 리스너는 **기본으로 꺼져 있다.** `web.listen`을 설정해야 열린다. 8443은 agent 리스너(`agent_listen`)가 쓰므로 다른 포트(예: 8444)를 쓴다.
- 접근 제어는 보안 그룹으로 한다. 사무실·VPN 대역에서만 web 포트에 닿게 한다.
- TLS 인증서를 마련하는 방법은 두 가지다.
  - **사내 인증서 사용**(권장): `web.cert_file`·`web.key_file`에 사내 CA가 발급한 인증서를 둔다. 운영자 PC가 이미 그 CA를 신뢰한다.
  - **내부 CA로 발급**: 위 값을 비우면 controller의 내부 CA(agent mTLS용, 3.1)로 `web.server_names`에 대한 서버 인증서를 만든다. 이때는 운영자 PC에 내부 CA 인증서를 설치해야 경고 없이 열린다.
- HTTP(평문)는 열지 않는다. HSTS를 보낸다.

### 3.2 화면 방식: 서버 렌더링 + 작은 JS

| 방식 | 장점 | 단점 |
|---|---|---|
| **서버 렌더링(`html/template`) + 소량의 순수 JS** (채택) | Go만 알면 된다. 빌드 도구가 없다. `html/template`이 자동으로 이스케이프해서 XSS에 강하다 | 화면 일부만 갱신하는 코드를 직접 짜야 한다 |
| SPA(React 등) + JSON API | 화면 상호작용이 풍부하다 | npm·번들러가 필요하다. 폐쇄망 빌드 환경과 의존성 관리 부담이 크다 |

- 페이지는 서버가 HTML로 만든다. 템플릿은 `internal/controller/web/templates/`에 두고 embed한다.
- JS는 아래 일만 한다. 화면 묶음별로 `static/`의 파일 7개에 나눠 둔다(2026-12-29 개편 E, 그 전에는 `app.js` 한 파일). CSS는 `static/app.css` 하나다.
  - `core.js`(공용: `$`, `api`, `confirmBox`, 표 선택·열·보기, 테마, `data-live` 새로고침, `engName`), `jobs.js`(실행 상세의 진행 로그, 배포 진행·취소), `backup.js`(DB백업·DB복구·파일백업·백업정책·스토리지·마스킹), `servers.js`(서버 목록 보기 전환, 서버 수정·검토, DB 계정 비밀번호 교체), `packages.js`(패키지 화면, 롤아웃 만들기·취소, 추천 버전), `monitor.js`(서버진단, 로그수집 정책·원격 출처 양식), `mssql.js`(sqlserver 패치·설치).
  - 순서는 `web.Scripts` 한 곳에서 정한다. 레이아웃이 이 순서대로 모두 싣고(`core.js`가 먼저), 로그인 화면은 `core.js`만 싣는다. 파일을 더하면 `web.Scripts`에 넣는다. 시험(`TestWebJSJobTypes`·`TestWebJSRoutesAllowed`)은 `static/*.js`를 모두 읽는다.
  - 실행 중인 Job의 진행률·로그 갱신(polling, 10장)
  - 목록 자동 새로고침
  - `confirm` 입력 창
  - 폼을 `/api/v1/`로 보내기
  - 표에서 여러 대 선택, 열 고르기, 저장된 보기, 테마 선택. 열·보기·테마는 브라우저(`localStorage`)에 저장한다
- 필터와 검색은 JS 없이 처리한다. 값을 URL 쿼리(GET 폼)로 보내고 서버가 걸러서 렌더링한다.
- 글꼴은 따로 넣지 않고 시스템 글꼴을 쓴다(Windows: 맑은 고딕, Consolas). 시안도 그렇게 그렸다.
- **테마는 화이트와 어두운 두 가지**이고 사용자가 오른쪽 위에서 고른다.
  - 색은 모두 CSS 변수로 정의한다. 테마를 바꾸면 변수 묶음만 바뀐다.
  - 처음에는 OS 설정(`prefers-color-scheme`)을 따른다. 사용자가 고른 값은 브라우저(`localStorage`)에 남는다.
  - 로그와 diff 블록은 두 테마 모두 어두운 바탕으로 둔다.
  - 두 테마 모두 글자 대비 4.5:1 이상을 지킨다.

### 3.3 운영자 API 재사용

unix socket과 웹은 **같은 라우터(`operatorMux`)**를 쓰고, 사용자를 알아내는 앞단만 다르다.

```go
s.requireOperator(s.operatorMux())   // unix socket: SO_PEERCRED → user_roles
s.requireWeb(true, allowlist(mux))   // web: 세션 쿠키(+쓰기는 CSRF·Origin) → user_roles, via="web"
```

- 화면도 데이터를 같은 라우터에서 읽는다(프로세스 안 호출, `apiGet`). 그래서 역할에 따라 걸러지는 결과가 API와 화면에서 같다.

- web의 `/api/v1/`는 **allowlist**에 있는 경로만 연결한다(5.1). 목록에 없는 경로는 404다.
- 감사 로그의 `params`에 `via: "web"`과 클라이언트 IP를 넣는다. 감사 로그 화면은 이 값으로 "웹 / CLI"를 구분해 보여 준다.
- 계정 ID가 OS 사용자 이름과 같기 때문에(D19) 웹과 dbactl의 동작이 같은 사람으로 이어진다.

### 3.4 controller.yaml

```yaml
web:
  listen: ":8444"            # 비우면 웹 UI를 열지 않는다 (기본). agent_listen(8443)과 다른 포트
  cert_file: ""              # 비우면 내부 CA로 발급
  key_file: ""
  server_names: [dba-controller.internal]
  session_idle: 0            # 0이면 아무것도 안 해도 로그아웃하지 않는다 (기본)
  session_max: 12h
  trusted_proxies: []        # 앞에 LB를 둘 때만. X-Forwarded-For를 믿을 주소
```

## 4. 인증

### 4.1 계정

- 계정은 admin이 dbactl로 만든다. 웹에서는 계정을 만들거나 역할을 바꿀 수 없다.

  ```
  dbactl web user add <id>            # 임시 비밀번호는 ID와 같다
  dbactl web user reset <id> [--totp] # 임시 비밀번호를 ID로 되돌림. --totp면 OTP도 다시 등록
  dbactl web user disable|enable <id>
  dbactl web user list                # 상태, 마지막 로그인, OTP 등록 여부
  ```
- `<id>`는 운영자의 OS 사용자 이름이다. `user_roles`에 역할이 없는 ID는 만들 수 없다.
- `reset`과 `disable`은 그 사용자의 세션을 모두 끊는다. 이 명령들은 감사 로그에 남는다.

### 4.2 로그인 흐름

![로그인](webui/screens/login.png)

```
ID·비밀번호 ──ok──▶ 임시 비밀번호인가? ──예──▶ 새 비밀번호 설정 ─┐
     │                    │아니오                             │
     │fail                ▼                                   ▼
     ▼              OTP 등록되어 있나? ──아니오──▶ OTP 등록(QR) ──┤
  실패 기록(감사)         │예                                 │
  잠그지 않음             ▼                                   │
                    TOTP 6자리 ──ok──▶ 세션 발급 ◀────────────┘
                          │fail
                          ▼
                       실패 기록(감사)
```

- 로그인·비밀번호 변경·OTP·OTP 등록 화면에는 안내 문구를 두지 않는다(단계 표시, 도움말, 로그아웃·비밀번호 변경 뒤 알림 없음). 입력란, 버튼, 오류 메시지, OTP 등록의 직접 입력 값만 보인다.

- 1단계를 통과하면 **5분 동안만 유효한 "반쯤 로그인" 토큰**을 쿠키로 준다. 이 토큰으로는 TOTP 입력, OTP 등록, 비밀번호 변경 말고는 아무것도 할 수 없다.
- 실패 메시지는 "ID 또는 비밀번호가 맞지 않습니다" 하나로 통일한다. 없는 ID인지 알려 주지 않는다.

### 4.3 비밀번호

- argon2id(`golang.org/x/crypto/argon2`)로 해시해 저장한다. 파라미터는 m=64MiB, t=1, p=4(RFC 9106 두 번째 권장값)이고, 해시 문자열에 함께 넣어서 나중에 바꿀 수 있게 한다.
- 비어 있지만 않으면 된다. 길이 제한이 없고(1자도 된다), ID와 같아도 된다. 조합 규칙도 두지 않는다.
- 임시 비밀번호는 ID와 같다(`add`, `reset`). 첫 로그인 때 새 비밀번호를 정하는 화면이 나오지만, ID를 그대로 다시 써도 된다.
- 해시 계산에 메모리를 많이 쓰므로, 동시에 진행하는 로그인 검사는 4개로 제한한다(세마포어). 대량 로그인 시도로 메모리가 고갈되는 것을 막는다.

### 4.4 TOTP

- 표준은 RFC 6238(HMAC-SHA1, 6자리, 30초)이다. Google Authenticator, Microsoft Authenticator, 하드웨어 토큰 모두 쓸 수 있다.
- **인터넷이 필요 없다.** 서버와 앱이 각자 "비밀키 + 현재 시각"으로 코드를 계산한다. 다만 서버 시계가 맞아야 한다. 사내 NTP를 쓰거나, AWS라면 Amazon Time Sync(`169.254.169.123`)를 쓴다.
  - 앞뒤 1스텝(±30초)까지 허용한다.
  - 한 번 쓴 스텝은 다시 받지 않는다(`totp_last_step`). 같은 코드를 다시 쓰는 재전송 공격을 막는다.
- 비밀키는 20바이트 난수다. vault master key로 암호화해 저장한다(DESIGN 3.5.5).
- QR 코드는 controller가 SVG로 직접 그린다(`rsc.io/qr`). QR을 찍을 수 없는 환경을 위해 Base32 문자열도 함께 보여 준다.
- 휴대폰을 반입할 수 없는 곳에서는 하드웨어 TOTP 토큰이나 PC용 OTP 프로그램을 쓴다. 표준이 같아서 서버 쪽은 바꿀 필요가 없다.
- TOTP 계산은 표준 라이브러리 HMAC으로 직접 구현한다(약 40줄). RFC 6238 부록의 시험 벡터로 검증한다.

### 4.5 세션

| 항목 | 값 |
|---|---|
| 쿠키 | `dba_session`, 32바이트 난수. `HttpOnly; Secure; SameSite=Strict; Path=/` |
| 저장 | 메타DB `web_sessions`에 쿠키 값의 sha256만 저장한다. controller가 여러 대여도 공유된다 |
| 유휴 만료 | 없음(기본, `session_idle: 0`). 아무것도 안 해도 로그아웃하지 않는다. `session_idle`을 주면 그 시간 뒤 만료하고, 화면 자동 갱신(polling)은 유휴 시간을 늘리지 않는다(`X-Background: 1` 헤더) |
| 최대 수명 | 12시간 |
| 갱신 | `last_seen`은 1분에 한 번만 DB에 쓴다 |
| 끊기 | 로그아웃, 비밀번호 변경·`reset`·`disable`, 역할이 모두 없어졌을 때 |

### 4.6 로그인 보호와 감사

- 비밀번호나 TOTP가 틀려도 계정을 잠그지 않는다. 실패는 감사 로그에만 남는다.
- 같은 IP의 로그인 시도는 1분에 10회로 제한한다. 존재하지 않는 ID를 바꿔 가며 시도하는 경우에 대비한다.
- 감사 로그 action 목록:

  | action | 기록하는 때 |
  |---|---|
  | `web.login` | 로그인 성공 (IP, User-Agent) |
  | `web.login_failed` | 실패 (단계, IP) |
  | `web.logout` | 로그아웃 |
  | `web.password` | 비밀번호 변경 |
  | `web.totp_enroll` | OTP 등록 |
  | `web.user_add`, `web.user_reset`, `web.user_disable`, `web.user_enable` | dbactl로 계정을 관리했을 때 |

## 5. 권한

### 5.1 웹에 여는 API (allowlist)

목록은 `internal/controller/server/web.go`의 `webAPI`다. 웹에서는 `/api` 뒤에 붙인다(`/api/v1/agents`).

| 경로 | 웹 | 비고 |
|---|---|---|
| `GET /v1/whoami`, `GET /v1/agents` | ✅ | agent 목록에 인벤토리가 들어 있다 |
| `GET /v1/jobs`, `GET /v1/jobs/{id}` | ✅ | `?after=<seq>`(7) |
| `POST /v1/jobs` | ✅ | 타입은 backup·restore·restore_test·storage_check·restore_cleanup·upgrade_check·mongodb_fcv·config_apply(설정 적용)·credential_rotate(비밀번호 교체)와 조회 전용 `pkg_versions`(버전 목록)만 허용(`webJobTypes`). 화면 JS가 만드는 타입은 모두 이 목록에 있어야 한다(`TestWebJSJobTypes`). 패키지 작업은 변경·롤아웃으로만 만든다([package-view.md](package-view.md) 4장). 진단 수집·파일백업은 아래 각자의 API로만 만든다 |
| `POST /v1/jobs/{id}/cancel` | ✅ | |
| `POST /v1/mssql/patches`, `POST /v1/mssql/installs` | ✅ | 서버 상세의 sqlserver 패치·설치 카드(6.8). 권한은 처리기가 확인([mssql-patch.md](mssql-patch.md) 5.2, [mssql-install.md](mssql-install.md) 5) |
| `GET/POST /v1/changes`, `GET /v1/changes/{id}`, `POST /v1/changes/{id}/cancel` | ✅ | 서버 수정([server-edit.md](server-edit.md)). `dry_run`으로 계획만 받는 것은 viewer도 된다 |
| `GET/POST /v1/rollouts`, `GET /v1/rollouts/{id}`, `POST /v1/rollouts/{id}/cancel` | ✅ | 롤아웃([package-view.md](package-view.md) 6장). `dry_run` 계획은 viewer도 된다 |
| `GET/PUT /v1/agents/{host}/maintenance`, `GET /v1/agents/{host}/versions`, `PUT /v1/agents/{host}/auto-upgrade`, `GET /v1/auto-upgrade` | ✅ | 서버 유지관리([server-maintenance.md](server-maintenance.md)) |
| `GET/PUT /v1/recommendations`, `DELETE /v1/recommendations/{program}/{repo}` | ✅ | 권장 버전. 쓰기는 모든 env admin |
| `GET /v1/backups`, `GET /v1/backups/{id}`, `GET /v1/pitr` | ✅ | `pitr`(7) |
| `DELETE /v1/backups/{id}`, `POST /v1/backups/{id}/copy`, `POST /v1/restores/plan` | ✅ | DB백업 삭제, S3로 복사, DB복구 사전 확인([backup-redesign.md](backup-redesign.md) 8·10) |
| `GET`·`PUT`·`DELETE /v1/mask-sets/{name}`, `GET /v1/mask-sets` | ✅ | 마스킹 규칙 묶음 화면(`/masks`). 저장·지우기는 처리기가 prod admin을 확인([masking.md](masking.md) 5) |
| `GET/PUT /v1/storages`, `DELETE /v1/storages/{name}`, `GET /v1/storages/usage` | ✅ | 스토리지 화면. 쓰기는 모든 env admin |
| `GET/PUT/DELETE /v1/backup-policies`, `GET .../effective` | ✅ | |
| `GET/POST /v1/schedules`, `GET /v1/schedules/{key}`, `.../enable`, `.../disable` | ✅ | 반복 업데이트를 위해 install·update·agent_update·tool_update도 허용(`pkg_versions`는 뺀다) |
| `GET /v1/config/history`, `/show`, `/diff` | ✅ | 파일백업 이력·비교 |
| `GET/PUT /v1/conf-policies`, `POST /v1/conf-policies/apply`, `GET /v1/conf/files`, `GET/POST /v1/conf/backups`, `GET/DELETE /v1/conf/backups/{id}` | ✅ | 파일백업 정책·수동 파일백업([conf-backup-redesign.md](conf-backup-redesign.md)) |
| `POST /v1/conf/restores` | ✅ | 파일 복원(6.5 `사본으로 복원…`). 권한(operator 이상, prod admin)과 prod 서버 이름 확인은 핸들러가 한다. 화면 JS가 부르는 API는 모두 이 목록에 있어야 한다(`TestWebJSRoutesAllowed`) |
| `GET/POST /v1/diag/captures`, `GET/DELETE /v1/diag/captures/{id}`, `.../files/{name}`, `.../search`, `.../download`, `GET /v1/diag/policies`, `GET/PUT /v1/diag/policies/{host}` | ✅ | 진단 화면([diag.md](diag.md) 9). 수동 수집은 이 `POST`로만 만든다 |
| `GET /v1/audit` | ✅ | (7) |
| `GET /v1/alerts` | ✅ | 알림 이력(6.13). 행마다 env의 viewer 이상, 전역 행은 역할이 하나라도 있으면 |
| `GET /v1/alerts/kinds`, `GET`·`PUT`·`DELETE /v1/alerts/rules` | ✅ | 얼럿설정(6.17). 바꾸기는 처리기가 env의 operator를 확인 |
| `GET /v1/alerts/{id}/summaries` | ✅ | 알림 요약(6.13). 웹은 응답만 보이고 입력(로그 원문)은 내지 않음 |
| `GET /v1/logs/search`, `/slow`, `/queries`, `/changes`, `/volume`, `/storage` | ✅ | 로그수집 화면(6.14). prod 원문은 prod operator 이상만(핸들러가 지움) |
| `GET /v1/log-status`, `GET /v1/log-policies`, `PUT /v1/log-policies/{host}`, `GET /v1/log-sources`, `/log-host-map`, `/log-collector` | ✅ | 수집 현황·수집 정책 탭. EC2 대응·수집기는 보기만(바꾸기는 dbactl) |
| `GET·PUT·DELETE /v1/log-sources/{name}`, `POST /v1/log-sources/{name}/check`, `POST /v1/log-sources/browse` | ✅ | 원격 출처 양식(읽어 보기·찾아보기)과 목록 단추. 역할은 핸들러가 판단(S3·CloudWatch 그 env admin, 그 밖 종류 모든 env admin) |
| `GET /v1/compat` | ✅ | 조회만. 패키지 상세(mysql·mongodb)의 DB백업 도구 호환표(6.9) |
| `GET /v1/system` | ✅ | 시스템 상태(6.15). 모든 운영자가 본다 |
| `PUT /v1/envs/{env}/auto-upgrade` | ❌ | env 기본값은 dbactl만 |
| `GET /v1/secrets`, `GET /v1/secrets/{host}/{name}` | ❌ | 비밀 조회는 dbactl만(3.3) |
| `GET /v1/datadog`, `PUT /v1/datadog/key` | ❌ | Datadog API 키는 dbactl만 |
| `POST /v1/vault/rekey`, `POST /v1/vault/export`, `PUT /v1/roles`, `POST /v1/tokens`, `/v1/web/users…` | ❌ | |
| `PUT /v1/compat`, `DELETE /v1/compat/{pkg}/{series}`, `POST /v1/retention/run` | ❌ | |

### 5.2 역할별 화면

| | viewer | operator | admin |
|---|---|---|---|
| 모든 조회 화면, 변경·롤아웃 계획 보기(`dry_run`) | ✅ | ✅ | ✅ |
| 수동 DB백업, DB복구, 실행 취소 | — | ✅ (3.6 규칙) | ✅ |
| 패키지 변경(서버 수정·롤아웃), 유지관리 시간 | — | ✅ (prod는 확인 입력) | ✅ |
| 정책·예약 변경 | — | ✅ (prod에서 끄는 것은 admin) | ✅ |
| prod `restore in-place`, prod → 비prod DB복구, prod 메이저 업그레이드·파일 복원, 자동 DB백업 삭제 | — | — | ✅ |
| 엔진 삭제, 권장 버전, S3 저장소 쓰기 | — | — | ✅ (엔진 삭제는 그 env, 나머지는 모든 env의 admin) |

- 역할은 env별로 다르다(DESIGN 3.3). 화면은 **그 행의 env에서 가진 역할**로 버튼을 보이거나 숨긴다. 예를 들어 dev operator·prod viewer인 사용자에게는 dev 서버에만 `DB백업 실행`이 보인다.
- 권한이 없는 env의 행은 목록에 나오지 않는다. 기존 API가 이미 그렇게 거른다.

### 5.3 위험 작업 확인

![수동 DB백업과 확인 창](webui/screens/job-new.png)

- DESIGN 3.6에서 `confirm`이 필요한 Job은 **서버 이름을 직접 입력**해야 실행 버튼이 켜진다. 입력값은 그대로 API의 `confirm` 필드로 간다. 서버도 같은 규칙으로 다시 검사한다.
- 확인 창에는 다음을 보여 준다.
  - 대상 서버
  - 바뀌는 내용(버전 등)
  - 영향(재시작, binlog 수집 일시 중지 등)
  - 감사 로그에 남는 이름
- 폼 아래에 **같은 동작의 dbactl 명령**을 보여 준다. 운영자가 웹과 CLI를 같은 모델로 이해하게 하고, 그대로 복사해 쓸 수도 있다.
- **확인 창은 하나다**(2026-12-29 개편 D). 모든 화면의 레이아웃에 `#confirm-dialog`가 하나 있고(템플릿 `confirm-dialog`), 지우기·되돌릴 수 없는 작업·prod 서버 이름 입력은 모두 이 창으로 묻는다(core.js `confirmBox`: 제목, 줄 목록, 입력할 서버 이름, 버튼 글자). 그 전에 쓰던 브라우저 기본 `confirm()`·`prompt()`는 DB백업·파일백업·마스킹·저장소·진단 수집 삭제, 과거 데이터 디렉터리 정리, DB 계정 비밀번호 교체, sqlserver 패치·설치에서 없앴다. 서버 이름 칸에서 Enter는 실행 버튼과 같다.
- 실행 취소·필터 저장처럼 가벼운 확인은 그대로 브라우저 기본 창이다.

## 6. 화면

공통 레이아웃

- **상단 메뉴는 맨 앞 `확인할 것`(첫 화면, 6.16)과 할 일 단위 5개**(2026-12-29 개편 A·C, `web_pages.go`의 `webMenu`). 고른 묶음의 화면은 그 아래 **하위 메뉴 줄**에 나온다. 묶음 이름을 누르면 첫 화면으로 간다. 주소는 바뀌지 않았다.

  | 묶음 | 하위 메뉴 |
  |---|---|
  | 확인할 것 | (하위 없음, `/`) |
  | 서버 | (하위 없음) |
  | 변경 | 패키지(`/packages`) · 배포(`/changes`) · 실행이력(`/jobs`) |
  | 백업 | DB백업 · DB복구 · 파일백업 · 백업정책 · 스토리지 |
  | 모니터링 | 얼럿로그 · 로그수집 · 서버진단 |
  | 관리 | 시스템 · 감사로그 · 마스킹(`/masks`) · 얼럿설정(`/alerts/rules`) |

  - 상세·검토 화면은 자기 목록의 하위 메뉴가 켜진다(롤아웃·배포 상세 → 배포, 실행 상세 → 실행이력, 패키지 상세·검토 → 패키지).
  - 상단 오른쪽: 시스템 이상 수, 실행 중인 실행 수, 테마 선택(화이트·어두운), 사용자·역할, 로그아웃.
  - 화면 안의 보기 버튼(DB백업의 `전체·자동·수동`, 백업정책의 `DB백업·파일백업·예약` 등)은 하위 메뉴가 아니라 그 화면의 보기다.
- **목록 화면**(서버, 실행이력, DB백업, 파일백업, 서버진단, 얼럿로그, 감사로그, 로그 조회): 왼쪽에 필터를 두고, 필터 값은 URL 쿼리에 담는다. 그래서 링크로 공유할 수 있고, 서버가 걸러서 렌더링한다. 왼쪽 패널은 모든 화면이 같은 모양·동작이다(2026-12-29 결정).
  - **값이 적은 항목은 체크박스 묶음**(env, 엔진, 상태, 등급, 결과, 트리거, 경로, 동작): 값마다 개수를 보이고, 누르면 바로 적용한다. 여러 값을 함께 고른다. 모두 켜짐 = 거르지 않음. 개수는 다른 묶음의 선택을 반영한다. 공통 부품은 `buildFacets`(web_facets.go)와 템플릿 `facet-groups`(layout.html).
  - **값이 많은 항목은 검색 칸**(서버, 누가, 대상, 내용): Enter나 칸을 떠나면 적용한다. 서버 칸은 후보 목록이 뜨고 `db-prod-*` 같은 와일드카드를 받는다.
  - **기간은 드롭다운**: 고르면 바로 적용한다.
  - 순서는 검색 칸 → env → 엔진 → 화면 고유 묶음 → 기간, 맨 아래 `필터 지우기`. `찾기` 버튼은 없다(스크립트가 꺼진 브라우저에만 `적용`).
  - 기록 화면(서버진단, 얼럿로그, 감사로그)은 기간·검색 칸에 맞는 최근 500건을 읽어 그 안에서 거르고 센다. 100건씩 쪽을 넘기고, 500건을 다 채우면 `더 오래된 기록 →`으로 그다음 500건을 읽는다.
  - **오른쪽 패널**(2026-12-29 개편 D): 실행이력·DB백업·얼럿로그·감사로그는 줄의 ID나 시각을 누르면 그 줄의 상세가 목록 오른쪽 패널에 열린다(`?sel=<id>`, 실행이력은 `/jobs/{id}`). 필터와 쪽은 그대로이고 `닫기`는 목록으로 돌아간다. 패널이 열리면 덜 중요한 열(`data-col`)을 숨긴다. 넓은 화면(1100px 이상)에서만 옆에 놓이고, 좁으면 목록 아래에 온다. 공통 부품은 `panelLinks`(web_facets.go)와 CSS `.panes`·`.side-panel`.
    - DB백업 패널: 엔진·도구 버전, 종류(증분이면 부모), 메모, 크기·압축, 일관성·binlog/oplog 위치, 사본 위치(경로), DB복구 시험, 설정 파일, DB 목록, 버튼(DB복구 시험·DB복구·S3로 복사·삭제).
    - 얼럿로그 패널: 본문 전체, 전송 결과·횟수·오류·채널, 그 서버의 알림·로그·실행이력 링크, 모델 요약.
    - 감사로그 패널: params 전체, 누가(경로·IP), 같은 사람·같은 대상의 기록 링크.
  - **로그 조회**는 열면 최근 7일(조회 최대 범위)의 로그를 새것부터 보여 주고, 왼쪽 패널로 좁힌다. ClickHouse 질의라 개수는 세지 않는다(값마다 개수를 세면 질의가 늘어남). 고르거나 칸을 떠나면 바로 다시 조회한다.
- **시각**: Asia/Seoul로 보여 준다. 마우스를 올리면 UTC를 함께 보여 준다.
- **버전**: 버전은 어디서나 고정폭 글꼴의 칩으로 보여 준다(`8.4.13`, 바뀌는 버전은 칩 하나에 `0.17.2 → 0.21.0`). 글 속의 버전(필터, 묶기 제목, 안내 카드, Job 설명)도 칩으로 바꾼다. 선택 상자(`<select>`) 안의 버전만 글자다.
- **상태 값**: 모두 한글로 보여 준다. Job은 대기·수락됨·사전 점검·실행 중·사후 점검·성공·실패·롤백됨·만료·취소됨, DB백업은 성공·실패, 일정 실행은 건너뜀·권한 없음·중단됨. API·dbactl·감사 로그는 영어 값(`SUCCEEDED` 등) 그대로다.

어두운 테마의 같은 화면은 `webui/screens/dark/`에 있다.

### 6.0 표 규칙

모든 표를 같은 규칙으로 맞춘다(2026-12-28 결정, 모든 화면 적용). 규칙은 `app.css`의 `.t`에 있어서 표마다 따로 정하지 않는다. 과거 방식(`t one`, 한 행을 한 줄로 고정하고 넘치면 `…`로 자름)은 없앴다.

| # | 규칙 | 내용 |
|---|---|---|
| 1 | 관련 값은 한 칸에 `·`로 | 함께 보는 값은 한 칸에 `·`로 이어 붙인다(`오늘 10:24 (3분 전) · 10.0.0.5 · AL2023`). 열이 늘어 가로로 넘기는 것보다 낫다(2026-12-28, 열을 나눠 본 뒤 되돌림) |
| 2 | 줄 수 제한 없음 | 칸 안에서 줄을 바꿔 값을 모두 보인다. 말줄임(`…`)으로 자르지 않는다. 값이 짧은 칸(서버 이름, agent 버전, 실행)과 끊기면 읽기 어려운 값(주소, 엔진 이름과 버전)은 한 줄로 둔다(`nw`) |
| 3 | 툴팁에만 두지 않음 | 크기, 실패 메시지, 복제 이상 까닭처럼 판단에 쓰는 값은 칸에 보인다. 툴팁은 같은 값의 설명(UTC 시각, 저장소 이름)만 |
| 4 | 열 순서 | 선택 → 대상(서버·ID) → 핵심 값 → 시각·결과 → 실행·동작. 서버 칸은 `호스트 이름 env칩`이고 env를 따로 열로 두지 않는다(서버가 없는 표의 env 열은 그대로). 문제는 따로 모으지 않고 그 문제가 걸린 값의 칸에 둔다 |
| 5 | 같은 이름 | 같은 것은 모든 표에서 같은 열 이름: 서버, env, 상태, 시작, 걸린 시간, 크기, 바꾼 사람, DB복구 시험. 엔진 `mssql`은 화면에서 sqlserver로 보인다(템플릿 함수 `eng`, core.js `engName`). URL·폼 값·API·dbactl·검색식은 `mssql` 그대로이고, 검색식 `engine:sqlserver`도 된다 |
| 6 | 같은 형식 | 시각은 KST로 `오늘 10:24 (3분 전)`, 앞으로 올 시각은 `내일 03:00 (16시간 후)`(템플릿 `at`). 기록 표(감사로그, 얼럿로그, 로그 조회)와 DB복구 시점은 초까지 `2026-12-28 10:24:05`(`kst`). 마우스를 올리면 UTC. 숫자는 오른쪽 정렬에 단위. 빈 값은 `—`. 해시는 앞 몇 자리만 쓰고 전체는 툴팁(설명이라 규칙 3의 예외) |
| 7 | 행렬은 예외 | 서버 × 패키지 행렬(`/servers?view=packages`)은 칸이 한 값이라 그대로 둔다 |

#### 6.0.1 용어

화면 글자는 아래 낱말로 맞춘다(2026-12-29 개편 E). 주소·폼 값·API·dbactl·감사로그 action 값은 영어 그대로 둔다(예: `/changes`, `type=backup`, `schedule=`, `package.changed`).

| 화면 낱말 | 뜻 | 쓰지 않는 말 |
|---|---|---|
| 배포 | 서버 한 대의 패키지 설치·업데이트·삭제(change) | 변경 작업, change |
| 롤아웃 | 여러 대에 차례로 하는 배포(rollout) | 일괄 배포 |
| 실행 | agent가 하는 작업 하나(Job). 목록 화면은 실행이력 | Job, 작업 |
| 예약 | 백업정책이 정한 시각에 만든 실행(schedule) | schedule, 스케줄 |
| 얼럿로그 | 얼럿 기록 화면 | 알람 |
| 알림 | 얼럿 한 건을 Slack으로 보낸 것 | 노티 |
| DB백업 · DB복구 · 파일백업 | 엔진 데이터 백업 · 그 복구 · 설정 파일 사본 | 백업(엔진과 파일을 가리지 않을 때) |
| 수동 | 사람이 dba-agent 밖에서 한 일(예: 수동으로 바꾼 패키지) | 손으로 |

### 6.1 서버

![서버](webui/screens/servers.png)

| 영역 | 내용 |
|---|---|
| 저장된 보기 | "전체 서버", "prod mysql", "문제 있는 서버"처럼 필터 조합에 이름을 붙여 둔다. 1차는 브라우저에 저장 |
| 왼쪽 필터 | 상태, env, 엔진·버전, agent 버전, DB백업(24시간 안 성공·넘음·정책 끔), 문제(PITR 지연 1분 이상, 인증서 30일 이내, exporter 멈춤, 설정 확인 멈춤). 항목마다 서버 수 |
| (없앰) | 안내 카드 3개(업데이트 대상 · 문제 있는 서버 · DB백업 정상)는 v0.5.36에서 없앴다. 같은 정보는 왼쪽 필터 개수와 표의 칩, `문제 있는 서버` 저장된 보기로 본다 |
| 검색·묶기 | `env:prod engine:mysql version:8.4.*` 같은 `키:값` 검색식. env·엔진 버전·agent 버전으로 묶어 보기 |
| 여러 대 선택 | 선택한 서버에 agent 업데이트, 엔진 업데이트, DB백업 실행. 업데이트는 롤아웃 확인 화면(6.9)으로 간다. 엔진이 섞여 있으면 엔진마다 확인 화면 링크를 보여 준다. 도구는 패키지 화면에서 패키지마다 올린다 |
| 표 | 서버 한 대가 한 행이다. 표 규칙(6.0)을 따른다. 열은 서버·env, 연락·주소·OS, 엔진(엔진마다 한 줄), agent 버전(최신 초록·낡음 노랑), 설치됨, 마지막 DB백업(엔진마다 한 줄), 실행(진행 중이거나 실패한 Job)이다 |
| 기타 | CSV 내려받기(서버가 만든다), 열 고르기, 페이지당 개수 |

- **문제는 관련 칸에**: 문제 칩(빨강·노랑)을 한 칸에 모으지 않고 그 문제가 걸린 값 옆에 둔다. 오프라인은 연락 칸, 인증서 만료 임박, 새 agent(`→ 1.3.0`), rpm 없이 바꾼 바이너리(버전 칩은 설치된 rpm `1.3.0`, 옆에 노란 `실행 1.3.1`. 서버 상세의 agent 줄도 같다. 패키지 화면 칸은 `1.3.0 (실행 1.3.1)`)는 agent 칸, 복제 이상(`복제 이상: replication from ... stopped: IO No`처럼 까닭까지)·복제 지연은 엔진 칸의 그 엔진 줄, DB백업 없음·늦음은 DB백업 칸의 그 엔진 줄, 실패한 Job은 실행 칸이다. 왼쪽 필터의 `문제`와 CSV의 `problems`는 전과 같이 모든 문제를 센다.
- **엔진 칸**: 서버의 엔진마다 한 줄이다(`mysql 8.4.13`, 다음 줄 `mongodb 7.0.12`). 줄마다 중지됨·멈춤, PITR 로그(mysql binlog, mongodb oplog, postgresql WAL), 복제 요약, 복제 이상이 붙는다. 필터·검색(`engine:`, `version:`)·엔진으로 묶기·CSV도 모든 엔진을 본다.
- **설치됨 열**: 엔진 말고 설치된 도구·exporter다. exporter(`node_exporter`), 중지됨·멈춤, 업데이트(`mysql 8.4.4 → 8.4.5`, `node_exporter 1.8.2 → 1.9.1`처럼 지금 버전과 올릴 수 있는 버전. 엔진, 도구, exporter에 붙는다. 업데이트 칩이 있는 exporter는 그 칩만 보인다)가 있다. 설치할 수 있는 도구·exporter는 서버 목록에서 뺐다(서버 수정·패키지 화면에서 본다).
- **마지막 DB백업 칸**: DB백업하는 엔진마다 한 줄이다(`mysql 오늘 03:00 (7시간 전) · 12분 · 3.0 GiB · DB복구 시험 통과`, 실패면 `· 실패: 메시지`). DB백업 끔·없음·늦음은 엔진마다 따진다. 왼쪽 필터의 DB백업 값은 가장 나쁜 엔진의 것이다(늦음 > 정상 > 끔).
- **여러 대 선택**: 엔진이 여럿인 서버는 엔진 업데이트 창에서 엔진마다 나온다. 그중 하나를 골라 그 엔진의 롤아웃 확인 화면으로 간다. DB백업 실행은 서버의 엔진마다 하나씩 만든다.
- **열 고르기**: 연락·주소·OS, agent, 설치됨, 마지막 DB백업, 실행을 숨길 수 있다. 고른 것은 브라우저에 남는다.
- **밀도**: 본문 12.5px, 줄 간격 1.35, 표 칸 여백 4px 8px. 서버 수십 대를 한 화면에서 본다.
- **데이터**: 모두 `GET /v1/agents`(heartbeat·인벤토리)와 `/v1/backups`, `/v1/jobs?state=RUNNING`에서 온다. 필터 개수는 controller 메모리에서 센다. 서버 수백 대 규모에서는 새 테이블이 필요 없다.
- **업데이트 대상 판단**: 업데이트 칩을 위해 `pkg_versions` Job을 반복해서 만들지 않는다. agent가 인벤토리를 보낼 때 설치된 엔진·agent·도구·exporter 패키지의 저장소 최신 EVR(`packages[].latest`)과 저장소의 모든 빌드(`versions`, [server-maintenance.md](server-maintenance.md) 5)를 함께 보낸다. 조회 방식은 `pkg_versions`와 같이 조회 전용 reposdir을 쓰고, 6시간마다 한 번 조회한다. 조회에 실패하면 이전 값을 두고 30분 뒤 다시 묻는다. 칩에는 `mysql 8.4.4 → 8.4.5`처럼 나온다.
- **2차로 미룬 것**: agent가 없는 EC2 호스트 비율. controller 역할에 `ec2:DescribeInstances`가 필요해서 1차에는 넣지 않는다.

### 6.2 실행이력 (과거 Job 메뉴)

![실행이력](webui/screens/jobs.png)

- **`변경` 메뉴의 하위 메뉴다**(패키지 · 배포 · 실행이력, 6장 머리말). 2026-12-29 전에는 패키지 화면 위의 버튼이었다. 주소는 그대로다.
- 화면 글에서는 Job을 **실행**이라 부른다(실행 ID, 선택한 실행, 상단 표시 "실행 중 N"). ID(`j-…`), API(`/v1/jobs`), dbactl `job` 명령은 그대로다.
- 목록: 실행 ID, 종류, 서버, 상태, 진행률, 요청자(사람 또는 `schedule`), 시작 시각. 상태·종류·서버로 거른다. 50개씩 끊어 보여 준다.
- **상세는 목록 오른쪽 패널**(`/jobs/<ID>`): 실행 ID를 누르면 표 오른쪽에 패널이 열리고, 표는 요청자·만든 시각 열을 접는다. 패널은 화면에 붙어 있어(sticky) 목록을 내려도 보이고, 내용이 길면 패널 안에서 스크롤한다. 실행 ID 링크와 패널의 `닫기`는 필터·쪽을 그대로 두고, 다시 읽어도 목록 스크롤 위치를 지킨다. 화면 폭이 1100px보다 좁으면 패널이 표 아래로 간다.
- 상세:
  - 상태 머신(DESIGN 5.2)의 단계와 현재 단계, 진행률, 로그(`job_events`)
  - 실패하면 실패 단계와 메시지를 맨 위에 보여 준다
  - `restore`·`restore_test`는 원본 DB백업과 DB복구 시점도 보여 준다
  - MySQL 테이블 시점 DB복구(partial + until)는 테이블, 다시 적용한 행 변경 수, binlog 수, 검증 결과를 따로 보여 준다
- **실행 중인 Job은 2초마다** `GET /v1/jobs/{id}?after=<seq>`로 새 로그만 받아 붙인다.
- 취소 버튼은 대기(PENDING)·수락됨(ACCEPTED)일 때만 켜진다(DESIGN 5.2).

### 6.3 수동 DB백업 (`/backups/new`, 과거 새 Job 화면)

새 Job 화면은 없앴다(v0.5.30). Job은 기능 화면에서 만들어지고, 실행이력은 목록·상세·취소만 한다.

| 하던 일 | 지금 |
|---|---|
| backup | **수동 DB백업** `/backups/new`: 서버(엔진마다 한 줄), DB백업 도구, 저장 위치, 메모(필수), 시작(`not_before`)·만료(`not_after`), prod는 확인 창에서 서버 이름 입력. DB백업 화면의 `수동 DB백업…`과 서버 상세 DB백업 카드에서 온다 |
| restore, restore_test | **DB복구** 화면 `/restore`(6.10). 사전 확인을 거친다 |
| mask set | **마스킹 규칙 묶음** `/masks`([masking.md](masking.md) 5장): 목록·편집기, prod admin만 저장·지우기. DB복구 화면에서 링크 |
| config_apply | **설정 적용** `/config/apply`([config-apply.md](config-apply.md) 10장): 서버(관리하는 엔진마다 한 줄), 프리셋(그 엔진 것만), `이름=값` 줄, 재시작 허락(sqlserver는 없음), 시작·만료, 같은 dbactl 명령. 재시작 허락이나 prod는 확인 창에서 서버 이름 입력. 서버 상세의 안내문에서 온다. 같은 엔진의 다른 서버를 함께 고르면 롤아웃 확인 화면 `/packages/<엔진>/review?a=config`로(10.1, mssql 제외) |
| 패키지 작업 | 패키지 화면(6.9)과 서버 수정(6.8) |

- 예전 주소 `/jobs/new?type=…`는 위 화면으로 넘긴다(원본·DB백업·시점·대상 파라미터는 그대로).
- controller는 `POST /v1/jobs`로 restore·restore_test를 만들 때도 DB복구 사전 확인(`POST /v1/restores/plan`)을 돌려 오류가 있으면 400으로 거부한다. 웹, `dbactl restore run`, `dbactl job create` 어디서 만들어도 같은 규칙이다.
- DB복구는 화면에서 예약하지 않는다. 예약이 필요하면 `dbactl job create --type restore --not-before …`.

### 6.4 DB백업

![DB백업](webui/screens/backups.png)

- **PITR 가능 범위 막대**(서버별, 기본 7일)
  - 파란 구간은 그 시점으로 DB복구할 수 있는 구간이다.
  - 검은 눈금은 전체 DB백업 위치다.
  - binlog·oplog가 끊긴 구간은 빈 칸으로 두고, 오른쪽에 빨간 글씨로 알린다.
- DB복구 시점을 고르고 `이 시점으로 DB복구 시험…`을 누르면 DB복구 화면(6.10, DB복구 시험)으로 간다. 서버와 시점은 채워진 상태다.
- DB백업 표에는 다음 열을 둔다([backup-redesign.md](backup-redesign.md) 3).
  - DB백업 ID, 서버, 종류(자동·수동, 논리·물리, 수동이면 누가·메모), 상태, 걸린 시간, 크기
  - DB복구 시험 결과(`verified_at`)
  - 그 DB백업 때의 설정 sha. 누르면 설정 이력으로 간다(manifest `config_key`).
  - 삭제: 수동 DB백업은 operator(prod는 admin), 자동 DB백업은 admin만. 확인 창을 거친다.
- 제목 옆 **`전체` · `자동` · `수동` 버튼**으로 종류를 고른다(`?kind=auto|manual`, 버튼마다 개수). 파일백업 화면(6.5)과 같은 모양이다. 나머지(위치·상태·env·엔진·서버)는 왼쪽 필터다. 오른쪽 위 `수동 DB백업…`은 수동 DB백업 화면(6.3)으로 간다. 수동 DB백업은 메모가 필수다. 정책은 백업정책 메뉴(6.6)에서 바꾼다.

- 위치 열에 사본(`로컬`·`S3`·`S3 <이름>`)을 칩으로 보이고, 지운 사본은 줄을 긋는다. 로컬에만 있는 DB백업에는 `S3로 복사`(operator). 왼쪽 필터에 위치를 둔다.
- `DB복구…`·`DB복구 시험…`·PITR 막대의 버튼은 DB복구 화면(6.10)으로 간다.

### 6.5 파일백업 (과거 conf 백업·설정 이력)

재설계는 [conf-backup-redesign.md](conf-backup-redesign.md)(1~4단계 구현됨). 위 버튼은 **`전체` · `자동` · `수동`**으로 DB백업 화면(6.4)과 같다. 정책은 백업정책 메뉴의 `파일백업` 버튼(6.6)에 있다. 과거 주소 `/config?tab=policy`는 그리로 넘어간다.

- **전체**(기본, `/config`): `전체`·`자동`·`수동`은 사본 종류다. 서버를 고르지 않으면(왼쪽 `모든 서버`) 모든 서버의 보관 파일 표(서버, 파일, 사본 수, 마지막 사본, 마지막 변경, 마지막 사본이 새로운 순)를 보이고, 파일을 누르면 그 파일의 이력으로 간다(2026-12-29: 전에는 첫 서버를 저절로 골랐다). 서버를 고르면 그 서버의 **파일 목록**(칩: 엔진 파일 먼저, 그다음 패키지 순서, 추가 경로는 끝)이 나오고, 파일을 고르면(`?host=&path=`, 엔진 파일은 `&engine=`도 된다) 아래 이력 표와 비교를 보인다. 데이터는 `GET /v1/conf/files`. 정책이 꺼진 서버면 위에 안내를 보인다. `지금 파일백업…` 버튼, 사본 종류 칩(자동·수동·DB백업 때 사본).
- **자동**(`tab=auto`): 같은 이력에서 자동 사본만 보인다(수동 파일백업·DB백업 때 사본을 뺌).
  - text 형식 파일(logrotate 등)은 옵션 비교 없이 줄 diff만 보이고, 값을 가리지 않는다는 안내를 단다. 요약은 "줄 diff +N -M"이다.
- **수동 파일백업**(`tab=manual`): 서버와 메모를 넣어 만든다(`conf_backup` Job으로 간다). 목록에 서버, 시각, 메모, 만든 사람, 파일 수. 삭제는 dev·stg operator, prod admin.
- 서버 상세에도 파일백업 카드(정책 상태, "백업 N / M개", `파일별 설정`, 사본과 diff 보기)가 있다. `설정`·`파일별 설정`은 백업정책 메뉴로 간다.

![파일백업](webui/screens/config.png)

- 왼쪽 이력 표: 감지 시각, 누가 바꿨는지, 변경 요약, sha.
  - 누가 바꿨는지는 "직접 수정" 또는 Job으로 나뉜다. Job이면 Job으로 가는 링크를 단다.
  - 변경 요약은 `~ / + / -` 개수로 보여 준다.
- 오른쪽 비교는 두 가지 보기로 볼 수 있다. 데이터는 `GET /v1/config/diff`다.
  - **옵션별**: 바뀐 옵션만 보여 준다.
  - **파일 diff**: unified diff로 보여 준다.
- 비밀 값은 agent가 이미 `***`로 가려서 올렸다(DESIGN 8.2). 웹은 받은 그대로 보여 준다.
- 비교 아래 **`사본으로 복원…`**(conf-backup-redesign 14.5, operator 이상·prod admin): 고른 두 사본 중 하나, `파일만 쓰기` / `쓰고 <unit> 재시작`(unit이 있는 패키지만), prod는 서버 이름 입력. `POST /v1/conf/restores`로 `conf_restore` 실행을 만들고 실행 화면으로 간다. 가린 값은 agent가 지금 파일 값으로 채운다.
- 이력 표 각 줄 끝의 **`복원…`**(같은 권한): 최신 사본과 내용이 다른 사본에만(최신 줄, 같은 sha, 파일 삭제 줄은 없음). 그 사본 → 최신 사본 비교 화면(`&restore=1#restore`)을 복원 양식을 펼친 채 열고 그 사본을 고른다.
- 정책이 켜진 서버면 위 안내 줄에 저장 위치(S3·로컬·둘 다)도 보인다.

### 6.6 백업정책

![백업정책](webui/screens/policies.png)

위 버튼은 **`DB백업` · `파일백업` · `예약`**이다(`/policies`, `?tab=file`, `?tab=schedules`). DB백업과 파일백업의 정책을 이 메뉴 한 곳에서 바꾼다. 사본을 보고 만드는 일은 DB백업·파일백업 메뉴에서 한다.

- **DB백업**(기본): 서버별 백업정책 표([backup-redesign.md](backup-redesign.md) 7): 엔진이 있는 서버마다(한 서버에 엔진이 둘이면 두 행) 자동 DB백업(켬·끔, 도구, 실행, 보존)과 PITR(켬·끔, 보관 일수)을 보여 준다. 설정한 적 없는 서버는 둘 다 꺼짐이다. env 기본 행은 없다.
  - 설정 폼에서 **cron 식 아래에 다음 실행 시각 3개**를 미리 보여 준다.
  - 물리 DB백업(XtraBackup)과 전체+증분은 MySQL만 고를 수 있다. 서버에 XtraBackup(`xtrabackup84`·`xtrabackup97`)이 없으면 목록에 `(도구 설치 필요)`가 붙고, 켜서 저장하면 거부된다(서버 수정으로 먼저 설치).
  - 저장 위치(S3·로컬 디렉터리·로컬 + S3), S3 저장소, 로컬 경로, 로컬에 남길 전체 DB백업 수, 로컬 용량 상한(GB)도 같은 폼에서 정한다([backup-redesign.md](backup-redesign.md)).
  - prod에서 자동 DB백업이나 PITR을 끄는 것(설정 지우기 포함)은 admin만 할 수 있다.
  - 서버 상세의 DB백업 카드(엔진마다)에서도 설정으로 갈 수 있다.
- **파일백업**(`tab=file`): 서버마다 켬·끔, 주기, 보존(일·최소 개수), 알림, 대상(빼는 패키지·뺀 파일·따로 정한 파일·추가 경로 수). 설정한 적 없는 서버는 꺼짐(기본값)으로 보인다. 여러 서버를 골라 바꿀 항목만 한 번에 적용한다(`-`는 그대로). 빼는 패키지·추가 경로(`/etc/` 아래, 한 줄에 하나)·추가로 가릴 키도 같은 폼에서 바꾼다. text 파일을 추가하면 가리지 않는다고 경고한다. prod를 끄거나 패키지를 빼는 것은 admin만.
  - **저장 위치**(conf-backup-redesign 14.4): 표의 `위치` 열, 폼의 저장 위치(S3·로컬·로컬 + S3)·S3 저장소(기본 버킷 또는 이름 붙은 저장소)·로컬 경로·로컬 보존 개수(파일마다)·로컬 용량 상한(서버마다 MB). 위치를 바꾸면 파일마다 새 위치에서 이력을 다시 시작한다고 안내하고, 로컬만 고르면 한 번 더 확인한다.
  - **파일별 정책**(`tab=file&edit=<host>`, 서버 행의 `파일별…`): 그 서버에서 agent가 보고한 파일(사본이 없는 것도)을 패키지 순서로 보인다. 파일마다 **백업 체크**, 직접 수정 알림(서버 설정·끔·info·warning), 보존 일수, 파일마다 최소 개수를 정한다. 비워 두면 서버 정책을 따른다. 패키지를 통째로 뺀 파일은 체크를 바꿀 수 없다. prod에서 파일을 빼려면 admin이다(conf-backup-redesign 5.5).
- **예약**(`tab=schedules`, DESIGN 5.3): 이름, env, Job, 실행, 동시 실행 수·실패 시 동작, 다음 실행, 마지막 결과, 켜기·끄기.
  - 예약 이름을 누르면 run 목록과 각 run의 Job을 볼 수 있다.
  - restore는 예약할 수 없다(DESIGN 5.3). 그래서 종류 목록에 넣지 않는다.

### 6.7 감사로그

![감사 로그](webui/screens/audit.png)

- 읽기 전용이다.
- 필터: 누가, 동작, 대상, env, 기간.
- "경로" 열은 `params.via` 값으로 웹과 CLI를 구분한다. 값이 없으면 CLI 또는 시스템이다.
- 다음 이벤트는 강조해서 보여 준다.
  - 로그인 실패: 빨간색
  - `secret.read`, prod 대상 `job.create`: 굵게
- viewer도 볼 수 있다. 다만 자기 역할이 있는 env의 행과 env가 없는 행(로그인 등)만 보인다. 남의 로그인 기록(IP)은 admin만 볼 수 있다.

### 6.8 서버 상세·수정 ([server-edit.md](server-edit.md))

서버 목록에서 서버 이름을 누르면 `/servers/{host}` 상세가 열린다. 프로그램(엔진, agent, 도구, exporter)마다 설치된 버전, 저장소 최신, 상태(실행 중·멈춤·`중지됨`·없음)와 최근 변경 10개를 보여 준다.

| 화면 | 경로 | 내용 |
|---|---|---|
| ① 상세 | `/servers/{host}` | operator면 `수정` 버튼. 끝나지 않은 변경이 있으면 그 변경으로 가는 버튼. 유지관리 카드(자동 마이너 업그레이드, 유지관리 시간 바꾸기, 다음 유지관리, env 순서), 보류 중인 유지관리 표(`지금 적용`, `다음 유지관리 시간에 적용`, `예약 취소`, `이번 건 건너뛰기`), DB백업 카드(읽기 전용). [server-maintenance.md](server-maintenance.md) |
| ② 수정 | `/servers/{host}/edit` | 프로그램마다 작업(유지·설치·업그레이드·삭제·중지·시작)을 고른다. 버전 목록은 agent 인벤토리의 목록을 쓰고(최신·권장·사용 중 서버 수 표시), 인벤토리에 없는 저장소만 `pkg_versions` Job으로 묻는다. `지금 다시 조회`. DB백업 도구가 없는 버전(D15)은 고를 수 없다. 엔진 설치는 저장소도 고른다. `메이저 업그레이드`는 갈 저장소를 고르고, 버전 목록은 그 저장소의 것 ([major-upgrade.md](major-upgrade.md) 6.3) |
| ③ 요약 | `/servers/{host}/review` | 단계(순서·영향·필요한 남은 시간), 시작 시점(즉시 / 다음 유지관리 시간), 막는 이유, 필요한 권한, 확인 입력, 같은 dbactl 명령. `변경 전 파일백업`(기본 켬), `변경 전 수동 DB백업`(기본 끔, 켜면 엔진 단계 앞에 수동 DB백업) |
| ④ 진행 | `/changes/{id}` | 단계별 Job 상태와 진행률. 끝날 때까지 3초마다 갱신. `남은 단계 취소` |

- 상세의 프로그램 표 아래 `메이저 업그레이드 [프로그램 저장소 → 갈 저장소] 점검…`은 `upgrade_check`를 만들고 실행이력으로 간다. 실행이력은 점검 결과를 막음·경고·통과 표로 보여 준다. MongoDB가 있으면 `FCV 올리기…`(서버 이름 입력, `mongodb_fcv`).
- Windows 서버의 상세에는 **sqlserver 패치** 카드(빌드·GDR/CU 경로·맞는 패치·재부팅 필요, `점검 → 적용`, [mssql-patch.md](mssql-patch.md))가 있다. sqlserver가 아직 없으면 **sqlserver 설치** 카드(판·버전·인스턴스·경로·포트, `점검 → 설치`, [mssql-install.md](mssql-install.md))가 대신 나온다. 둘 다 operator 이상, prod는 admin과 서버 이름 입력.
- 의도한 중지는 서버 목록에서 회색 `중지됨` 칩이고 문제 필터(`exporter 멈춤`, DB백업 늦음)에 잡히지 않는다.

#### 6.8.1 서버 허브 (2026-12-29 개편 B)

서버 한 대에 관한 화면을 같은 탭 막대로 잇는다. 하위 메뉴 줄 아래에 `서버이름 env | 개요 · 수정 · DB백업 · 파일백업 · 실행이력 · 로그 · 진단 · 얼럿 · 감사 | 서버 목록`이 보인다(`web_pages.go`의 `hubTabs`, 템플릿은 layout.html).

| 탭 | 화면 |
|---|---|
| 개요 · 수정 | `/servers/{host}`, `/servers/{host}/edit`(요약 `/review`도 수정 탭). 수정은 그 env operator 이상에게만 |
| DB백업 · 파일백업 · 실행이력 · 진단 | 각 목록의 `?host={host}` |
| 로그 | 로그 조회 `/logs/search?host={host}` |
| 얼럿 | 얼럿로그 `?q={host}`(본문 검색) |
| 감사 | 감사로그 `?target={host}` |

- **막대가 나오는 때**: 서버 상세·수정·요약, 그리고 위 목록이 서버 한 대로 걸러졌을 때(값 하나, 와일드카드 없음). 여러 서버이거나 볼 권한이 없는 서버면 나오지 않는다.
- 목록 화면 자체는 그대로다. 막대는 한 서버의 화면들 사이를 오가는 길만 더한다. 상세의 `이 서버의 실행이력` 버튼과 `← 서버 목록` 링크는 막대로 옮겼다.

### 6.9 패키지·롤아웃·변경 ([package-view.md](package-view.md))

| 화면 | 경로 | 내용 |
|---|---|---|
| 서버 목록 패키지 보기 | `/servers?view=packages` | 서버 한 줄 × 관리하는 패키지 열(엔진, agent, 도구, exporter, 모니터링). 칸은 버전·`↑`(새 빌드)·중지됨·멈춤·`○`(설치 가능)·해당 없음. 패키지·상태로 거르기, CSV |
| 패키지 목록 | `/packages` | 패키지마다 설치(서버 수와, 설치된 서버마다 칩 `db-dev-01 0.1.0 → 0.1.1`: 업데이트 있음은 노랑, 멈춤은 빨강, 중지됨은 회색)·최신·업데이트 있음·중지·멈춤·설치 가능 서버 수 |
| 패키지 상세 | `/packages/{name}` | 버전 분포, 권장 버전(저장소마다, 모든 env admin이 바꾼다), 서버별 상태. 서버를 골라 작업(설치·업그레이드·중지·시작·삭제)과 버전(서버들 인벤토리의 목록을 합친 것, 기본은 권장 버전. 없으면 env가 가장 낮은 서버의 `pkg_versions`)을 정한다. 고른 서버에서 그 작업이 안 되는 수를 "가능 n대 / 제외 m대"로 보여 준다. mysql·mongodb는 **DB백업 도구 호환표**(`#compat-h`, DESIGN D15·6.3): 엔진 버전(`*`는 "전체")·도구와 저장소·최소 버전(비면 "서버와 같은 버전 이상")·메모·바꾼 사람. 조회만 하고 바꾸기는 `dbactl compat list|set|rm`. 규칙이 없으면 그 엔진은 업데이트·메이저 업그레이드가 막힌다고 적는다. 서버 수정 화면은 설치된 mysql·mongodb의 호환표로 링크한다 |
| sqlserver 패치 | `/packages#mssql-h` | 패키지 목록 아래. sqlserver 서버마다 빌드·경로·수준·추천 패치·맞는 패치 수·재부팅 필요. sqlserver 서버가 없어도 제목과 안내(연결·설치 방법)가 나온다. 패키지 목록에는 엔진 `mssql`과 도구 `mssqltop` 줄도 있다(설치·업데이트는 서버 상세의 sqlserver 패치·설치 카드, 롤아웃 대상은 아님) |
| 롤아웃 확인 | `/packages/{name}/review` | 서버마다 순서·버전·단계·시작·필요한 권한, 빠지는 서버와 이유. 시작 시점(즉시 / 각 서버의 유지관리 시간), 동시 대수, 실패 시 멈춤·계속, env 순서. prod가 있으면 `prod` 입력 |
| 롤아웃 진행 | `/rollouts/{id}` | 서버별 변경 상태·진행률. 끝날 때까지 3초마다 갱신. `남은 서버 취소` |
| 배포 | `/changes` | `변경` 메뉴의 `배포`. 롤아웃 목록과, 롤아웃에 속하지 않은 서버 배포(서버 한 대의 change) 목록. 화면 글에서는 change를 **배포**라 부른다(배포 상세, 최근 배포, 진행 중인 배포) |

### 6.10 DB복구 (`/restore`, [backup-redesign.md](backup-redesign.md) 10)

- 3단계: ① 원본 서버와 DB백업 하나 또는 시점(PITR), ② 대상 서버와 방식(new-host·in-place·partial, DB복구 시험), ③ `사전 확인` → controller의 확인 목록(오류가 있으면 실행 불가), 필요한 역할, in-place·prod는 서버 이름 입력 → `DB복구 시작`은 Job 상세로 간다.
- 물리 DB백업이면 partial을 끄고 사슬(전체 + 증분)을 보인다. 로컬 사본은 그 서버로만 DB복구한다.
- MySQL partial에서 시점을 고르면 테이블 시점 DB복구다: 확인 목록에 pt-binlog-backfill 설치 여부와 로그 범위가 나온다([mysql-ops.md](mysql-ops.md) 4).
- DB복구 이력: 최근 restore·restore_test Job(시작, 종류, 원본 → 대상, DB백업, 결과, 요청자).
- 과거 데이터 디렉터리: 인벤토리의 `old_dirs`(서버, 경로, 크기, 옮긴 시각)와 `지우기…`(restore_cleanup, operator, prod는 confirm).

### 6.11 스토리지 (`/storage`, [backup-redesign.md](backup-redesign.md) 11)

- 요약 카드: DB백업이 쓰는 공간(S3·로컬), 남은 DB백업 수, 로컬에만 있는 DB백업 수, 과거 데이터 디렉터리 크기.
- 저장소 표: 기본 버킷, 이름 붙인 S3 저장소, 로컬. DB백업 수, 크기, 30일 추세(`storage_usage`), `접근 확인…`(서버를 골라 storage_check Job). admin은 `S3 저장소 추가`·수정·삭제.
- 서버별 표: 백업정책의 저장 위치, 남은 DB백업, S3·로컬 크기, 마지막 DB백업.
- 정리할 만한 것: 90일 넘은 수동 DB백업, 실패한 DB백업, 과거 데이터 디렉터리(큰 것부터).

### 6.12 서버진단 (`/diag`, [diag.md](diag.md) 9)

- 수집 목록(필터, `지금 수집`), 상세(`/diag/{id}`: 트리거 값, 파일 목록, `파일`·`검색` 두 탭, 내려받기, 삭제), 정책 목록·수정(`/diag/policy`: 트리거 이름·변수 칸은 추천 목록이 펼쳐지는 입력, 고르면 줄이 채워짐), 서버 상세 "진단" 카드(트리거와 최근 수집, 상태는 완료·실패·지움). 표·그래프 해석은 하지 않는다(D6, [diag.md](diag.md) Q8).
- prod 수집의 파일·검색·내려받기는 operator 이상만 본다.

### 6.13 얼럿로그 (`/alerts`, [DESIGN.md](DESIGN.md) 9.6)

- controller가 Slack으로 보낸 알림을 최신순으로 보여 준다. 읽기 전용이고, 90일 보관한다.
- 열: 시각, env(없으면 전역), 등급, 결과, 채널(webhook 키), 내용. 결과는 보냄·실패·버림(큐 참)·채널 없음·기록만(Slack 꺼짐)·보내는 중·꺼 둠·묶음(6.17의 설정으로 보내지 않음)이다. 두 번 이상 시도했으면 횟수를, 실패했으면 오류를 함께 보여 준다.
- 필터: env(전체·prod·stg·dev·전역), 등급, 결과, 내용(포함 검색, 대소문자 무시), 기간(24시간·7일·30일). 100건씩 보이고 `이전 기록 →`으로 넘긴다.
- viewer도 볼 수 있다. 자기 역할이 있는 env의 행과 전역 행만 보인다.
- 요약된 알림(서버가 있는 warning·critical, [log-collection.md](log-collection.md) 10.1)은 내용 아래 `요약`을 펼치면 모델의 요약, 상태(done·failed·refused), Slack 스레드에 붙었는지, 모델 이름이 보인다. 모델에 보낸 입력은 웹에 내지 않고 `dbactl alert summary <id> --prompt`로 본다(prod는 prod operator 이상).
- Prometheus(Alertmanager) 알림은 여기에 없다. 모니터링 서버의 Alertmanager에서 본다.

### 6.14 로그수집 (`/logs`, [log-collection.md](log-collection.md) 9)

- ClickHouse에 모은 로그를 운영자 API로 읽어 보여 준다. 탭 네 개(C2·C3, [log-collection.md](log-collection.md) 9장):
  - **수집 현황**(기본, `/v1/log-status`): env별 요약과 서버·출처마다 상태(문제가 위로), 마지막 보냄, 빠진 구간, 24시간 시간별 막대. 원격 출처 담당 수집기와 매핑되지 않은 EC2 그룹.
  - **수집 정책**(`/v1/log-policies`): 서버마다 모을 로그 종류를 켜고 끔(operator 이상). 원격 출처 목록에서 켜기(읽어 보기 뒤)·끄기·삭제. S3·CloudWatch 출처는 양식(`/logs/sources/new`, `/logs/sources/{name}`)에서 등록·수정하고 저장 전에 "읽어 보기"로 처음 5줄을 확인한다(그 env admin, v0.5.94). RDS·EC2·업로드 출처, EC2 대응, 수집기 지정은 `dbactl log source`·`log ec2`·`log collector`.
  - **로그 조회**(`/v1/logs/search`·`/slow`·`/queries`·`/changes`): 표를 골라 서버·출처·등급·사용자·DB·digest·검색어로 거름. 최대 7일, 최신순 100건. 줄을 펼치면 fingerprint·digest.
  - **저장소**(`/v1/logs/storage`·`/volume`): 표마다 크기·행 수·보존(TTL)·가장 오래된 행, 최근 30일 일별 크기.
- 공통 필터: env(볼 수 있는 전체·prod·stg·dev), 서버, 기간(15분~31일) 또는 시작·끝(KST). 100건이 넘으면 `이전 기록 →`.
- prod의 쿼리 원문(slow·general·audit `query`, 변경 `statement`)은 prod operator 이상만 본다. viewer에게는 "(원문 숨김)"과 안내가 보인다. 원문을 본 것은 감사 로그 `log.view`(사람·서버마다 하루 한 번).
- 그래프는 서버에서 만든 SVG이고 색은 진단 그래프와 같은 클래스(`ln0`~`ln7`)를 쓴다(CSP가 인라인 style을 막음).
- 서버 상세의 "최근 오류 로그" 카드: 24시간 warning 이상 20줄과 로그 조회 링크. 로그 수집이 꺼져 있으면(`log.clickhouse_url` 없음) 카드가 없다.

### 6.15 시스템 (`/system`)

이 시스템 자체의 상태. DB 서버는 서버 화면이고, controller·ClickHouse 서버는 agent가 없어 서버 목록에 넣지 않는다. 상단 바 오른쪽, 감사로그 옆. 읽기 전용이고 모든 운영자가 본다(`GET /v1/system`).

| 카드 | 내용 |
|---|---|
| 문제 | 실패한 확인. critical(빨강)이 먼저: 메타DB 접속 실패, vault 봉인, 내부 CA 만료 180일 이내, ClickHouse 접속 실패. warning: controller 서버 인증서(agent용·웹) 만료 30일 이내, 상태 폴더·ClickHouse 디스크 여유 10% 미만, 최근 24시간 Slack 실패·버림, 모니터링 서버의 `/sd` 조회가 10분 넘게 없음(controller 시작 10분 뒤부터) |
| controller | 버전, 시작 시각, 내부 CA 만료(남은 날), 서버 인증서 만료(기동 때 만듦, 웹은 `web.cert_file`일 수 있음), vault 열림·봉인과 모드, 상태 폴더와 디스크 여유(Linux) |
| 메타DB | 연결, 스키마(마지막 마이그레이션). 메타DB 백업과 키 보관은 deploy-controller.md |
| ClickHouse | 주소, 연결·버전, 디스크마다 여유, env별(prod·stg·dev·global) 크기·행·오늘 적재·가장 오래된 날·보존(TTL). 표별은 로그수집 › 저장. 로그 수집이 꺼져 있으면 그렇게 적는다 |
| 알림·모니터링 | Slack 설정 여부·마지막 알림과 결과·24시간 실패 수, 모니터링 서버의 마지막 `/sd` 조회, S3 저장소는 스토리지 화면 링크 |

- 문제가 있으면 모든 화면의 상단 바에 `시스템 이상 N` 칩. 1분 지난 결과를 쓰고 다시 확인은 뒤에서 한다(화면이 ClickHouse를 기다리지 않음). 이 화면을 열면 그 자리에서 다시 확인한다(최대 10초).
- controller가 멈추면 이 화면도 없다. 그때는 모니터링 서버의 `DBAControllerDown`.

### 6.17 얼럿설정 (`/alerts/rules`, [DESIGN.md](DESIGN.md) 9.7)

- env(prod·stg·dev·전역)를 하나씩 고른다. 위에는 그 env의 기본값(최소 등급, 반복 묶기, 따로 정하지 않은 종류를 보낼지), 아래에는 모든 알림 종류가 나온다.
- 종류마다 보냄(켜기·끄기), 반복 묶기(기본값·묶지 않음·30분·6시간·1일·1주일, `dbactl`로 정한 다른 값도 보임), 최근 7일 건수와 그중 보내지 않은 건수, 바꾼 사람이 보인다. `기본값으로`는 그 종류의 규칙을 지운다.
- 바꾸면 바로 저장한다. prod에서 끌 때만 확인 창으로 묻는다. 그 env의 operator 이상(전역은 아무 env의 operator 이상)이 바꾸고, 나머지는 보기만 한다.

### 6.16 확인할 것 (`/`, 첫 화면)

로그인하면 처음 보이는 화면이다(2026-12-29 개편 C, 그 전에는 `/`가 서버 화면으로 넘어갔다). 지금 손봐야 할 것을 여러 화면에서 모아 한곳에 보이고, 줄마다 처리할 화면으로 간다. 상단 메뉴 맨 앞 `확인할 것`과 왼쪽 위 로고가 이 화면이다.

| 카드 | 출처 | 링크 |
|---|---|---|
| 시스템 이상 | 시스템 확인(6.15)의 마지막 결과(1분 지나면 뒤에서 다시 확인) | 시스템 화면 |
| 서버 문제 종류마다 한 카드: 오프라인, 복제 이상, DB백업 늦음, 인증서 30일 이내, exporter 멈춤, 최근 실행 실패 | 서버 화면(6.1)의 문제 칩과 같은 계산(`serverRows`의 `ProblemsBy`) | 서버 이름 → 서버 상세, 카드 제목 옆 → 서버 목록 `?problem=` |
| 최근 24시간 얼럿 | 얼럿로그의 critical·warning(최근 10건, 개수는 전부) | 얼럿로그 `?period=24h` |

- 문제가 없는 카드는 보이지 않는다. 모두 비면 `이상 없음` 한 줄.
- **업데이트 있음은 카드로 만들지 않는다.** 급하지 않고 점검 시간에 할 일이라 개수와 서버 목록 링크만 아래에 한 줄.
- 30초마다 뒤에서 새로 고친다(`data-live`). 권한이 없는 env의 서버는 서버 화면처럼 나오지 않는다.

## 7. 새로 필요한 API

M7에서 운영자 API에 더한 것이다.

| 경로 | 내용 |
|---|---|
| `GET /v1/audit?actor=&action=&target=&env=&since=&until=&before=<id>&limit=` | 감사 로그 조회. 최신순, 커서 방식 페이지. store에 `ListAudit`를 추가하고 `audit_log(ts)` 인덱스를 확인한다. dbactl에도 `audit list`를 추가한다 |
| `GET /v1/jobs/{id}?after=<seq>` | `seq`보다 뒤의 이벤트만 돌려준다. 로그가 긴 Job을 polling할 때 쓴다 |
| `GET /v1/pitr?host=&engine=&days=7` | PITR 가능 구간 목록(아래 계산 방법 참고). 결과는 1분 동안 캐시한다 |

**PITR 구간 계산.** 보존 주기(retention)와 같은 버킷 목록을 쓴다.

- **시작**: 일관된(`consistent`) 전체 DB백업의 `started_at`이다. DB백업마다 구간이 하나씩 시작된다.
- **MySQL**: `binlog/<server_uuid>/`의 파일 이름 번호가 이어지는 동안 구간이 계속된다. 번호가 빠지면 거기서 구간이 끊긴다. 끝은 마지막 파일의 업로드 시각이다. 업로드 시각은 근사값이므로, 화면에는 heartbeat의 `pitr_lag`도 같이 보여 준다.
- **MongoDB**: 조각 이름(`<after>-<last>`)에 시작·끝 시각이 들어 있다. 앞 조각의 `last`와 다음 조각의 `after`가 이어지지 않으면 거기서 구간이 끊긴다.

## 8. 데이터 모델 변경

`internal/controller/store/migrations/0011_web.sql`. MySQL store와 memory store(테스트용)에 같이 넣는다.

```
web_users(user_id PK /* OS 사용자 이름 */, password_hash, must_change_password,
          totp_key_id, totp_secret_enc NULL, totp_last_step,
          failed_count, locked_until NULL, disabled,
          created_by, created_at, updated_at, last_login_at NULL)
web_sessions(id_hash PK /* sha256(cookie) */, user_id, stage[partial|full],
             created_at, last_seen, expires_at, ip, user_agent)
             -- INDEX(user_id), INDEX(expires_at). 만료 행은 monitor 주기에 지운다
```

`audit_log`는 바꾸지 않는다. `via`와 IP는 `params`에 넣는다.

## 9. 보안

| 위협 | 대책 |
|---|---|
| CSRF | `SameSite=Strict` 쿠키를 쓴다. 상태를 바꾸는 요청(GET 이외)은 세션별 CSRF 토큰 헤더(`X-CSRF-Token`)와 `Origin` 헤더를 확인한다 |
| XSS | `html/template` 자동 이스케이프를 쓰고, `innerHTML`을 쓰지 않는다. CSP는 `default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; frame-ancestors 'none'`. 인라인 스크립트·스타일은 쓰지 않는다. 시안의 인라인 스타일은 구현할 때 CSS 파일로 옮긴다 |
| 클릭재킹 | `frame-ancestors 'none'`, `X-Frame-Options: DENY` |
| 세션 탈취 | `HttpOnly`·`Secure` 쿠키, 최대 수명 12시간(`session_idle`을 주면 유휴 만료도), 비밀번호 변경 시 모든 세션 끊기 |
| 무차별 대입 | IP별 속도 제한(1분 10회), TOTP, argon2id. 계정 잠금은 하지 않는다 |
| 정보 노출 | 비밀 조회 API를 열지 않는다. 설정 diff는 agent가 가린 값만 받는다. 오류 응답에 내부 경로나 SQL을 넣지 않는다 |
| 로그 | 요청 로그에 쿠키, 비밀번호, TOTP 코드를 남기지 않는다 |

기타 헤더: `Strict-Transport-Security`, `Referrer-Policy: same-origin`(다른 사이트로는 Referer를 보내지 않는다. `no-referrer`로 하면 브라우저가 같은 사이트의 폼 전송에도 `Origin: null`을 붙여 Origin 검사에 걸린다), `X-Content-Type-Options: nosniff`, `Cache-Control: no-store`(정적 자원 제외).

## 10. 화면 갱신

- WebSocket이나 SSE는 쓰지 않고 **polling**만 한다. 프록시나 LB를 거쳐도 문제가 없고 구현이 단순하다.

  | 대상 | 주기 |
  |---|---|
  | 실행 중인 실행 상세(새 로그만) | 2초 |
  | 진행 중인 배포(`/changes/{id}`)·롤아웃(`/rollouts/{id}`) | 3초 |
  | 실행이력, 배포 목록, 서버 목록 | 10초 |
  | 그 밖의 화면 | 수동 새로고침 |
- 탭이 보이지 않거나(`document.hidden`) 확인 창이 열려 있거나 목록에서 서버를 고르고 있으면 갱신하지 않는다.
- polling 요청은 유휴 만료 시간을 늘리지 않는다(4.5, `X-Background: 1`). 그래서 `session_idle`을 주었으면 화면을 켜 두고 자리를 비워도 그 시간 뒤에 로그아웃된다.

## 11. 테스트

| 종류 | 내용 |
|---|---|
| 단위 | TOTP(RFC 6238 시험 벡터, ±1스텝, 재사용 거부), argon2id 해시·검증, 실패해도 잠그지 않음, 세션 유휴(설정했을 때)·최대 만료, CSRF·Origin 거부, allowlist 밖 경로는 404 |
| 권한 | 역할(viewer·operator·admin) × env × Job 타입 조합을 표로 만들어, 웹 경로와 unix socket 경로가 **같은 결과**를 내는지 비교한다 |
| e2e | `test/e2e`에서 controller(memory store) + 가짜 agent를 띄워 시험한다. 흐름: 로그인 → OTP 등록 → Job 생성(`confirm` 포함) → 진행 polling → 감사 로그에 `via=web`이 남는지 확인 |
| 스크린샷 | DESIGN 3.3의 방식(chromedp, `go test ./test/e2e/ -run Screenshots`)이다. 이 문서 6장의 화면을 역할별로 찍고, 주요 상태도 찍는다: Job 실행 중·실패, DB백업 없음, 오프라인 agent, 확인 창. 결과는 `test/e2e/out/screenshots/index.html` 갤러리로 본다. 픽셀 비교는 하지 않는다 |
| 폐쇄망 | 스크린샷 테스트에서 브라우저 네트워크 요청을 기록해, controller 밖으로 나간 요청이 하나라도 있으면 실패시킨다 |
| 데모 | `DBA_DEMO_OUT=<폴더> go test ./test/e2e/ -run '^TestDemo$'`가 스크린샷 테스트의 시안 데이터로 화면을 떠서, 링크·필터·확인 창이 동작하는 정적 사본을 만든다. 아무것도 실행하지 않는다 |
| 가이드 그림 | `DBA_GUIDE_OUT=docs/webui/screens/guide DBA_DEMO_CLICKHOUSE_URL=<시험용 ClickHouse> go test ./test/e2e/ -run '^TestGuideShots$'`가 같은 시안 데이터로 [webui-guide.md](webui-guide.md)의 그림을 모두 다시 찍는다. 화면을 바꾸면 다시 찍어 눈으로 보고 커밋한다 |
| 실습 환경 | `sh test/linux/lab.sh up`이 docker에 실제 rpm 환경을 만든다(아래). 웹 UI로 업그레이드를 직접 해 본다 |

### 11.1 실습 환경 (`test/linux/lab.sh`)

AL2023 systemd 컨테이너에 controller, 서명 yum 저장소, DB 서버 세 대를 만든다. MySQL·MongoDB는 공식 배포본으로 rpmbuilder spec을 써서 만든 실제 rpm이다.

| 컨테이너 | 내용 |
|---|---|
| `dbaagent-lab-ctl` | controller(메타DB는 `dbaagent-lab-metadb`, DB백업은 `dbaagent-lab-s3`), 웹 UI `https://localhost:8444`, 저장소 `http://repo:8080` |
| `dbaagent-lab-db1` | `db-prod-01` (prod) MySQL |
| `dbaagent-lab-db2` | `db-stg-01` (stg) MySQL |
| `dbaagent-lab-db3` | `db-dev-01` (dev) MongoDB |

처음에는 낮은 버전을 설치하고, 마지막에 저장소에 새 버전을 넣는다. 그러면 서버 화면에 업데이트 칩이 뜬다.

| 대상 | 설치된 버전 → 저장소 최신 | 웹 UI에서 |
|---|---|---|
| MySQL | 8.4.13 → 8.4.13.1 | 엔진 업데이트 (prod는 호스트 이름 확인) |
| MongoDB | 8.3.16 → 8.3.17 | 엔진 업데이트 |
| dba-agent | 1.0.0 → 1.0.1 | agent 업데이트 |
| mongosh | 2.14.0 → 2.14.3 | 도구 업데이트 |
| mysqld_exporter | 0.17.2 → 0.21.0 | exporter 업데이트(서버 수정 또는 패키지 화면) |
| node_exporter | 없음 → 1.9.1 | 설치는 서버 수정 또는 패키지 화면 |

- 처음 `up`은 20~30분 걸린다. 끝나면 웹 주소와 alice의 임시 비밀번호(`alice`)를 출력한다. 처음 로그인하면 비밀번호를 바꾸고 OTP 앱에 QR을 등록한다.
- `info`, `status`, `stop`·`start`(데이터 유지), `reset-login`(임시 비밀번호 다시 받기, OTP 지움), `shell <ctl|db1|db2|db3>`, `down`(모두 지움)을 쓴다.
- `deploy`는 지금 소스로 controller·dbactl·agent 바이너리만 바꾸고 재시작한다(rpm 버전은 그대로). 개발 중에 다시 `up` 하지 않고 시험할 때 쓴다.
- exporter·도구의 설치·삭제·중지는 서버 상세의 `수정`(6.8)으로도 할 수 있다.
- 공식 배포본은 `bin/linux-test/cache`에 한 번만 받는다.

## 12. 작업 순서 (M7, 4주)

M7(인증·세션 → 공통 레이아웃과 조회 화면 → 서버 화면 필터·테마 → Job 생성·정책·감사 로그·테스트)은 끝났다. 그 뒤 화면은 각 설계 문서(server-edit, package-view, server-maintenance, backup-redesign, conf-backup-redesign, diag)에서 더했다.

## 13. 개발 전에 정할 것

| # | 항목 | 제안 |
|---|---|---|
| W1 | web 포트와 접근 대역 | `:8444`(8443은 agent용). 사무실·VPN 대역만 보안 그룹으로 허용 |
| W2 | TLS 인증서 | 사내 CA 인증서가 있으면 그것을 쓴다. 없으면 내부 CA로 발급하고, 운영자 PC에 CA를 배포한다 |
| W3 | 한 사용자의 동시 세션 | 제한하지 않는다(브라우저 여러 개 허용). 대신 `dbactl web user list`에 세션 수를 보여 준다 |
| W4 | 웹에서 역할·계정 관리 | 1차에서는 하지 않는다(dbactl만). 필요하면 2차에 admin 전용 화면 |
| W5 | ~~로그인 잠금 Slack 알림~~ | 계정 잠금을 없애면서 뺐다(v0.5.26) |
