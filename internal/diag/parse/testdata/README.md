# 진단 수집 실측 샘플

[docs/diag.md](../../../../docs/diag.md) 2장의 실습(2026-12-22)에서 얻은 원본 출력이다. D1 파서의 골든 테스트 입력으로 쓴다. 파일을 고치지 말고, 새 샘플이 필요하면 파일을 더한다.

| 파일 | 서버 | 수집기 | 내용 |
|---|---|---|---|
| `mysql-9.7.4-ptstalk.tar.gz` | 실습 db1, MySQL 9.7.4 | RainGauge `scripts/pt-stalk-raingauge`(develop) | 10초, 트리거 `threads_running` |
| `mysql-26.10.0-ptstalk.tar.gz` | 실습 db2, MySQL 26.10.0 | 같음 | 10초, 트리거 `threads_running`. mutex 파일 없음(원본이 26.10에서 `SHOW MUTEX STATUS`를 실행해 실패) |
| `mongodb-9.0.8.tar.gz` | 실습 db3, MongoDB 9.0.8 | 실습용 mongosh 스크립트 | 10회 1초 간격. 이 설계의 MongoDB 형식(`TS` 줄 + relaxed Extended JSON 한 줄) |

## 만든 방법

- 부하: 실습용 스키마 `diag_lab`에 `SELECT SLEEP(45)` 세션 6개, 조인 반복 2개, 같은 행을 갱신하는 트랜잭션 둘(행 잠금 대기 1건). MongoDB는 30만 건 컬렉션에 정규식 COLLSCAN 반복 4개. 수집 뒤 `diag_lab`은 지웠다.
- MySQL 수집기 실행: `pt-stalk-raingauge --function=<트리거 파일> --interval=1 --iterations=1 --run-time=10 --sleep=1 --dest=<디렉터리> -- --defaults-file=<설정>`. 트리거 파일은 `Threads_running > 3`을 2회 연속.
- 실습에서만 바꾼 것 두 가지:
  - 컨테이너의 루트 파일시스템이 `overlay`라서 원본의 디스크 여유 검사가 계산하지 못한다. 그래서 `check_disk_space`가 바로 통과하게 했다.
  - 9.7.4·26.10.0 `mysql` 클라이언트는 `-e` 안의 `\G`를 거부한다. 그래서 `[mysql]` 그룹에만 `commands=ON`을 둔 설정 파일을 넘겼다.
- 묶음: `tar -czf <파일> -C <디렉터리> .`(원본 `raingauge_package_and_send.sh`와 같음).
- MongoDB 파일의 `TS` 줄 날짜는 서버 현지 시각(UTC)으로 맞췄다.

## 들어 있는 것

- 실습 서버 이름(`db-prod-01` 등)과 실습 데이터만 들어 있다. 비밀번호와 개인 키는 없다(`Rsa_public_key`는 공개 키다).
- 원본이 실패한 기록은 `*-output`에 남아 있다: `netstat`·`iostat`·`mpstat`·`hostname` 없음, `log_error` 판별 실패.

## 골든 결과

`golden/*.json`은 이 샘플을 파서에 넣은 결과다. 파서를 바꿔 결과가 달라지면 `go test ./internal/diag/parse/ -run Sample -update`로 다시 만들고 diff를 검토한다.
