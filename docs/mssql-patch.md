# MSSQL 패치 적용 (CU·GDR) 설계

- 상태: v0.3 (2026-12-26). P0(rpmbuilder 저장소·가져오기 스크립트)~P4(controller·dbactl·웹) 구현(10장). P5 실제 적용은 허락받은 뒤
- 범위: [windows-mssql.md](windows-mssql.md) WQ1에서 "다음 판"으로 미룬 **이미 설치된 MSSQL 인스턴스의 패치 적용**. 엔진 새로 설치는 여전히 하지 않음
- 관련: [windows-mssql.md](windows-mssql.md) 3.3(자체 업데이트)·3.4(인벤토리)·4(WindowsProvider)·5.1(adopt)·5.2(DB백업), DESIGN 3.4(IAM)·6.2(WindowsProvider), [server-maintenance.md](server-maintenance.md)(유지보수 시간), rpmbuilder `publish-s3.sh windows`

## 1. 정한 것 (2026-12-26)

| 항목 | 정한 것 |
| --- | --- |
| 패치 종류 | **CU(누적 업데이트)와 GDR(보안 업데이트) 모두.** CU 경로의 보안 업데이트(CU+GDR)도 포함 |
| 재부팅 | **기본은 알림만**("재부팅 필요" 표시와 Slack). Job 옵션으로 **자동 재부팅**을 고를 수 있음 |
| 적용 전 DB백업 | **선택**(Job 옵션). 기본은 하지 않고, 최근 전체 DB백업이 오래됐으면 경고 |
| 대상 서버 | **AWS EC2만.** 사내 서버는 대상에서 뺌(2026-12-26) |
| 이중화 | Always On 가용성 그룹·장애 조치 클러스터(FCI) **없음** → 서버마다 따로 적용, 노드 순서 제어 없음 |
| 버전 | SQL Server 2019·2022(windows-mssql.md 1장과 같음). 에디션 무관(Express 포함 같은 패키지) |

## 2. 배경: 패치 경로(브랜치)

SQL Server 빌드는 두 경로 중 하나에 있다.

| 경로 | 빌드 (2022 / 2019) | 받을 수 있는 패치 |
| --- | --- | --- |
| **GDR 경로** (RTM + 보안 패치만) | `16.0.1xxx` / `15.0.2xxx` | 더 높은 GDR, 또는 CU(→ CU 경로로 바뀜) |
| **CU 경로** | `16.0.4xxx` / `15.0.4xxx` | 더 높은 CU, CU+GDR(그 CU 경로의 보안 패치) |

- **CU를 한 번 적용하면 GDR 경로로 돌아갈 수 없다.** 그래서 GDR 경로 서버에 CU를 고르면 경로가 바뀐다는 확인을 따로 받는다(5.1 `allow_branch_change`).
- 경로는 인벤토리의 `ProductVersion` 세 번째 자리로 판정한다(4000 이상이면 CU 경로). `ProductUpdateLevel`(`RTM`·`CU19`)과 `ProductUpdateReference`(KB 번호)도 함께 보고한다.
- 어떤 패치가 어떤 빌드에 적용되는지는 KB 문서에 있다. 사람이 rpmbuilder에 올릴 때 적고(3.2), agent는 그 범위를 확인한다. 최종 판정은 설치 프로그램이 한다(맞지 않으면 설치 프로그램이 거부하고 Job은 실패).

## 3. 패치 파일 배포 (rpmbuilder)

### 3.1 저장소

| 저장소 ID | 내용 |
| --- | --- |
| `windows/mssql2019-patch/` | SQL Server 2019 CU·GDR·CU+GDR 설치 파일(`SQLServer2019-KB…-x64.exe`) |
| `windows/mssql2022-patch/` | SQL Server 2022 같은 것 |

- 다른 Windows 저장소처럼 `SHA256SUMS`와 `LATEST`를 둔다(`publish-s3.sh windows`를 그대로 씀). `LATEST`는 공개일(`released`)이 가장 늦은 패치의 KB 번호.
- 여기에 **`PATCHES.tsv`**를 더한다. agent·controller는 이 파일로 패치 목록을 만든다.
- 파일 하나가 수백 MB~1GB다. rpmbuilder 보관 정책(`prune`)은 `windows/`를 다루지 않으므로 이 저장소는 **종류(CU·GDR·CU+GDR)마다 최근 3개**만 남기는 규칙을 따로 둔다(rpmbuilder 쪽 작업, 수동 삭제부터).

### 3.2 `PATCHES.tsv`

```
# file	kb	kind	build	level	applies_from	applies_to	released
SQLServer2022-KB5xxxxxx-x64.exe	KB5xxxxxx	CU	16.0.4175.1	CU19	16.0.1000.6	16.0.4174.9	2026-05-15
SQLServer2022-KB5yyyyyy-x64.exe	KB5yyyyyy	GDR	16.0.1140.6	GDR	16.0.1000.6	16.0.1139.9	2026-07-08
SQLServer2022-KB5zzzzzz-x64.exe	KB5zzzzzz	CU-GDR	16.0.4185.3	CU19+GDR	16.0.4175.1	16.0.4185.2	2026-07-08
```

| 열 | 뜻 |
| --- | --- |
| `kind` | `CU`, `GDR`(GDR 경로 보안 패치), `CU-GDR`(CU 경로 보안 패치) |
| `build` | 적용 뒤 `ProductVersion` (Postcheck 비교값) |
| `level` | 화면 표시 (`CU19`, `GDR`, `CU19+GDR`) |
| `applies_from`·`applies_to` | 이 패치를 적용할 수 있는 지금 빌드 범위(KB 문서 기준, 끝 포함) |
| `released` | Microsoft 공개일 |

### 3.3 가져오기 스크립트 (Windows PC)

rpmbuilder `packages/mssql/windows/fetch-mssql-patch.ps1` (구현, 2026-12-26):

```
.\packages\mssql\windows\fetch-mssql-patch.ps1 -Major 2022 -Kb KB5xxxxxx -Kind CU -Url <Microsoft 다운로드 주소> `
    -Build 16.0.4175.1 -Level CU19 -AppliesFrom 16.0.1000.6 -AppliesTo 16.0.4174.9 -Released 2026-05-15
```

1. 인자 확인: KB 형식, 빌드가 메이저(2019 = 15.0, 2022 = 16.0)와 맞음, `-Kind`와 빌드의 경로가 맞음(GDR은 세 번째 자리 4000 미만), `applies_from ≤ applies_to < build`, 주소가 Microsoft(`microsoft.com`·`windowsupdate.com`)
2. 내려받고(또는 `-File`) **Authenticode 서명**이 유효하고 `O=Microsoft Corporation`인지 확인
3. 파일 버전이 `-Build`와 같은지 확인. SQL Server 실행 파일의 버전 정보는 `2022.0160.1230.04` 형식이라 `16.0.1230.4`로 바꿔 비교(제품 버전 `16.0.1230.4`도 봄)
4. `SQLServer<메이저>-<KB>-x64.exe`로 저장(같은 이름의 다른 파일은 덮어쓰지 않음), `PATCHES.tsv`(같은 KB는 바꿔 씀)·`SHA256SUMS`·`LATEST`(공개일이 가장 늦은 KB) 갱신
5. 빌드 서버에서 `publish-s3.sh windows mssql2022-patch`: `PATCHES.tsv`의 파일이 모두 `SHA256SUMS`에 있어야 올림. 순서 파일 → `PATCHES.tsv` → `SHA256SUMS` → `LATEST`
- 다운로드 주소는 패치마다 달라 자동으로 찾지 않는다. 사람이 KB 문서에서 주소·빌드·적용 범위를 옮긴다.
- 시험: 이 PC의 SQL Server 2022 Express `sqlservr.exe`(Microsoft 서명, 16.0.1230.4)를 `-File`로 넣어 정상·실패 24가지(Windows PowerShell 5.1, PowerShell 7), 가짜 aws로 올리기·목록 불일치 거부

## 4. agent

### 4.1 인벤토리에 더하는 것

- MSSQL 인스턴스: `ProductVersion`, `ProductUpdateLevel`, `ProductUpdateReference`, 경로(GDR·CU)
- **재부팅 대기**: 레지스트리 `Component Based Servicing\RebootPending`, `WindowsUpdate\Auto Update\RebootRequired`, `Session Manager\PendingFileRenameOperations` 중 하나라도 있으면 `reboot_pending=true`(원인 함께)
- controller가 `PATCHES.tsv`와 비교해 서버마다 "적용 가능한 최신 패치"(같은 경로 우선, 보안 패치 표시)를 계산한다(5.3)

### 4.2 패치 파일 받기

- 지금 WindowsProvider처럼 저장소 주소(`repo_base_url`, VPC endpoint)에서 직접 받는다.
- 받은 곳: `C:\ProgramData\dba-agent\patch\<KB>\`(SYSTEM·Administrators만). 확인: **SHA256(`SHA256SUMS`) + Authenticode(Microsoft)**. 둘 중 하나라도 맞지 않으면 실패.
- 적용이 끝나면(성공·실패 모두) 파일을 지운다. 디스크가 모자라면 시작 전에 막는다(4.3).

### 4.3 `mssql_patch` Job

| 단계 | 하는 일 |
| --- | --- |
| PRECHECK | adopt된 인스턴스, 패치 메이저 = 인스턴스 메이저, 지금 빌드가 `applies_from`~`applies_to` 안, 목표 빌드 > 지금 빌드, 경로가 바뀌면 `allow_branch_change` 필요, 재부팅 대기 없음(있으면 막음: "먼저 재부팅"), 실행 중인 DB백업·DB복구 없음(인스턴스 잠금), 다른 설치 프로그램 실행 중 아님(`Global\_MSIExecute`), 디스크 여유(시스템 드라이브와 받는 드라이브: 파일 크기 × 3 + 2GB), DB 목록과 상태 기록(Postcheck 비교용) |
| BACKUP (선택) | `backup_before`: `none`(기본) · `system`(master·msdb·model) · `all`(모든 DB). 기존 수동 DB백업과 같은 `COPY_ONLY` 전체 백업, 서버의 백업정책 저장 위치. `none`이면 마지막 전체 DB백업이 24시간보다 오래됐을 때 Job 결과와 확인 화면에 경고 |
| DOWNLOAD | 4.2 |
| APPLY | `<exe> /quiet /IAcceptSQLServerLicenseTerms /Action=Patch /InstanceName=<인스턴스>`. 설치 프로그램이 SQL 서비스를 멈추고 다시 띄운다. 제한 시간 2시간. 종료 코드 0 = 성공, 3010 = 성공(재부팅 필요), 그 밖 = 실패. 설치 로그 `Setup Bootstrap\Log\Summary.txt`의 결과를 Job 결과에 붙임 |
| POSTCHECK | 서비스(`MSSQLSERVER`·`MSSQL$<이름>`, SQL Agent는 전에 돌던 경우만) 실행 중, 접속 성공(업그레이드 스크립트가 도는 동안 오류 18401로 거부되므로 30분까지 다시 시도), `ProductVersion` = `build`, DB 상태가 PRECHECK와 같음(ONLINE이던 DB가 모두 ONLINE) |
| REBOOT | 3010이거나 Postcheck 뒤 재부팅 대기가 생기면: `reboot=notify`(기본)는 Job을 **성공 + 재부팅 필요**로 끝내고 서버에 배지·Slack 알림. `reboot=auto`는 `shutdown /r /t 60 /c "dba-agent mssql_patch <KB>"` → 다시 뜬 agent가 Job을 이어 POSTCHECK를 한 번 더 하고 끝냄(자체 업데이트 3.3처럼 Job 상태를 디스크에 둠). 30분 안에 heartbeat가 없으면 Job 실패 + 알림 |

- 실패하면 자동으로 되돌리지 않는다(6장). 실패 단계, 종료 코드, Summary.txt 요약, 서비스 상태를 남기고 알림.
- 같은 서버에 `mssql_patch`는 한 번에 하나. 유지보수 시간 예약(`at=maintenance`)과 즉시 실행을 다른 Job과 같이 쓴다.

## 5. controller·dbactl·웹

### 5.1 Job 인자

| 인자 | 값 | 기본 |
| --- | --- | --- |
| `kb` | `KB5xxxxxx` | (필수) |
| `backup_before` | `none` · `system` · `all` | `none` |
| `reboot` | `notify` · `auto` | `notify` |
| `allow_branch_change` | GDR 경로 → CU | `false` |
| `at` | `now` · `maintenance` | 서버 수정 화면과 같음 |

### 5.2 권한

- `mssql_patch`: dev·stg는 operator, **prod는 admin**. `reboot=auto`와 `allow_branch_change`는 모든 env에서 admin.
- 감사 로그 `mssql.patch`(KB, 옵션, 결과). 재부팅 실행도 감사에 남김.

### 5.3 화면

- 서버 목록·상세: MSSQL 줄에 `16.0.4175.1 (2022 CU19)`와 **적용 가능한 패치**(예: "CU19+GDR 보안"), 재부팅 대기 배지. **구현: 서버 상세의 "SQL Server 패치" 카드**(빌드·경로·수준·KB, 재부팅 필요와 원인, 맞는 패치 전부, 보안 패치 강조·경로 변경 표시). 서버 목록에는 열을 더하지 않고 패키지 화면의 표(아래)로 대신함
- 서버 수정: Windows 서버의 엔진 줄에 "패치 적용"(windows-mssql.md 8장의 "설치·업데이트는 이 화면에서 안 함"을 바꿈). 고르면 위 옵션과 단계(확인 화면에 경로 변경·백업 경고). **구현은 서버 수정 대신 서버 상세 카드의 폼**: 패치·DB백업·재부팅·시작·경로 변경 허용을 고르고 `점검`(controller 점검 목록) → `적용`(prod는 호스트 이름 확인) → Job 화면. 서버 수정 화면은 패키지 변경(change) 흐름이라 섞지 않음
- 패키지 화면: `mssql` 열에 서버별 빌드와 최신 CU·GDR. **구현: 패키지 목록 아래 "SQL Server 패치" 표**(서버·env·빌드·경로·수준·추천 패치·맞는 패치 수·재부팅 필요)
- 여러 대 적용: 기존 여러 대 배포(차례로, 실패하면 멈춤)를 그대로 씀. **구현은 dbactl**: `dbactl mssql patch <host>...`가 모두 점검한 뒤 한 대씩 끝까지 기다리고, 실패하면 나머지를 시작하지 않음. 롤아웃(`/v1/rollouts`)에는 넣지 않음(패키지 change가 아니라서)

### 5.4 dbactl

```
dbactl mssql patches [<host>]                       # 서버마다 빌드·경로·수준·추천 패치·재부팅 대기. host를 주면 맞는 패치 전부
dbactl mssql patch <host>... --kb KB5xxxxxx [--backup none|system|all] [--reboot notify|auto]
                   [--allow-branch-change] [--at now|maintenance] [--confirm <host>,...] [--plan] [--wait]
```

- 구현(2026-12-26): `patches`는 `--major` 대신 인벤토리(서버마다 agent가 계산한 맞는 패치)를 보여 준다. 저장소 목록 자체는 서버 쪽 패치 목록에서 본다.
- `patch`는 `POST /v1/mssql/patches?dry_run=1`의 점검을 먼저 받아, 오류가 있으면 점검 목록을 보이고 멈춘다. `--plan`은 점검만, `--wait`는 Job이 끝날 때까지 기다려 `빌드 → 빌드`와 재부팅 필요 여부를 보인다.
- `POST /v1/jobs`로 `mssql_patch`를 직접 만들 수 없다(점검을 건너뛰므로 400).

## 6. 되돌리기

- **자동으로 하지 않는다.** CU·GDR 제거는 제어판 "설치된 업데이트"에서 사람이 한다(운영자 매뉴얼에 절차). 제거해도 이미 올라간 DB 내부 업그레이드는 그대로라, 문제가 크면 DB백업에서 복구한다.
- 그래서 prod는 `backup_before=system` 이상을 권장한다(기본값은 정한 대로 `none`).
- EC2는 EBS 스냅샷이 가장 빠른 되돌리기다. controller 역할에 `ec2:CreateSnapshot`이 필요해 이 판에서는 하지 않는다(PQ2).

## 7. 시험

| 단계 | 시험 |
| --- | --- |
| 단위 | 경로 판정, `PATCHES.tsv` 읽기·적용 범위, 재부팅 대기 레지스트리(가짜), 종료 코드·Summary.txt 해석, 18401 재시도, Job 재개(재부팅 뒤) |
| 가짜 설치 프로그램 | 종료 코드(0·3010·실패)와 Summary.txt를 흉내 내는 시험용 exe로 Job 전 단계(이 PC, 관리자) |
| 실제 적용 | 이 PC의 SQL Server 2022 Express(16.0.1230.4, GDR 경로)에 GDR 하나 → CU 하나(경로 변경). **사용자 PC의 SQL Server를 바꾸므로 따로 허락을 받고**, 아니면 시험용 Windows Server EC2(PQ3) |

## 8. 단계

| 단계 | 내용 | 통과 조건 |
| --- | --- | --- |
| P0 | rpmbuilder `windows/mssql20xx-patch/`, `fetch-mssql-patch.ps1`, `PATCHES.tsv` | **구현**(2026-12-26, 3.3). 실제 KB 파일로 받기·올리기는 빌드 서버 구성 뒤 |
| P1 | 인벤토리(경로·패치 수준·재부팅 대기), 적용 가능 패치 계산 | **구현**(10.1) |
| P2 | 받기와 확인(SHA256·Authenticode) | **구현**(10.2) |
| P3 | `mssql_patch` Job(PRECHECK~REBOOT) | **구현**(10.3), 가짜 설치 프로그램으로 모든 결과 경로 |
| P4 | 웹·dbactl·권한·감사·알림, 문서(운영자 매뉴얼에 되돌리기 절차) | **구현**(10.4). 화면 적용은 서버 상세 카드, 여러 대는 dbactl(5.3). 스크린샷은 실습에 Windows 서버가 없어 화면 시험으로 대신 |
| P5 | 실제 적용 | 7장 실제 적용. **보류**(2026-12-28 결정: 이번 목표는 P1~P4까지. 이 PC는 허락받을 때만, 아니면 시험용 EC2) |

## 9. 정한 것 (2026-12-26, 추천대로)

| 번호 | 질문 | 정한 것 |
| --- | --- | --- |
| PQ1 | GDR 경로 서버에 CU 적용(경로 변경) 허용 | 허용하되 `allow_branch_change` + admin |
| PQ2 | EC2 적용 전 EBS 스냅샷 | 다음 판(controller 역할에 `ec2:CreateSnapshot`·`ec2:DescribeVolumes` 필요) |
| PQ3 | 실제 적용 시험 | 시험용 Windows Server EC2(SQL Server 2022 Developer) 권장. 이 PC는 허락받을 때만 |
| PQ4 | 패치 파일 보관 | 종류마다 최근 3개(3.1) |

## 10. 구현 기록 (2026-12-26)

### 10.1 P1 인벤토리

- `internal/api/mssqlpatch.go`: `PATCHES.tsv` 읽기(8열, 형식이 틀린 줄이 하나라도 있으면 전체 거부), 빌드 비교, 경로 판정(세 번째 자리 4000 이상 = CU), 맞는 패치(새것부터), 추천(같은 경로 우선).
- agent는 인벤토리 때 `ProductVersion`·`ProductUpdateLevel`·`ProductUpdateReference`와 경로, 저장소의 맞는 패치(`patches`, 6시간 캐시, 실패하면 30분 뒤 다시)를 보고한다. 저장소에 목록이 없으면(404) 빈 목록. controller는 따로 계산하지 않고 이 값을 쓴다(4.1과 다름: agent가 저장소를 이미 읽으므로).
- 재부팅 대기: 레지스트리 세 곳(4.1)을 `reboot_pending`·`reboot_reasons`로.
- 이 PC: SQLEXPRESS `16.0.1230.4`, GDR 경로, 재부팅 대기(`PendingFileRenameOperations`)로 보고됨.

### 10.2 P2 받기

- `internal/agent/mssqlpatch/fetch.go`: `C:\ProgramData\dba-agent\patch\<KB>\`에 받아 SHA256(`SHA256SUMS`) → Authenticode(PowerShell `Get-AuthenticodeSignature`, 파일 경로는 환경 변수로 넘김, 서명자 `O=Microsoft Corporation`) 순으로 확인. 하나라도 틀리면 파일을 지우고 실패.
- 시험: 이 PC의 실제 `sqlservr.exe` 통과, 한 바이트 바꾼 사본은 `HashMismatch`, 서명 없는 파일은 거부.

### 10.3 P3 `mssql_patch` Job

- `internal/agent/engine/mssql/patch.go`: 4.3 표대로. PRECHECK는 인스턴스·적용 범위·경로 변경·재부팅 대기·다른 설치 프로그램(`Global\_MSIExecute`)·디스크(파일 × 3 + 2GB)·DB 상태를 본다. `backup_before`는 controller가 앞에 `backup` Job(`databases` 지정, COPY_ONLY)을 둔다.
- APPLY는 2시간 제한, 종료 코드 0·3010 성공. `Summary.txt`(`%ProgramFiles%\Microsoft SQL Server\<메이저×10>\Setup Bootstrap\Log\`)의 결과 줄을 Job 결과에 붙인다.
- POSTCHECK: 서비스 실행, 접속(18401은 30분까지 다시 시도), 빌드 = 목표, ONLINE이던 DB가 모두 ONLINE. 하나라도 다르면 Job 실패(패치는 이미 올라간 상태, 6장).
- `reboot=auto`: 상태를 디스크에 두고 `shutdown /r /t 60` → agent가 다시 뜨면 Job을 이어(Resume) POSTCHECK를 다시 한다.
- 시험: 가짜 설치 프로그램(종료 코드·Summary.txt·인자 기록)으로 성공(18401 세 번 뒤 접속)·3010 알림·3010 자동 재부팅과 재개·설치 실패·빌드 불일치·DB RECOVERY_PENDING·접속 끝내 실패, 실제 프로세스로 0·3010·1603.

### 10.4 P4 controller·dbactl·웹

- `POST /v1/mssql/patches`(`?dry_run=1`은 점검만): 인벤토리로 KB·적용 범위·경로 변경(`allow_branch_change` 없으면 오류, 있으면 경고)·재부팅 대기·DB백업(없으면 마지막 성공 DB백업이 24시간보다 오래됐을 때 경고)·권한을 점검하고, `backup` → `mssql_patch`를 차례로 만든다(앞 Job이 성공해야 시작). `at=maintenance`는 서버의 유지관리 시간.
- 권한(5.2): dev·stg operator, prod admin + 호스트 이름 확인(`confirm`), `reboot=auto`·`allow_branch_change`는 admin.
- 감사: `mssql.patch`(요청), `mssql.patch.done`(결과). 알림: 재부팅 필요는 Warning, 자동 재부팅 뒤 성공은 Info, 실패는 기존 Job 실패 알림. 진행 중인 `mssql_patch`의 서버가 30분 넘게 연락이 없으면 Job을 실패로 바꾸고 Critical.
- dbactl 5.4(여러 대는 차례로), 웹 서버 상세 카드와 적용 폼·패키지 화면 표 5.3. 웹 API 허용 목록에 `POST /v1/mssql/patches`.
- 시험: `TestMSSQLPatch`(점검·권한·Job 체인·끝 처리·감시), `TestMSSQLPatchWeb`(서버 상세 카드·폼, `/api` 경유 점검·생성, 패키지 화면 표), `TestMSSQLPatchSeveral`(dbactl 여러 대: 모두 점검 뒤 차례로, 점검 실패면 아무것도 안 함, 앞 서버 실패면 뒤 서버 안 함).
