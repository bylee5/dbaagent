# 지표 장기 보관 (Thanos)

- 판: v1.0 (2026-12-25, DESIGN v0.5.78). 설계와 설정 파일. 실습 S3에서 컨테이너로 실제 구동 시험을 했다(11장). 운영 설치용 패키지(rpmbuilder `thanos0`)는 아직 없다
- 관련: DESIGN 9장(메트릭)·11.2 9번, [deploy-monitoring.md](deploy-monitoring.md), `deploy/monitoring/thanos/`
- 2차 로드맵 9번.

## 1. 목표와 범위

- 지금은 Prometheus 로컬 TSDB 30일만 남는다. 용량 계획·연간 추세·장애 비교에는 1~3년이 필요하다.
- 범위: 모니터링 서버 한 대(클라우드마다 한 대, AWS와 알리바바 각각)의 Prometheus 지표를 클라우드의 객체 저장소(S3, OSS)에 오래 두고, Grafana가 같은 대시보드로 긴 기간을 본다.
- 범위 밖: 두 클라우드를 한 화면에서 함께 보기(전역 조회), 여러 Prometheus의 이중화(HA 쌍), 로그·진단(ClickHouse, [log-collection.md](log-collection.md)).

## 2. 결정

| 번호 | 결정 | 이유 |
| --- | --- | --- |
| MT1 | **Thanos**(sidecar 방식). Mimir는 쓰지 않는다 | 서버 한 대·시계열 수십만 개 규모다. Thanos sidecar는 Prometheus를 그대로 두고 2시간 블록을 올리기만 하므로 알림·규칙·http_sd가 바뀌지 않는다. Mimir는 `remote_write`로 받는 별도 클러스터(distributor·ingester·store-gateway·compactor, 링·복제 3)가 필요해 운영 대상이 늘고, 이 규모에서 얻는 것(다중 테넌트, 수평 확장)이 없다 |
| MT2 | 네 구성 요소(sidecar, store, query, compact)를 **모니터링 서버 한 대에** 둔다. 모든 포트는 127.0.0.1 | 새 서버·보안 그룹이 없다. 바깥에서 보는 것은 Grafana뿐이다 |
| MT3 | 저장소는 클라우드마다 버킷 하나: AWS S3(인스턴스 역할, 키 없음, SSE-S3), 알리바바 OSS(이 버킷만 쓰는 RAM 사용자 AccessKey) | DB백업 버킷과 나눠 보존·권한이 섞이지 않게. Thanos OSS 클라이언트는 ECS RAM 역할을 받지 않는다 |
| MT4 | 보존: 원본(raw) 90일, 5분 다운샘플 1년, 1시간 다운샘플 3년. Prometheus 로컬은 15일로 줄인다 | 최근 석 달은 원본 해상도로 장애를 본다. 1년 넘는 추세는 1시간이면 충분하다. 로컬은 알림·최근 조회용이고, 업로드가 막혀도 15일 안에 고치면 잃지 않는다 |
| MT5 | Grafana 데이터소스는 이름·uid(`dba-prometheus`)를 그대로 두고 주소만 Thanos Query로 바꾼다 | 대시보드(`dba-fleet`)를 고치지 않는다. Query는 최근 2시간을 sidecar로, 그 앞을 store로 읽어 한 결과로 준다 |
| MT6 | 알림 규칙은 계속 Prometheus가 평가한다(Thanos Ruler 없음) | 알림은 최근 데이터만 본다. 저장소가 끊겨도 알림은 그대로다 |
| MT7 | 패키지는 rpmbuilder `thanos0`(`/usr/local/bin/thanos`, `thanos@.service`)으로 만든다. 이 저장소는 설정 파일·단위 파일·알림 규칙을 둔다 | 다른 모니터링 패키지와 같은 경로(폐쇄망 설치, 서명 검증) |

## 3. 구성

```
Prometheus(9090) ── TSDB /data/prometheus ──> thanos sidecar(10901 gRPC, 10902 HTTP) ──> 버킷(S3·OSS)
                                                     │                                    │
Grafana(3000) ──> thanos query(10904 HTTP) ──────────┤                                    │
                                                     └── thanos store(10905, 10906) <─────┤
                                                         thanos compact(10912) <──────────┘ 압축·다운샘플·보존 삭제
```

- Prometheus에 `external_labels`가 있어야 sidecar가 뜬다. `monitor: dba-aws`(알리바바는 `dba-alibaba`)를 넣는다. 알림에도 이 라벨이 붙지만 Alertmanager 경로(`env`, `severity`)에는 영향이 없다.
- Prometheus의 로컬 압축을 끈다(`--storage.tsdb.min-block-duration=2h --storage.tsdb.max-block-duration=2h`). 압축은 compactor가 버킷에서 한다. 끄지 않으면 sidecar가 큰 블록을 올리지 않는다.

## 4. 저장소

| 클라우드 | 파일 | 권한 |
| --- | --- | --- |
| AWS | `deploy/monitoring/thanos/objstore-s3.yml` → `/etc/thanos/objstore.yml` | 인스턴스 역할에 이 버킷의 `s3:ListBucket`, `GetObject`, `PutObject`, `DeleteObject`(compactor가 지움). 버킷 수명 주기 규칙은 두지 않는다(삭제는 compactor가 한다) |
| 알리바바 | `objstore-oss.yml` → 같은 경로 | 이 버킷만 읽고 쓰는 RAM 사용자. 키는 서버 파일에만 둔다(root:prometheus 0640) |

## 5. 서비스

- 플래그: `deploy/monitoring/thanos/thanos.env` → `/etc/thanos/thanos.env`. 단위 파일 하나(`thanos@.service`)로 `thanos@sidecar`, `thanos@store`, `thanos@query`, `thanos@compact`를 띄운다. sidecar가 Prometheus 데이터 디렉터리를 읽으므로 모두 `prometheus` 사용자로 돈다(`/data/thanos`도 prometheus 소유).
- compactor는 한 버킷에 하나만 돌아야 한다(겹치면 블록이 깨짐). 서버를 다시 만들 때 과거 서버의 `thanos@compact`를 먼저 멈춘다.
- store gateway는 버킷의 블록 색인을 `/data/thanos/store`에 받아 둔다. 디스크는 버킷 크기의 1~2%면 된다.

## 6. 수집

- `prometheus.yml`은 `scrape_config_files: /etc/prometheus/scrape.d/*.yml`을 읽는다. Thanos를 켤 때 `scrape-thanos.yml`을 그곳에 넣으면 job `thanos`(instance `thanos-sidecar`·`thanos-store`·`thanos-query`·`thanos-compact`)를 모은다. Thanos가 없는 서버에는 넣지 않으므로 down 알림이 나지 않는다.

## 7. 알림

`deploy/monitoring/thanos/rules-thanos.yml` → `/etc/prometheus/rules/thanos.yml`(Thanos를 켤 때만). 모두 warning이고 기본 채널로 간다. 시험은 `deploy/monitoring/tests/thanos_test.yml`(`promtool test rules`).

| 알림 | 조건 |
| --- | --- |
| `DBAThanosDown` | `up{job="thanos"} == 0` 5분 |
| `DBAThanosSidecarNoPrometheus` | `thanos_sidecar_prometheus_up == 0` 5분 |
| `DBAThanosUploadStale` | sidecar의 마지막 업로드(`thanos_objstore_bucket_last_successful_upload_time`)가 5시간 넘음, 10분(블록은 2시간마다) |
| `DBAThanosCompactHalted` | `thanos_compact_halted == 1` 5분 |

## 8. Grafana

- `grafana/provisioning/datasources/dba-thanos.yml`을 `/etc/grafana/provisioning/datasources/dba.yml` 위에 복사하고 Grafana를 재시작한다(MT5). 되돌릴 때는 원래 `dba.yml`을 다시 복사한다.
- Query의 `--query.auto-downsampling`이 긴 기간을 5분·1시간 블록으로 읽는다. 대시보드의 `rate(...[5m])` 같은 짧은 범위는 1시간 해상도에서 비게 되므로, 1년 넘게 볼 때는 `$__rate_interval`을 쓰는 패널만 의미가 있다. 그래서 `dba-fleet`의 CPU 패널 두 개(`[5m]`)를 `$__rate_interval`로 바꿨다.

## 9. 크기

서버 1대에 시계열 4천 개, 100대, 30초 수집 기준 어림(압축 후 표본당 약 1.3바이트):

| 구간 | 하루 | 보존 | 합계 |
| --- | --- | --- | --- |
| 원본 | 약 1.5GB | 90일 | 약 135GB |
| 5분 | 약 0.75GB(집계 5종) | 1년 | 약 270GB |
| 1시간 | 약 0.06GB | 3년 | 약 70GB |

- 버킷 약 0.5TB. Prometheus 로컬은 15일로 줄여 약 25GB, store 색인 캐시 10GB 안팎.
- 메모리: store 2~4GB(색인 캐시 1GB, 청크 풀 2GB), compactor 1~2GB, query 1GB. 9.1의 8GB 서버는 16GB로 올린다.

## 10. 켜는 순서 (요약)

자세한 명령은 [deploy-monitoring.md](deploy-monitoring.md) 12장.

1. 버킷과 권한(4장), rpmbuilder `thanos0` 설치.
2. `prometheus.yml`에 `external_labels`, Prometheus 플래그(3장)와 보존 15일 → Prometheus 재시작.
3. `/etc/thanos/objstore.yml`, `thanos.env` → `thanos@sidecar`, `thanos@store`, `thanos@query`, `thanos@compact` 시작.
4. `scrape.d/thanos.yml`, `rules/thanos.yml` 복사 → Prometheus reload.
5. Grafana 데이터소스 교체(8장).
6. 확인: 2시간 뒤 버킷에 첫 블록, `thanos tools bucket ls`, Grafana에서 30일 넘는 범위(처음에는 올린 뒤부터만 있음).

- 켜기 전의 로컬 데이터(최대 30일)도 sidecar가 올린다(`--shipper.upload-compacted`를 쓰지 않으면 압축되지 않은 2시간 블록만). 30일을 모두 넘기려면 처음 시작할 때 한 번 `--shipper.upload-compacted`를 붙인다.

## 11. 시험

| 시험 | 결과 |
| --- | --- |
| `promtool test rules thanos_test.yml dba_test.yml`(prom/prometheus 이미지) | 통과 |
| `promtool check config`(scrape.d에 thanos 넣은 설정) | 통과 |
| 실제 Thanos 구동(아래) | 통과 |

실제 구동 시험(2026-12-25, `thanosio/thanos:v0.37.2`, `prom/prometheus`, `grafana/grafana`). 실습 S3(SeaweedFS `dbaagent-lab-s3`)에 Prometheus 1개와 sidecar·store·query·compact를 띄웠다. 네 서비스는 Prometheus와 네트워크 공간을 같이 써서 `thanos.env`의 127.0.0.1 주소·포트를 그대로 썼다. 알림·수집 파일은 저장소의 `rules-thanos.yml`·`scrape-thanos.yml`을 그대로 붙였다. 블록 업로드를 빨리 보려고 블록 길이만 2h 대신 5m로 줄였다(sidecar가 2h 권장 경고를 낸다. 운영은 2h).

| 확인 | 결과 |
| --- | --- |
| 다섯 프로세스 기동, query의 endpoint(sidecar 10901, store 10905) | 둘 다 오류 없음, `up{job="thanos"}` 4개 모두 1 |
| sidecar 업로드 | Prometheus가 블록을 자르자 30초 안에 버킷에 올림(`thanos.shipper.json`에 2개) |
| S3 쓰기 실패 | SeaweedFS 볼륨이 모자라 새 버킷 쓰기가 500으로 실패. sidecar가 30초마다 다시 시도했고, 기존 버킷에 `prefix: thanos-lab`로 바꾼 뒤 재시작하자 밀린 블록 2개를 바로 올림. 블록을 잃지 않음 |
| store | 버킷 블록 2개 적재(`thanos_bucket_store_blocks_loaded 2`) |
| store만으로 조회(`storeMatch[]`로 store만 지정) | 버킷 블록 구간의 `count(up)` 값이 나옴 |
| compactor | 반복 3회, `thanos_compact_halted 0`. 5m 블록 두 개라 합칠 대상은 없었음 |
| 알림 | 정상일 때 4개 모두 inactive. store를 멈추자 `DBAThanosDown{instance="thanos-store"}` pending, query의 store endpoint에 연결 오류 표시. 다시 켜서 복구 |
| Grafana | `dba-thanos.yml` 그대로 프로비저닝: uid `dba-prometheus`, 주소 `127.0.0.1:10904`, 상태 확인 OK, 데이터소스 경유 질의 성공 |

시험하지 못한 것: 다운샘플링(블록이 40시간 이상 쌓여야 5분 해상도를 만든다)과 보존 삭제(90일), OSS 버킷, rpmbuilder `thanos0` 패키지와 `thanos@.service`(systemd). 시험 컨테이너·볼륨과 버킷의 `thanos-lab/`은 지웠다.

버킷을 다른 용도와 같이 써야 하면 objstore 파일 맨 위에 `prefix: <이름>`을 두면 Thanos는 그 아래만 쓰고 지운다. 운영은 4장처럼 전용 버킷을 쓴다.
