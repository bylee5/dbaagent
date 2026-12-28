# MSSQL 엔진 설치 설계

- 상태: v0.3 (2026-12-28). I1~I5 구현·시험(8장). I5는 개발 PC에서 SQL Server 2019 Developer 실제 설치
- 범위: [windows-mssql.md](windows-mssql.md) WQ1에서 맡지 않던 **SQL Server 2019·2022 새로 설치**. 이미 설치된 인스턴스의 관리·패치([mssql-patch.md](mssql-patch.md))는 그대로
- 관련: rpmbuilder `packages/mssql/windows/fetch-mssql-media.ps1`·`install-mssql.ps1`(fef9b46, 2026-12-28), windows-mssql.md 5.1(adopt), mssql-patch.md 3(패치 저장소)

## 1. 정한 것 (2026-12-28)

| 항목 | 정한 것 |
| --- | --- |
| 설치 방식 | **agent의 Go 구현(Job `mssql_install`).** rpmbuilder `install-mssql.ps1`과 같은 사내 표준(3장)을 쓴다. 스크립트는 사람이 수동으로 설치할 때 그대로 쓴다 |
| sa | 설치 때 agent가 무작위로 만들어 메모리에서만 쓴다. `dba_agent`를 만든 뒤 **sa를 끈다**(`ALTER LOGIN sa DISABLE`). 어디에도 남기지 않는다. Windows 관리자(`BUILTIN\Administrators`)는 sysadmin이라 서버에서 직접 관리할 길은 남는다 |
| adopt | 필요 없음. 설치 Job이 `dba_agent`를 만들고 escrow·계정 파일까지 한다(adopt와 같은 순서) |
| 에디션 | Standard·Developer. **env 제한 없음**(Developer는 개발·시험 전용 라이선스라는 경고만) |
| 인스턴스 | 서버마다 하나(windows-mssql.md WQ11). 이미 있으면 설치하지 않는다 |
| 패치 | 설치하면서 함께 적용(slipstream, `UpdateSource`). 기본 CU 경로의 최신, `gdr`이면 GDR 경로, `none`이면 미디어 빌드 |
| 재부팅 | 설치 프로그램이 3010이면 Job은 성공 + 재부팅 필요(패치의 `reboot=notify`와 같음). 자동 재부팅은 하지 않음 |

## 2. 설치 미디어 저장소 (rpmbuilder, 구현됨)

| 저장소 | 내용 |
| --- | --- |
| `windows/mssql2019/`, `windows/mssql2022/` | `mssql-<메이저>-<빌드>-<에디션>-x64.iso`(에디션 `standard`·`developer`), `SHA256SUMS`, `LATEST`(가장 높은 빌드) |
| `windows/mssql2019-patch/`, `windows/mssql2022-patch/` | 패치(mssql-patch.md 3) |

- Standard ISO는 볼륨 라이선스 미디어라 제품 키가 들어 있다. 비공개 저장소에만 둔다. agent는 키를 읽지도 남기지도 않는다.
- agent 확인: SHA256(`SHA256SUMS`) → 마운트한 `setup.exe`의 Authenticode(Microsoft) → `setup.exe` 버전 = 파일 이름의 빌드.

## 3. 사내 표준 (install-mssql.ps1과 같음)

| 항목 | 값 |
| --- | --- |
| 기능 | `SQLENGINE`만 |
| 데이터 | `<root>\Data`, 로그 `<root>\Log`, tempdb `<root>\TempDB`, 백업 `<root>\Backup`, 시스템 DB `<root>\MSSQL<nn>.<인스턴스>` (`root` 기본 `D:\MSSQL`) |
| 인증 | 혼합 모드, sysadmin = `BUILTIN\Administrators` |
| 서비스 | 가상 계정(`NT Service\MSSQLSERVER` 등), 엔진·에이전트 자동 시작, 즉시 파일 초기화, SQL Browser 끔 |
| 네트워크 | TCP 켬(고정 포트, 기본 1433), 명명된 파이프 끔. (`firewall`이면 방화벽 인바운드 규칙) |
| 메모리 | 최대 = 전체 − max(4GB, 10%), 최소 2GB. 지정하면 그 값 |
| tempdb | 파일 수 = min(8, 논리 CPU), 각 512MB |
| 정렬 | `Korean_Wansung_CI_AS` |
| 설치 뒤 | `sp_configure`: 백업 압축·체크섬 기본, 병렬 처리 기준 50, 임시 계획 최적화, 원격 DAC |

## 4. `mssql_install` Job

### 4.1 인자

| 인자 | 값 | 기본 |
| --- | --- | --- |
| `major` | `2019`·`2022` | `2022` |
| `build` | 미디어 빌드 | 저장소 `LATEST` |
| `edition` | `standard`·`developer` | (필수) |
| `instance` | `MSSQLSERVER` 또는 이름(영문자로 시작, 16자까지) | `MSSQLSERVER` |
| `root` | 데이터 폴더 | `D:\MSSQL` |
| `port` | TCP | 1433 |
| `collation` | | `Korean_Wansung_CI_AS` |
| `max_memory_mb` | | 3장 |
| `patch` | `cu`·`gdr`·`none` | `cu` |
| `patch_kb` | 특정 패치 | 경로의 최신 |
| `firewall` | 방화벽 규칙 | `false` |

### 4.2 단계

| 단계 | 하는 일 |
| --- | --- |
| PRECHECK | Windows, 인스턴스 없음, 재부팅 대기 없음, 다른 설치 프로그램 없음, `root` 드라이브가 있고 여유가 ISO·패치 × 2 + 20GB, 저장소에 미디어(와 패치)가 있음 |
| DOWNLOAD | ISO와 패치를 `<root>\install\<job>`에 받아 SHA256·서명 확인 |
| SETUP | ISO 마운트 → `setup.exe` 서명·빌드 확인 → 구성 파일(UTF-16, sa 비밀번호 포함)을 agent 상태 폴더(SYSTEM·Administrators만)에 써서 `setup.exe /ConfigurationFile=…` → 구성 파일 지움. 제한 시간 2시간. 종료 코드 0·3010 성공. `Summary.txt` 결과를 Job 결과에 |
| CONFIGURE | TCP 고정 포트(레지스트리 `IPAll`) → 서비스 다시 시작 → sa로 접속 → `sp_configure` → `dba_agent`(escrow 먼저, sysadmin, 계정 파일) → `dba_agent`로 접속 확인 → sa 끔 → (방화벽) |
| POSTCHECK | `dba_agent`로 접속, 에디션 = 고른 것, 버전 = 패치 빌드(또는 미디어 빌드), 혼합 인증, sa 꺼짐 |

- 실패하면 되돌리지 않는다. 설치가 중간에 실패한 인스턴스는 사람이 `setup.exe /Action=Uninstall`이나 제어판으로 지운다(운영자 매뉴얼).
- sa 비밀번호는 CONFIGURE에서 sa를 끄기 전에 Job이 실패하면 사라진다. 그때는 서버에서 Windows 관리자로 접속해(sysadmin) 고치거나 `mssql_adopt`를 한다.
- ISO·패치·구성 파일은 성공·실패 모두 지운다.

## 5. controller·dbactl·웹

- `POST /v1/mssql/installs`(`?dry_run=1`은 점검만): Windows 서버, 인벤토리에 SQL Server 없음, 인자 형식, 권한을 점검하고 `mssql_install`을 만든다. `POST /v1/jobs`로는 만들 수 없다.
- 권한: dev·stg operator, prod admin + 호스트 이름 확인. 감사 `mssql.install`. 끝나면 Info 알림(재부팅이 필요하면 Warning).
- dbactl: `dbactl mssql install <host> --edition standard|developer [--major 2022] [--build] [--instance] [--root] [--port] [--patch cu|gdr|none] [--kb] [--firewall] [--confirm] [--plan] [--wait]`
- 웹: Windows 서버이고 SQL Server가 없으면 서버 상세에 "SQL Server 설치" 카드(점검 → 설치).

## 6. 시험

| 단계 | 시험 |
| --- | --- |
| 단위 | 미디어 이름·LATEST·SHA256SUMS, 구성 파일 내용(UTF-16, 표준 값, sa 비밀번호는 Job 결과·로그에 없음), 가짜 `setup.exe`(0·3010·실패)와 가짜 마운트·서명으로 Job 전 단계 |
| 실습 | CONFIGURE의 SQL 부분(`sp_configure`·`dba_agent`·sa 끄기)을 MSSQL 컨테이너에서(끝나면 sa를 다시 켬) |
| 실제 설치 | `TestRealInstall`(`DBA_TEST_MSSQL_INSTALL`, 관리자 셸, SQL Server가 없는 PC). 개발 PC의 SQLEXPRESS를 지우고 2019 Developer로 통과(8장). 2022 Standard는 미디어가 저장소에 올라가면 같은 시험으로 |

## 7. 단계

| 단계 | 내용 |
| --- | --- |
| I1 | API 타입, 미디어 저장소(LATEST·SHA256SUMS·받기), ISO 마운트·`setup.exe` 확인 |
| I2 | `mssql_install` Job |
| I3 | controller `POST /v1/mssql/installs`, 권한·감사·알림 |
| I4 | dbactl·웹·문서(운영자 매뉴얼, windows-mssql.md WQ1, DESIGN) |
| I5 | 실제 설치(개발 PC, 2019 Developer + KB5136060) |

## 8. 구현 기록 (2026-12-28)

| 단계 | 커밋 | 내용 |
| --- | --- | --- |
| I1 | 3da250e | `internal/api/mssqlinstall.go`(인자 기본값·검사, 미디어 이름, 함께 적용할 패치 고르기), `internal/agent/mssqlpatch/media.go`(LATEST·SHA256SUMS·ISO 받기), `iso.go`(PowerShell `Mount-DiskImage`, 파일 버전. 경로는 환경 변수로) |
| I2 | ca47307 | `internal/agent/engine/mssql/install.go`(`mssql_install`), `install_windows.go`(레지스트리 TCP 고정 포트, 메모리 크기). adopt의 `dba_agent` 만들기를 `makeAgentLogin`으로 나눠 같이 씀 |
| I3 | 84dc946 | `internal/controller/server/mssql_install.go`: `POST /v1/mssql/installs`, 권한(dev·stg operator, prod admin + 확인), 감사 `mssql.install`·`mssql.install.done`, 끝 알림 |
| I4 | fae86ec | dbactl `mssql install`, 웹 서버 상세 "SQL Server 설치" 카드(점검 → 설치) |

- 구성 파일은 `<state>\install\<job>.ini`(UTF-16 BOM)에 sa 비밀번호와 함께 쓰고 setup이 끝나면 바로 지운다. 결과·로그·진행 메시지에는 sa 비밀번호가 없다(시험으로 확인).
- 설치 뒤 접속 순서: 레지스트리 `IPAll` 포트 → SQL Server Agent 멈춤 → 엔진 다시 시작 → Agent 시작 → `127.0.0.1,<port>`로 sa 접속(5분까지 다시 시도).
- 방화벽은 `netsh advfirewall firewall`(같은 이름의 규칙이 있으면 더하지 않음).
- controller 점검은 인벤토리 기준(Windows, SQL Server 없음, 재부팅 대기 없음)이고, 저장소의 미디어·패치·디스크는 agent PRECHECK가 본다.

시험:

| 시험 | 내용 |
| --- | --- |
| `TestMSSQLInstallParams`·`TestMSSQLMedia`·`TestInstallPatch` | 인자 기본값과 거부 15가지, ISO 이름, CU·GDR 경로 패치 고르기 |
| `TestMedia`·`TestSQLBuild` | LATEST, 없는 에디션·빌드, SHA256 불일치 시 파일 지움, 원격 http 거부 |
| `TestMountHere` | 이 PC의 `sqlservr.exe`를 `setup.exe`로 담은 ISO를 IMAPI2로 만들어 실제로 마운트 → 버전(처음 16.0.1230.4, I5 뒤 15.0.4520.7)·Microsoft 서명 확인 → 분리 |
| `TestInstallPrecheck`·`TestInstallRun` | 가짜 저장소·마운트·setup으로 설치됨·재부팅 대기·디스크·미디어 없음·KB 경로 불일치, CU 함께 적용(구성 파일 값 전부), 이름 붙은 인스턴스 GDR Developer 3010, 패치 없음, setup 1603, 미디어 빌드 불일치, 서명 실패, Evaluation, sa 켜짐 |
| `TestLabInstallConfigure` | 실습 SQL Server 컨테이너(16.0.4335.5 Developer)에서 CONFIGURE의 SQL 부분: `sp_configure` 다섯 값, `dba_agent` escrow·계정 파일, sa 접속 거부, 끝에 sa 다시 켬 |
| `TestMSSQLInstall`·`TestMSSQLInstallWeb`·`TestMSSQLInstallCmd` | controller 점검·거부 6가지·prod 확인·감사·알림, 웹 카드(Windows·미설치·operator만)와 `/api` 경유 점검·생성, dbactl 점검 → 생성 |

| `TestRealInstall` | **I5 실제 설치**(2026-12-28, 2a1a165). 개발 PC(Windows 11, 관리자 셸)의 SQLEXPRESS(2022 Express)를 지우고 재부팅한 뒤, rpmbuilder dist를 loopback http 저장소로 두고 `mssql_install` 전체(PRECHECK → DOWNLOAD → SETUP → CONFIGURE → POSTCHECK)를 기본값으로 실행: `mssql-2019-15.0.2000.5-developer-x64.iso`(1367MB) + KB5136060(CU32+GDR) → **15.0.4520.7 Developer**, `MSSQLSERVER`, TCP 1433, `D:\MSSQL`, Korean_Wansung_CI_AS, 혼합 인증, `sp_configure` 다섯 값, max server memory 28478MB(32GB PC), `dba_agent` 만들고 sa 꺼짐, SQL Server Agent 자동 시작, Browser 꺼짐. 18분 55초, 재부팅 필요 없음. ISO는 분리되고 받은 파일·구성 파일은 지워짐(`D:\MSSQL\install`에 빈 폴더만 남음). 설치한 인스턴스는 그대로 둠 |

설치 전 재부팅 대기(`PendingFileRenameOperations`)가 있으면 PRECHECK가 거부하므로, SQL Server를 지운 뒤에는 재부팅하고 시험한다. 이 PC의 SQL Server가 2019로 바뀐 뒤 `TestMountHere`는 15.0.4520.7로 통과한다.

남은 것: 2022 Standard 실제 설치. Standard ISO가 저장소에 올라가야 한다(rpmbuilder `fetch-mssql-media.ps1` → `publish-s3.sh windows mssql2022`).
