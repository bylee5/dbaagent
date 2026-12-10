# dba-agent 웹 UI 설계 (M7)

- 상태: v0.2 (2026-12-10), M7 구현 완료. 운영 절차는 [operations.md 5장](operations.md#5-웹-ui)
- 관련: [DESIGN.md](DESIGN.md) D2, D19, 3.3(운영자 API와 웹 UI), 3.6(환경별 안전 규칙), 11.1 M7
- 시안: [webui/screens/](webui/screens/)(화이트)와 [webui/screens/dark/](webui/screens/dark/)(어두운)의 PNG, [webui/mockups/](webui/mockups/)의 HTML. HTML은 브라우저로 열면 상단 탭으로 화면을 옮겨 다니고, 오른쪽 위에서 테마를 바꿀 수 있다. 데이터는 모두 예시다.

---

## 1. 목표와 범위

dbactl로 하던 조회와 Job 생성을 브라우저에서도 할 수 있게 한다. **웹 UI는 기능을 새로 만들지 않는다.** 이미 있는 운영자 API와 권한 모델을 그대로 쓰고, 화면은 그 위에 얹는다(D2).

| 하는 것 | 하지 않는 것 (dbactl로만) |
|---|---|
| agent·인벤토리, Job, 백업·PITR 범위, 설정 이력·diff, 백업 정책·예약, 감사 로그 조회 | 비밀 조회(`secret get`), vault `rekey`·`export` |
| Job 생성: install·update·backup·restore·restore_test·agent_update, Job 취소, 여러 서버 업데이트 예약 | 역할 부여(`role set`), 웹 계정 관리(`web user`) |
| 백업 정책 추가·수정·삭제, 예약 만들기·켜기·끄기 | agent 등록 토큰 발급, 호환표(`pkg compat`) 수정, 보존 주기 수동 실행 |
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
- JS는 아래 일만 한다. 모두 `static/app.js` 한 파일(목표 800줄 이하)에 둔다.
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
  session_idle: 30m
  session_max: 12h
  trusted_proxies: []        # 앞에 LB를 둘 때만. X-Forwarded-For를 믿을 주소
```

## 4. 인증

### 4.1 계정

- 계정은 admin이 dbactl로 만든다. 웹에서는 계정을 만들거나 역할을 바꿀 수 없다.

  ```
  dbactl web user add <id>            # 임시 비밀번호를 한 번만 출력
  dbactl web user reset <id> [--totp] # 새 임시 비밀번호, 잠금 해제. --totp면 OTP도 다시 등록
  dbactl web user disable|enable <id>
  dbactl web user list                # 상태, 마지막 로그인, 잠금 여부, OTP 등록 여부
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
  실패 횟수 +1            │예                                 │
  5회면 15분 잠금         ▼                                   │
                    TOTP 6자리 ──ok──▶ 세션 발급 ◀────────────┘
                          │fail
                          ▼
                       실패 횟수 +1
```

- 1단계를 통과하면 **5분 동안만 유효한 "반쯤 로그인" 토큰**을 쿠키로 준다. 이 토큰으로는 TOTP 입력, OTP 등록, 비밀번호 변경 말고는 아무것도 할 수 없다.
- 실패 메시지는 "ID 또는 비밀번호가 맞지 않습니다" 하나로 통일한다. 없는 ID인지, 잠긴 계정인지 알려 주지 않는다. 잠겼다는 사실만은 알려 준다.

### 4.3 비밀번호

- argon2id(`golang.org/x/crypto/argon2`)로 해시해 저장한다. 파라미터는 m=64MiB, t=1, p=4(RFC 9106 두 번째 권장값)이고, 해시 문자열에 함께 넣어서 나중에 바꿀 수 있게 한다.
- 12자 이상이어야 하고, ID와 같거나 ID를 포함하면 안 된다. 그 밖의 조합 규칙은 두지 않는다.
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
| 유휴 만료 | 30분. 화면 자동 갱신(polling)은 유휴 시간을 늘리지 않는다(`X-Background: 1` 헤더) |
| 최대 수명 | 12시간 |
| 갱신 | `last_seen`은 1분에 한 번만 DB에 쓴다 |
| 끊기 | 로그아웃, 비밀번호 변경·`reset`·`disable`, 역할이 모두 없어졌을 때 |

### 4.6 잠금과 감사

- 비밀번호 실패와 TOTP 실패를 합쳐 5회 연속 실패하면 15분 동안 잠근다. 성공하면 횟수를 0으로 되돌린다.
- 같은 IP의 로그인 시도는 1분에 10회로 제한한다. 존재하지 않는 ID를 바꿔 가며 시도하는 경우에 대비한다.
- 감사 로그 action 목록:

  | action | 기록하는 때 |
  |---|---|
  | `web.login` | 로그인 성공 (IP, User-Agent) |
  | `web.login_failed` | 실패 (단계, IP) |
  | `web.lock` | 잠금. prod 역할을 가진 계정이면 Slack Warning도 보낸다 |
  | `web.logout` | 로그아웃 |
  | `web.password` | 비밀번호 변경 |
  | `web.totp_enroll` | OTP 등록 |
  | `web.user_add`, `web.user_reset`, `web.user_disable`, `web.user_enable` | dbactl로 계정을 관리했을 때 |

## 5. 권한

### 5.1 웹에 여는 API (allowlist)

| 경로 | 웹 | 비고 |
|---|---|---|
| `GET /v1/whoami`, `GET /v1/agents` | ✅ | agent 목록에 인벤토리가 들어 있다 |
| `GET /v1/jobs`, `GET /v1/jobs/{id}` | ✅ | `?after=<seq>` 추가(7) |
| `POST /v1/jobs` | ✅ | 타입은 install·update·backup·restore·restore_test·agent_update만 허용. 새 Job 화면의 버전 목록을 위해 조회 전용 `pkg_versions`도 허용한다 |
| `POST /v1/jobs/{id}/cancel` | ✅ | |
| `GET /v1/backups`, `GET /v1/backups/{id}`, `GET /v1/pitr` | ✅ | `pitr`는 새 API(7) |
| `GET/PUT/DELETE /v1/backup-policies`, `GET .../effective` | ✅ | |
| `GET/POST /v1/schedules`, `.../enable`, `.../disable` | ✅ | |
| `GET /v1/config/history`, `/show`, `/diff` | ✅ | |
| `GET /v1/audit` | ✅ | 새 API(7) |
| `GET /v1/compat` | ✅ | 조회만. 새 Job 화면이 버전 목록에 호환 여부를 표시할 때 쓴다 |
| `GET /v1/secrets`, `GET /v1/secrets/{host}/{name}` | ❌ | 비밀 조회는 dbactl만(3.3) |
| `POST /v1/vault/*`, `PUT /v1/roles`, `POST /v1/tokens` | ❌ | |
| `PUT/DELETE /v1/compat`, `POST /v1/retention/run` | ❌ | |

### 5.2 역할별 화면

| | viewer | operator | admin |
|---|---|---|---|
| 모든 조회 화면 | ✅ | ✅ | ✅ |
| 새 Job, Job 취소, 백업 실행 | — | ✅ (3.6 규칙) | ✅ |
| prod `restore in-place`, prod → 비prod 복구 | — | — | ✅ |
| 정책·예약 변경 | — | ✅ | ✅ |

- 역할은 env별로 다르다(DESIGN 3.3). 화면은 **그 행의 env에서 가진 역할**로 버튼을 보이거나 숨긴다. 예를 들어 dev operator·prod viewer인 사용자에게는 dev 서버에만 `백업 실행`이 보인다.
- 권한이 없는 env의 행은 목록에 나오지 않는다. 기존 API가 이미 그렇게 거른다.

### 5.3 위험 작업 확인

![새 Job과 확인 창](webui/screens/job-new.png)

- DESIGN 3.6에서 `confirm`이 필요한 Job은 **서버 이름을 직접 입력**해야 실행 버튼이 켜진다. 입력값은 그대로 API의 `confirm` 필드로 간다. 서버도 같은 규칙으로 다시 검사한다.
- 확인 창에는 다음을 보여 준다.
  - 대상 서버
  - 바뀌는 내용(버전 등)
  - 영향(재시작, binlog 수집 일시 중지 등)
  - 감사 로그에 남는 이름
- 폼 아래에 **같은 동작의 dbactl 명령**을 보여 준다. 운영자가 웹과 CLI를 같은 모델로 이해하게 하고, 그대로 복사해 쓸 수도 있다.

## 6. 화면

공통 레이아웃

- **상단**: 탭(서버, Job, 백업, 설정 이력, 정책·일정, 감사 로그), 실행 중인 Job 수, 테마 선택(화이트·어두운), 사용자·역할, 로그아웃.
- **목록 화면**(서버, Job, 백업, 설정 이력, 감사 로그): 왼쪽에 필터를 두고, 항목마다 개수를 보여 준다. 필터 값은 URL 쿼리에 담는다. 그래서 링크로 공유할 수 있고, 서버가 걸러서 렌더링한다.
- **시각**: Asia/Seoul로 보여 준다. 마우스를 올리면 UTC를 함께 보여 준다.

어두운 테마의 같은 화면은 `webui/screens/dark/`에 있다.

### 6.1 서버 (첫 화면)

![서버](webui/screens/servers.png)

| 영역 | 내용 |
|---|---|
| 저장된 보기 | "전체 서버", "prod mysql", "문제 있는 서버"처럼 필터 조합에 이름을 붙여 둔다. 1차는 브라우저에 저장 |
| 왼쪽 필터 | 상태, env, 엔진·버전, agent 버전, 백업(24시간 안 성공·넘음·정책 끔), 문제(PITR 지연 1분 이상, 인증서 30일 이내, exporter 멈춤, 설정 확인 멈춤). 항목마다 서버 수 |
| 안내 카드 3개 | ① 업데이트 대상: agent 최신 버전과 다른 서버, 저장소에 더 새 마이너가 있는 엔진. `업데이트 예약 →` ② 문제 있는 서버: 오프라인, PITR 지연, 인증서 만료 임박, 백업 늦음. `문제 보기`는 해당 필터를 건다 ③ 백업 정상 비율과 복구 시험 통과 수 |
| 검색·묶기 | `env:prod engine:mysql version:8.4.*` 같은 `키:값` 검색식. env·엔진 버전·agent 버전으로 묶어 보기 |
| 여러 대 선택 | 선택한 서버에 agent 업데이트, 엔진 업데이트, 도구 업데이트(`tool_update`, 설치된 도구 모두), 백업 실행. 업데이트는 예약(DESIGN 5.3)으로 만든다: env 하나 + hosts[], max_parallel 1, 실패 시 중단. 선택한 서버의 env가 여럿이면 env마다 예약을 하나씩 만든다 |
| 표 | 서버 한 대가 한 줄이다. 서버·env, 마지막 연락·주소·OS, 엔진·버전, agent 버전(최신 초록·낡음 노랑), 상태·기능 칩, 마지막 백업(시작·걸린 시간, 크기와 실패 메시지는 툴팁), 진행 중이거나 실패한 Job |
| 기타 | CSV 내려받기(서버가 만든다), 열 고르기, 페이지당 개수 |

- **상태·기능 칩**: 한 줄에 문제 칩(빨강·노랑)이 먼저 오고 기능 칩이 뒤따른다. 문제 칩은 오프라인, PITR 지연, 인증서 만료 임박, 백업 늦음, 업데이트(`mysql 8.4.4 → 8.4.5`, `node_exporter 1.8.2 → 1.9.1`처럼 지금 버전과 올릴 수 있는 버전. 엔진, 도구, agent, exporter에 붙는다)다. 기능 칩은 binlog·oplog 수집, exporter(`node_exporter`처럼), 백업 끔이다. 칸 폭은 화면 폭에 맞춰 줄고, 넘치는 칩은 잘려 `…`로 끝난다. 마우스를 올리면 전체 목록이 툴팁으로 보인다.
- **밀도**: 본문 12.5px, 줄 간격 1.35, 표 칸 여백 4px 8px. 서버 수십 대를 한 화면에서 본다.
- **데이터**: 모두 `GET /v1/agents`(heartbeat·인벤토리)와 `/v1/backups`, `/v1/jobs?state=RUNNING`에서 온다. 필터 개수는 controller 메모리에서 센다. 서버 수백 대 규모에서는 새 테이블이 필요 없다.
- **업데이트 대상 판단(agent 기능 추가)**: 지금은 저장소의 버전 목록을 보려면 그 서버에 `pkg_versions` Job을 띄워야 한다(`dbactl pkg versions`). 카드를 위해 Job을 반복해서 만들지는 않는다. 대신 agent가 인벤토리를 보낼 때, 설치된 엔진·agent·도구·exporter 패키지의 저장소 최신 EVR을 함께 보내게 한다. 조회 방식은 `pkg_versions`와 같이 조회 전용 reposdir을 쓰고, 6시간마다 한 번 조회한다. 조회에 실패하면 이전 값을 두고 30분 뒤 다시 묻는다. 결과는 인벤토리 `packages[].latest`로 오고, 카드에 "mysql → 8.4.5", 칩에 `mysql 8.4.4 → 8.4.5`처럼 나온다.
- **2차로 미룬 것**: agent가 없는 EC2 호스트 비율. controller 역할에 `ec2:DescribeInstances`가 필요해서 1차에는 넣지 않는다.

### 6.2 Job

![Job](webui/screens/jobs.png)

- 목록: Job ID, 종류, 서버, 상태, 진행률, 요청자(사람 또는 `schedule`), 시작 시각. 상태·종류·서버로 거른다. 50개씩 끊어 보여 준다.
- 상세:
  - 상태 머신(DESIGN 5.2)의 단계와 현재 단계, 진행률, 로그(`job_events`)
  - 실패하면 실패 단계와 메시지를 맨 위에 보여 준다
  - `restore`·`restore_test`는 원본 백업과 복구 시점도 보여 준다
- **실행 중인 Job은 2초마다** `GET /v1/jobs/{id}?after=<seq>`로 새 로그만 받아 붙인다.
- 취소 버튼은 PENDING·ACCEPTED일 때만 켜진다(DESIGN 5.2).

### 6.3 새 Job

위 5.3 그림. Job 종류마다 폼이 다르다.

| 종류 | 입력 |
|---|---|
| install | 엔진, 저장소, 버전(저장소 목록에서 선택), 초기 설정(키·값) |
| update | 버전(설치된 메이저의 저장소 목록), 다운그레이드 허용 |
| tool_update | 도구(비우면 설치된 도구 모두), 버전(도구를 골랐을 때, 그 저장소 목록), 다운그레이드 허용 |
| backup | 없음 |
| restore | 원본 백업(목록) 또는 원본 서버 + 시점(PITR), 방식(`new-host`·`in-place`·`partial`), 대상 |
| restore_test | 원본 서버, 시험 서버 |

- 공통 입력: 시작 시각(`not_before`), 만료(`not_after`).
- 버전 목록에는 백업 도구 호환(D15) 여부를 함께 표시한다. 호환되지 않는 버전은 고를 수 없게 한다.

### 6.4 백업

![백업](webui/screens/backups.png)

- **PITR 가능 범위 막대**(서버별, 기본 7일)
  - 파란 구간은 그 시점으로 복구할 수 있는 구간이다.
  - 검은 눈금은 전체 백업 위치다.
  - binlog·oplog가 끊긴 구간은 빈 칸으로 두고, 오른쪽에 빨간 글씨로 알린다.
- 복구 시점을 고르고 `이 시점으로 복구 시험…`을 누르면 새 Job 화면(restore_test)으로 간다. 서버와 시점은 채워진 상태다.
- 백업 표에는 다음 열을 둔다.
  - 백업 ID, 서버, 상태, 걸린 시간, 크기
  - 복구 시험 결과(`verified_at`)
  - 그 백업 때의 설정 sha. 누르면 설정 이력으로 간다(manifest `config_key`).

### 6.5 설정 이력

![설정 이력](webui/screens/config.png)

- 왼쪽 이력 표: 감지 시각, 누가 바꿨는지, 변경 요약, sha.
  - 누가 바꿨는지는 "손 수정" 또는 Job으로 나뉜다. Job이면 Job으로 가는 링크를 단다.
  - 변경 요약은 `~ / + / -` 개수로 보여 준다.
- 오른쪽 비교는 두 가지 보기로 볼 수 있다. 데이터는 `GET /v1/config/diff`다.
  - **옵션별**: 바뀐 옵션만 보여 준다.
  - **파일 diff**: unified diff로 보여 준다.
- 비밀 값은 agent가 이미 `***`로 가려서 올렸다(DESIGN 8.2). 웹은 받은 그대로 보여 준다.

### 6.6 백업 정책·일정

![백업 정책·일정](webui/screens/policies.png)

- 백업 정책 표(DESIGN 7.4.1): env 기본 행과 호스트 행을 보여 준다. 호스트 행이 env 기본 행을 덮어쓴다.
  - 추가·수정 폼에서 **cron 식 아래에 다음 실행 시각 3개**를 미리 보여 준다.
  - 호스트를 고르면 실제로 적용될 정책을 함께 보여 준다(`/effective`).
- 예약 표(DESIGN 5.3): 이름, env, Job, 실행, 동시 실행 수·실패 시 동작, 다음 실행, 마지막 결과, 켜기·끄기.
  - 예약 이름을 누르면 run 목록과 각 run의 Job을 볼 수 있다.
  - restore는 예약할 수 없다(DESIGN 5.3). 그래서 종류 목록에 넣지 않는다.

### 6.7 감사 로그

![감사 로그](webui/screens/audit.png)

- 읽기 전용이다.
- 필터: 누가, 동작, 대상, env, 기간.
- "경로" 열은 `params.via` 값으로 웹과 CLI를 구분한다. 값이 없으면 CLI 또는 시스템이다.
- 다음 이벤트는 강조해서 보여 준다.
  - 로그인 실패·잠금: 빨간색
  - `secret.read`, prod 대상 `job.create`: 굵게
- viewer도 볼 수 있다. 다만 자기 역할이 있는 env의 행과 env가 없는 행(로그인 등)만 보인다. 남의 로그인 기록(IP)은 admin만 볼 수 있다.

## 7. 새로 필요한 API

| 경로 | 내용 |
|---|---|
| `GET /v1/audit?actor=&action=&target=&env=&since=&until=&before=<id>&limit=` | 감사 로그 조회. 최신순, 커서 방식 페이지. store에 `ListAudit`를 추가하고 `audit_log(ts)` 인덱스를 확인한다. dbactl에도 `audit list`를 추가한다 |
| `GET /v1/jobs/{id}?after=<seq>` | `seq`보다 뒤의 이벤트만 돌려준다. 로그가 긴 Job을 polling할 때 쓴다 |
| `GET /v1/pitr?host=&engine=&days=7` | PITR 가능 구간 목록(아래 계산 방법 참고). 결과는 1분 동안 캐시한다 |

**PITR 구간 계산.** 보존 주기(retention)와 같은 버킷 목록을 쓴다.

- **시작**: 일관된(`consistent`) 전체 백업의 `started_at`이다. 백업마다 구간이 하나씩 시작된다.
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
| 세션 탈취 | `HttpOnly`·`Secure` 쿠키, 짧은 유휴 만료, 비밀번호 변경 시 모든 세션 끊기 |
| 무차별 대입 | 계정 잠금(5회·15분), IP별 속도 제한, argon2id |
| 정보 노출 | 비밀 조회 API를 열지 않는다. 설정 diff는 agent가 가린 값만 받는다. 오류 응답에 내부 경로나 SQL을 넣지 않는다 |
| 로그 | 요청 로그에 쿠키, 비밀번호, TOTP 코드를 남기지 않는다 |

기타 헤더: `Strict-Transport-Security`, `Referrer-Policy: no-referrer`, `X-Content-Type-Options: nosniff`, `Cache-Control: no-store`(정적 자원 제외).

## 10. 화면 갱신

- WebSocket이나 SSE는 쓰지 않고 **polling**만 한다. 프록시나 LB를 거쳐도 문제가 없고 구현이 단순하다.

  | 대상 | 주기 |
  |---|---|
  | 실행 중인 Job 상세 | 2초 |
  | Job 목록, 서버 목록 | 10초 |
  | 그 밖의 화면 | 수동 새로고침 |
- 탭이 보이지 않으면(`document.hidden`) polling을 멈춘다.
- polling 요청은 유휴 만료 시간을 늘리지 않는다(4.5). 그래서 화면을 켜 두고 자리를 비우면 30분 뒤에 로그아웃된다.

## 11. 테스트

| 종류 | 내용 |
|---|---|
| 단위 | TOTP(RFC 6238 시험 벡터, ±1스텝, 재사용 거부), argon2id 해시·검증, 잠금 횟수와 시간, 세션 유휴·최대 만료, CSRF·Origin 거부, allowlist 밖 경로는 404 |
| 권한 | 역할(viewer·operator·admin) × env × Job 타입 조합을 표로 만들어, 웹 경로와 unix socket 경로가 **같은 결과**를 내는지 비교한다 |
| e2e | `test/e2e`에서 controller(memory store) + 가짜 agent를 띄워 시험한다. 흐름: 로그인 → OTP 등록 → Job 생성(`confirm` 포함) → 진행 polling → 감사 로그에 `via=web`이 남는지 확인 |
| 스크린샷 | DESIGN 3.3의 방식(chromedp, `go test ./test/e2e/ -run Screenshots`)이다. 이 문서 6장의 화면을 역할별로 찍고, 주요 상태도 찍는다: Job 실행 중·실패, 백업 없음, 오프라인 agent, 확인 창. 결과는 `test/e2e/out/screenshots/index.html` 갤러리로 본다. 픽셀 비교는 하지 않는다 |
| 폐쇄망 | 스크린샷 테스트에서 브라우저 네트워크 요청을 기록해, controller 밖으로 나간 요청이 하나라도 있으면 실패시킨다 |

## 12. 작업 순서 (M7, 4주)

| 주 | 작업 |
|---|---|
| 1주 | `requireOperator` 분리(3.3), `web_users`·`web_sessions` 마이그레이션, argon2id·TOTP·세션, `dbactl web user`, 로그인·OTP 등록·비밀번호 변경 화면, web 리스너·TLS·보안 헤더 |
| 2주 | 공통 레이아웃과 `app.js`, 서버·Job(polling)·백업·설정 이력 화면, `GET /v1/jobs/{id}?after`, `GET /v1/pitr` |
| 3주 | 서버 화면의 필터·검색식·묶기·저장된 보기·여러 대 선택(예약 생성), CSV, 테마 두 가지, agent 인벤토리에 저장소 최신 EVR 추가 |
| 4주 | 새 Job·확인 창, 정책·예약 화면, `GET /v1/audit`·감사 로그 화면, 권한 표 테스트, e2e, 스크린샷 갤러리(테마별), `docs/operations.md`(계정 관리·인증서)와 DESIGN 갱신 |

## 13. 개발 전에 정할 것

| # | 항목 | 제안 |
|---|---|---|
| W1 | web 포트와 접근 대역 | `:8444`(8443은 agent용). 사무실·VPN 대역만 보안 그룹으로 허용 |
| W2 | TLS 인증서 | 사내 CA 인증서가 있으면 그것을 쓴다. 없으면 내부 CA로 발급하고, 운영자 PC에 CA를 배포한다 |
| W3 | 한 사용자의 동시 세션 | 제한하지 않는다(브라우저 여러 개 허용). 대신 `dbactl web user list`에 세션 수를 보여 준다 |
| W4 | 웹에서 역할·계정 관리 | 1차에서는 하지 않는다(dbactl만). 필요하면 2차에 admin 전용 화면 |
| W5 | 로그인 잠금 Slack 알림 | prod 역할을 가진 계정만 Warning으로 보낸다 |
