package e2e

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/clickhouse"
	ctrlcfg "github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// The demo's log pages read a ClickHouse of their own (DBA_DEMO_CLICKHOUSE_URL, with an admin
// user in it and the schema of deploy/clickhouse applied, plus accounts reader and events
// with the passwords below). Never point it at a ClickHouse a controller reads: the sample
// rows use the sample fleet's host names.
const (
	demoReaderPW = "demo-reader-1"
	demoEventsPW = "demo-events-1"
)

// demoLogConfig turns log analysis on for the demo controller when raw is set.
func demoLogConfig(raw string) func(*ctrlcfg.Config) {
	return func(c *ctrlcfg.Config) {
		u, err := url.Parse(raw)
		if err != nil {
			return
		}
		u.User = nil
		c.Log.ClickHouseURL = u.String()
	}
}

// seedDemoLogs puts sample rows for the log pages: error logs, slow queries, login
// failures, binlog summaries and security events of the sample fleet, over the last hour.
func seedDemoLogs(t *testing.T, e *env, raw string) {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := u.User.Password()
	user := u.User.Username()
	u.User = nil
	admin, err := clickhouse.New(u.String(), user, pw, "")
	if err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string]string{"clickhouse.reader": demoReaderPW, "clickhouse.events": demoEventsPW} {
		if _, err := e.op.SetLogSecret(e.ctx, name, v); err != nil {
			t.Fatalf("log secret %s: %v", name, err)
		}
	}
	for _, db := range []string{"dba_logs_prod", "dba_logs_stg", "dba_logs_dev"} {
		for _, tb := range []string{"logs", "slow_queries", "query_events", "change_events"} {
			if _, err := admin.Exec(e.ctx, "TRUNCATE TABLE "+db+"."+tb); err != nil {
				t.Fatal(err)
			}
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	id := 0
	row := func(env api.Env, host, engine, source string, ago time.Duration, extra map[string]any) map[string]any {
		id++
		m := map[string]any{"ts": now.Add(-ago).Format("2006-01-02 15:04:05.000000"), "env": string(env), "host": host,
			"managed": true, "engine": engine, "source": source, "row_id": id}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	insert := func(db, table string, rows []map[string]any) {
		t.Helper()
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		for _, r := range rows {
			j, _ := json.Marshal(r)
			zw.Write(j)
			zw.Write([]byte("\n"))
		}
		zw.Close()
		if err := admin.Insert(e.ctx, db, table, b.Bytes()); err != nil {
			t.Fatalf("insert %s.%s: %v", db, table, err)
		}
	}
	m := time.Minute
	p1 := func(ago time.Duration, source string, x map[string]any) map[string]any {
		return row(api.EnvProd, "db-prod-01", "mysql", source, ago, x)
	}

	// logs
	logs := []map[string]any{
		p1(52*m, "mysql_error", map[string]any{"level": "info", "component": "Server", "code": "MY-010931", "message": "/usr/sbin/mysqld: ready for connections. Version: '8.4.13'  socket: '/var/lib/mysql/mysql.sock'  port: 3306"}),
		p1(41*m, "mysql_error", map[string]any{"level": "warning", "component": "InnoDB", "code": "MY-013865", "message": "page_cleaner: 1000ms intended loop took 4231ms. The settings might not be optimal."}),
		p1(18*m, "journal:system", map[string]any{"level": "warning", "component": "kernel", "message": "TCP: request_sock_TCP: Possible SYN flooding on port 3306. Sending cookies."}),
		p1(9*m, "mysql_error", map[string]any{"level": "error", "component": "Server", "code": "MY-013130", "message": "Aborted connection 4417 to db: 'shop' user: 'app' host: '10.0.3.21' (Got timeout reading communication packets)."}),
	}
	for i := range 6 {
		logs = append(logs, p1(time.Duration(14-i)*m, "mysql_error", map[string]any{"level": "warning", "component": "Server", "code": "MY-010055",
			"message": "IP address '10.0.9.9' could not be resolved: Name or service not known"}))
	}
	logs = append(logs,
		row(api.EnvProd, "db-prod-02", "mongodb", "mongod", 33*m, map[string]any{"level": "warning", "component": "COMMAND", "code": "51803",
			"message": "Slow query: shop.carts find {\"user_id\": 1} 1840ms planSummary: COLLSCAN"}),
		row(api.EnvProd, "db-prod-02", "mongodb", "mongod", 7*m, map[string]any{"level": "error", "component": "REPL", "code": "21283",
			"message": "Heartbeat failed after max retries: HostUnreachable"}))
	insert("dba_logs_prod", "logs", logs)
	insert("dba_logs_stg", "logs", []map[string]any{
		row(api.EnvStg, "db-stg-01", "mysql", "mysql_error", 25*m, map[string]any{"level": "error", "component": "Server", "code": "MY-010584",
			"message": "Replica SQL for channel '': Error executing row event: 'Table 'shop.coupons' doesn't exist', Error_code: MY-001146"})})

	// slow queries: three fingerprints of different weight
	var slow []map[string]any
	fps := []struct {
		fp   uint64
		text string
		q    func(i int) string
		ms   float64
		n    int
	}{
		{9182736455463728190, "select * from orders where user_id = ? order by created_at desc limit ?",
			func(i int) string {
				return fmt.Sprintf("SELECT * FROM orders WHERE user_id = %d ORDER BY created_at DESC LIMIT 50", 1000+i*37)
			}, 1800, 24},
		{1029384756473829102, "update stock set qty = qty - ? where item_id in (...)",
			func(i int) string {
				return fmt.Sprintf("UPDATE stock SET qty = qty - 1 WHERE item_id IN (%d, %d, %d)", i, i+1, i+2)
			}, 950, 11},
		{5647382910293847561, "select count(*) from sessions where expires_at < now()",
			func(int) string { return "SELECT COUNT(*) FROM sessions WHERE expires_at < NOW()" }, 4200, 3},
	}
	for _, f := range fps {
		for i := range f.n {
			slow = append(slow, p1(time.Duration(55-i*2)*m, "mysql_slow", map[string]any{"user": "app", "client": "10.0.3.21", "db": "shop",
				"fingerprint": f.text, "digest": logparse.Digest(f.text), "norm_ver": 1, "query": f.q(i), "duration_ms": f.ms + float64(i*53%400), "lock_ms": 0.2,
				"rows_sent": 50, "rows_examined": 180000 + i*1000}))
		}
	}
	insert("dba_logs_prod", "slow_queries", slow)

	// login failures from one address, a few from another; some general log rows
	var qe []map[string]any
	for i := range 18 {
		qe = append(qe, p1(time.Duration(20-i)*m/2, "mysql_audit", map[string]any{"kind": "audit", "op": "FAILED_CONNECT",
			"user": []string{"root", "admin", "mysql", "test"}[i%4], "client": "10.0.9.9", "retcode": 1045}))
	}
	for i := range 3 {
		qe = append(qe, p1(time.Duration(40-i*5)*m, "mysql_audit", map[string]any{"kind": "audit", "op": "FAILED_CONNECT",
			"user": "batch", "client": "10.0.5.17", "retcode": 1045}))
	}
	for i, q := range []string{"SELECT id, status FROM orders WHERE id = 81723", "UPDATE carts SET updated_at = NOW() WHERE id = 3321",
		"SHOW GRANTS FOR CURRENT_USER()", "SELECT * FROM coupons WHERE code = 'WINTER'"} {
		qe = append(qe, p1(time.Duration(30-i*4)*m, "mysql_audit", map[string]any{"kind": "audit", "op": "QUERY", "user": "app",
			"client": "10.0.3.21", "db": "shop", "query": q}))
	}
	insert("dba_logs_prod", "query_events", qe)

	// binlog: writes per table per minute, a DDL, a big transaction and security events
	var ch []map[string]any
	tables := []struct {
		obj  string
		op   string
		base int
	}{{"orders", "insert", 120}, {"order_items", "insert", 310}, {"stock", "update", 90}, {"carts", "update", 60}, {"sessions", "delete", 40}}
	for i := range 60 {
		for k, tb := range tables {
			rows := tb.base + (i*17+k*29)%45
			if tb.obj == "sessions" && i == 22 {
				rows = 1400
			}
			ch = append(ch, p1(time.Duration(60-i)*m, "mysql_binlog", map[string]any{"kind": "summary", "db": "shop", "object": tb.obj,
				"op": tb.op, "rows": rows, "events": 1 + rows/100, "bytes": rows * 220}))
		}
	}
	ch = append(ch,
		p1(38*m, "mysql_binlog", map[string]any{"kind": "big_txn", "db": "shop", "object": "sessions", "op": "delete", "rows": 48000, "events": 480,
			"bytes": 10560000, "conn_id": 5521, "statement": "DELETE FROM sessions WHERE expires_at < '2026-12-01'"}),
		p1(26*m, "mysql_binlog", map[string]any{"kind": "ddl", "db": "shop", "object": "orders", "op": "ddl", "conn_id": 5590,
			"statement": "ALTER TABLE orders ADD COLUMN memo varchar(200) NULL"}),
		p1(12*m, "mysql_binlog", map[string]any{"kind": "security", "category": "user_admin", "op": "ddl", "conn_id": 5602,
			"statement": "CREATE USER 'tmp_admin'@'%' IDENTIFIED BY '***'"}),
		p1(11*m, "mysql_binlog", map[string]any{"kind": "security", "category": "dcl", "op": "ddl", "conn_id": 5602,
			"statement": "GRANT ALL PRIVILEGES ON *.* TO 'tmp_admin'@'%' WITH GRANT OPTION"}),
		p1(5*m, "mysql_binlog", map[string]any{"kind": "security", "category": "destroy", "db": "shop", "object": "coupons_backup", "op": "ddl", "conn_id": 5602,
			"statement": "DROP TABLE coupons_backup"}))
	insert("dba_logs_prod", "change_events", ch)
}

// seedDemoAlerts puts sample alert log rows, two of them with a model summary, so the
// alert page shows how deliveries and summaries look.
func seedDemoAlerts(t *testing.T, e *env) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	add := func(ago time.Duration, env api.Env, host, kind, sev, text, status, errText string, attempts int) int64 {
		t.Helper()
		at := now.Add(-ago)
		id, err := e.store.AddAlert(e.ctx, api.AlertRecord{At: at, Env: env, Host: host, Kind: kind, Severity: sev, Text: text, Status: "queued"})
		if err != nil {
			t.Fatal(err)
		}
		ch := string(env)
		if ch == "" {
			ch = "default"
		}
		if err := e.store.FinishAlert(e.ctx, id, status, ch, attempts, errText, at.Add(2*time.Second)); err != nil {
			t.Fatal(err)
		}
		return id
	}
	add(3*time.Hour, api.EnvDev, "db-dev-01", "change.failed", "warning",
		"배포가 끝나지 못했습니다.\n서버: db-dev-01\n배포: c-0102 (결과 failed)\n내용: step 2 update mysql: 디스크 여유 부족", "sent", "", 1)
	add(2*time.Hour, "", "", "vault.export", "info", "controller 키 백업을 내보냈습니다.\n실행한 사람: alice", "sent", "", 1)
	add(95*time.Minute, api.EnvStg, "db-stg-01", "replica.problem", "warning",
		"복제가 멈췄습니다.\n서버: db-stg-01 (mysql)\n내용: MY-001146 Table 'shop.coupons' doesn't exist", "failed", "slack: 404 no_service", 3)
	add(80*time.Minute, api.EnvStg, "db-stg-01", "replica.problem", "warning",
		"복제가 멈췄습니다.\n서버: db-stg-01 (mysql)\n내용: MY-001146 Table 'shop.coupons' doesn't exist", "grouped", "", 0)
	id1 := add(10*time.Minute, api.EnvProd, "db-prod-01", "log.auth_fail", "critical",
		"최근 10m 동안 로그인 실패가 많습니다.\n서버: db-prod-01 (mysql)\n실패: 18건\n많은 접속 주소: 10.0.9.9 18\n많은 사용자: root 5, admin 5, mysql 4, test 4", "sent", "", 1)
	id2 := add(6*time.Minute, api.EnvProd, "db-prod-02", "replica.problem", "critical",
		"복제에 이상이 있습니다.\n서버: db-prod-02 (mongodb)\n내용: heartbeat 실패(HostUnreachable)", "sent", "", 2)

	sum := func(alert int64, host, model, resp string) {
		t.Helper()
		s := api.AlertSummary{AlertID: alert, At: now.Add(-4 * time.Minute), Env: api.EnvProd, Host: host, Status: api.SummaryRunning,
			Model: model, Prompt: "(demo)", InputBytes: 18342}
		sid, err := e.store.AddAlertSummary(e.ctx, s)
		if err != nil {
			t.Fatal(err)
		}
		done := now.Add(-3 * time.Minute)
		s.ID, s.Status, s.Response, s.InputTokens, s.OutputTokens, s.Posted, s.DoneAt = sid, api.SummaryDone, resp, 5210, 412, true, &done
		if err := e.store.FinishAlertSummary(e.ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	sum(id1, "db-prod-01", "claude-opus-5-5", `무슨 일: 10.0.9.9에서 root, admin, mysql, test 계정으로 10분 동안 18번 로그인에 실패했습니다. 계정 이름을 바꿔 가며 시도하는 모양입니다.
근거: 접속 실패(FAILED_CONNECT, 1045) 18건이 모두 10.0.9.9에서 왔고, 같은 주소의 이름 풀이 실패 경고(MY-010055)가 6번 있습니다. 같은 시간대에 SYN flooding 커널 경고가 1건 있습니다.
같은 시간대의 작업: 12분 전 tmp_admin 계정이 만들어지고 GRANT ALL ... WITH GRANT OPTION이 실행됐고, 5분 전 coupons_backup 테이블이 지워졌습니다(같은 연결 5602).
볼 곳: 로그수집 > 쿼리 기록에서 10.0.9.9를 접속 주소로 거르기, 로그수집 > 변경의 보안 사건, 감사로그에서 tmp_admin을 만든 사람. 10.0.9.9가 사내 주소가 아니면 보안 그룹에서 막습니다.`)
	sum(id2, "db-prod-02", "claude-opus-5-5", `무슨 일: db-prod-02 mongod의 복제 heartbeat가 재시도 끝에 실패했습니다(HostUnreachable).
근거: REPL 21283 오류 1건, 그 26분 전 shop.carts의 COLLSCAN slow query(1840ms)가 있었습니다.
같은 시간대의 작업: 이 서버에 진행 중인 실행이나 배포는 없습니다.
볼 곳: 서버 상세의 상태, 복제 상대 서버와의 네트워크, 서버진단에서 지금 수집.`)
}
