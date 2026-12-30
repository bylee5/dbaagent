package logship

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/logparse"
	"github.com/bylee5/dbaagent/internal/s3store"
	"github.com/bylee5/dbaagent/internal/s3store/s3test"
)

// ---------- fake CloudWatch Logs (JSON 1.1 over HTTP, as the SDK speaks it) ----------

type cwEv struct {
	Stream  string `json:"logStreamName"`
	TS      int64  `json:"timestamp"`
	Message string `json:"message"`
	ID      string `json:"eventId"`
}

type fakeCW struct {
	mu       sync.Mutex
	groups   map[string][]cwEv
	calls    map[string]int
	throttle int // FilterLogEvents answers ThrottlingException this many times
	seq      int
}

func newFakeCW(t *testing.T) (*fakeCW, string) {
	f := &fakeCW{groups: map[string][]cwEv{}, calls: map[string]int{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv.URL
}

func (f *fakeCW) add(group, stream string, ts time.Time, msgs ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range msgs {
		f.seq++
		f.groups[group] = append(f.groups[group], cwEv{Stream: stream, TS: ts.UnixMilli(), Message: m, ID: fmt.Sprintf("%037d", f.seq)})
	}
	if _, ok := f.groups[group]; !ok {
		f.groups[group] = nil
	}
}

func (f *fakeCW) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	op := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "Logs_20140328.")
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[op]++
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	str := func(k string) string { s, _ := in[k].(string); return s }
	num := func(k string) int64 { n, _ := in[k].(float64); return int64(n) }
	switch op {
	case "DescribeLogGroups":
		var names []string
		for g := range f.groups {
			if strings.HasPrefix(g, str("logGroupNamePrefix")) && strings.Contains(g, str("logGroupNamePattern")) {
				names = append(names, g)
			}
		}
		sort.Strings(names)
		start, _ := strconv.Atoi(str("nextToken"))
		end := min(start+2, len(names)) // small pages: the reader must follow nextToken
		out := map[string]any{"logGroups": []map[string]string{}}
		var gs []map[string]string
		for _, n := range names[start:end] {
			gs = append(gs, map[string]string{"logGroupName": n})
		}
		out["logGroups"] = gs
		if end < len(names) {
			out["nextToken"] = strconv.Itoa(end)
		}
		_ = json.NewEncoder(w).Encode(out)
	case "DescribeLogStreams":
		last := map[string]int64{}
		for _, e := range f.groups[str("logGroupName")] {
			if strings.HasPrefix(e.Stream, str("logStreamNamePrefix")) && e.TS > last[e.Stream] {
				last[e.Stream] = e.TS
			}
		}
		var ss []map[string]any
		for n, ts := range last {
			ss = append(ss, map[string]any{"logStreamName": n, "lastEventTimestamp": ts})
		}
		sort.Slice(ss, func(i, j int) bool { return ss[i]["logStreamName"].(string) < ss[j]["logStreamName"].(string) })
		_ = json.NewEncoder(w).Encode(map[string]any{"logStreams": ss})
	case "FilterLogEvents":
		if f.throttle > 0 {
			f.throttle--
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"__type":"ThrottlingException","message":"Rate exceeded"}`)
			return
		}
		var evs []cwEv
		for _, e := range f.groups[str("logGroupName")] {
			if e.TS >= num("startTime") && e.TS <= num("endTime") && strings.HasPrefix(e.Stream, str("logStreamNamePrefix")) {
				evs = append(evs, e)
			}
		}
		start, _ := strconv.Atoi(str("nextToken"))
		end := min(start+3, len(evs))
		out := map[string]any{"events": evs[start:end]}
		if end < len(evs) {
			out["nextToken"] = strconv.Itoa(end)
		}
		_ = json.NewEncoder(w).Encode(out)
	default:
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"__type":"UnknownOperationException"}`)
	}
}

// loadEvents reads a synthesized CloudWatch sample of internal/logparse/testdata.
func loadEvents(t *testing.T, name string) []cwEv {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "logparse", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	var d struct{ Events []cwEv }
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	return d.Events
}

func (f *fakeCW) addEvents(group string, evs []cwEv, stream string) {
	for _, e := range evs {
		s := e.Stream
		if stream != "" {
			s = stream
		}
		f.add(group, s, time.UnixMilli(e.TS), e.Message)
	}
}

// ---------- fake RDS API ----------

type fakeRDS struct {
	insts  []rdstypes.DBInstance
	params map[string]string // parameter group → log_line_prefix
	audit  map[string]bool   // option group → has SQLSERVER_AUDIT
}

func (f *fakeRDS) DescribeDBInstances(_ context.Context, in *rds.DescribeDBInstancesInput, _ ...func(*rds.Options)) (*rds.DescribeDBInstancesOutput, error) {
	// two pages
	if in.Marker == nil {
		return &rds.DescribeDBInstancesOutput{DBInstances: f.insts[:1], Marker: aws.String("1")}, nil
	}
	return &rds.DescribeDBInstancesOutput{DBInstances: f.insts[1:]}, nil
}

func (f *fakeRDS) DescribeDBParameters(_ context.Context, in *rds.DescribeDBParametersInput, _ ...func(*rds.Options)) (*rds.DescribeDBParametersOutput, error) {
	return &rds.DescribeDBParametersOutput{Parameters: []rdstypes.Parameter{{ParameterName: aws.String("log_min_duration_statement"),
		ParameterValue: aws.String("1000")}, {ParameterName: aws.String("log_line_prefix"), ParameterValue: aws.String(f.params[aws.ToString(in.DBParameterGroupName)])}}}, nil
}

func (f *fakeRDS) DescribeOptionGroups(_ context.Context, in *rds.DescribeOptionGroupsInput, _ ...func(*rds.Options)) (*rds.DescribeOptionGroupsOutput, error) {
	var opts []rdstypes.Option
	if f.audit[aws.ToString(in.OptionGroupName)] {
		opts = append(opts, rdstypes.Option{OptionName: aws.String("SQLSERVER_AUDIT")})
	}
	return &rds.DescribeOptionGroupsOutput{OptionGroupsList: []rdstypes.OptionGroup{{Options: opts}}}, nil
}

// ---------- the collector under test ----------

type testClock struct{ ns atomic.Int64 }

func (c *testClock) now() time.Time      { return time.Unix(0, c.ns.Load()).UTC() }
func (c *testClock) add(d time.Duration) { c.ns.Add(int64(d)) }
func newClock(t time.Time) *testClock    { c := &testClock{}; c.ns.Store(t.UnixNano()); return c }
func (f *fakeSink) count() int           { f.mu.Lock(); defer f.mu.Unlock(); return len(f.rows) }
func (f *fakeSink) all() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.rows...)
}
func testLog() *slog.Logger          { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
func rowKey(r map[string]any) string { return fmt.Sprint(r["_table"], r["row_id"]) }
func ofSource(rows []map[string]any, src string) (out []map[string]any) {
	for _, r := range rows {
		if r["source"] == src {
			out = append(out, r)
		}
	}
	return out
}

var t0 = time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)

type collector struct {
	m     *Manager
	c     *fakeClient
	clock *testClock
	stop  func()
}

func newCollector(t *testing.T, dir string, clock *testClock, deps remoteDeps, plan api.LogPlan) *collector {
	t.Helper()
	c := &fakeClient{sink: &fakeSink{}, plan: plan}
	if deps.aws == nil {
		deps.aws = func(context.Context, string, string) (aws.Config, error) {
			return aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("k", "s", "")}, nil
		}
	}
	m, err := New(Options{Env: api.EnvProd, Host: "ctl-01", StateDir: dir, Client: c, Log: testLog(), now: clock.now, remote: deps})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.apply(ctx, plan)
	co := &collector{m: m, c: c, clock: clock}
	var once sync.Once
	co.stop = func() { once.Do(func() { cancel(); m.stopAll(); _ = m.store.close() }) }
	t.Cleanup(co.stop)
	return co
}

// statusOf waits until the stream key reports, and returns its state.
func (co *collector) statusOf(t *testing.T, key string) api.LogSourceStatus {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		for _, s := range co.m.Status() {
			if s.Source == key {
				return s
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no status for %s: %+v", key, co.m.Status())
	return api.LogSourceStatus{}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (co *collector) dump(t *testing.T) {
	n := map[string]int{}
	for _, r := range co.c.sink.all() {
		n[fmt.Sprint(r["source"], " ", r["host"], " ", r["_table"])]++
	}
	t.Logf("rows %v", n)
	for _, s := range co.m.Status() {
		t.Logf("status %s %s %s %s", s.Source, s.State, s.Error, s.Cursor)
	}
}

func TestRemoteRDS(t *testing.T) {
	cw, url := newFakeCW(t)
	tsBase := time.UnixMilli(loadEvents(t, "synth-rds-mysql/error.json")[0].TS)
	cw.addEvents("/aws/rds/instance/shop-1/error", loadEvents(t, "synth-rds-mysql/error.json"), "shop-1")
	cw.addEvents("/aws/rds/instance/shop-1/slowquery", loadEvents(t, "synth-rds-mysql/slowquery.json"), "shop-1")
	cw.addEvents("/aws/rds/cluster/pay/audit", loadEvents(t, "synth-aurora-mysql/audit.json"), "")
	cw.add("/aws/rds/cluster/pay/audit", "pay-cluster-instance-2.audit.log.0", tsBase, "1797987608123456,pay-cluster-instance-2,admin,10.2.0.5,401,0,FAILED_CONNECT,,,1045")
	cw.add("/aws/rds/instance/pg-1/postgresql", "pg-1.0", tsBase,
		"2026-12-23 00:00:09.100 UTC [24011] app@appdb LOG:  duration: 2345.678 ms  statement: SELECT 1",
		"2026-12-23 00:00:10.000 UTC [24012] app@appdb FATAL:  password authentication failed for user \"app\"")
	cw.add("/aws/rds/instance/ms-1/error", "ms-1.0", tsBase,
		"2026-12-23 00:00:15.31 Logon       Error: 18456, Severity: 14, State: 8.",
		"2026-12-23 00:00:15.31 Logon       Login failed for user 'sa'. Reason: Password did not match. [CLIENT: 10.4.0.12]")
	cw.add("/aws/rds/instance/other-9/error", "x", tsBase) // a group of an instance the source does not see
	cw.throttle = 1

	fr := &fakeRDS{params: map[string]string{"pg16": "%m [%p] %q%u@%d "}, audit: map[string]bool{"ms-og": true}, insts: []rdstypes.DBInstance{
		{DBInstanceIdentifier: aws.String("shop-1"), Engine: aws.String("mysql"), TagList: []rdstypes.Tag{{Key: aws.String("env"), Value: aws.String("stg")}}},
		{DBInstanceIdentifier: aws.String("pay-cluster-instance-1"), Engine: aws.String("aurora-mysql"), DBClusterIdentifier: aws.String("pay")},
		{DBInstanceIdentifier: aws.String("pg-1"), Engine: aws.String("postgres"), DBParameterGroups: []rdstypes.DBParameterGroupStatus{{DBParameterGroupName: aws.String("pg16")}}},
		{DBInstanceIdentifier: aws.String("ms-1"), Engine: aws.String("sqlserver-se"), Endpoint: &rdstypes.Endpoint{Address: aws.String("ms-1.rds"), Port: aws.Int32(1433)},
			OptionGroupMemberships: []rdstypes.OptionGroupMembership{{OptionGroupName: aws.String("ms-og")}}},
		{DBInstanceIdentifier: aws.String("maria-1"), Engine: aws.String("mariadb")},
	}}
	auditText, _ := os.ReadFile(filepath.Join("..", "..", "logparse", "testdata", "synth-mssql", "audit.jsonl"))
	var auditCalls atomic.Int32
	deps := remoteDeps{cw: defaultCW, rds: func(aws.Config, string) rdsAPI { return fr },
		mssql: func(_ context.Context, host string, port int, user, pw string, since time.Time, limit int) ([]string, error) {
			auditCalls.Add(1)
			if host != "ms-1.rds" || port != 1433 || user != "audit_ro" || pw != "audit-pw" {
				return nil, fmt.Errorf("wrong login %s %d %s", host, port, user)
			}
			var out []string
			for _, l := range strings.Split(strings.TrimSpace(string(auditText)), "\n") {
				var a struct {
					T string `json:"event_time"`
				}
				_ = json.Unmarshal([]byte(l), &a)
				if tt, _ := time.Parse("2006-01-02 15:04:05.9999999", a.T); !tt.Before(since) {
					out = append(out, l)
				}
			}
			return out, nil
		}}
	src := api.LogSource{Name: "rds-prod", Env: api.EnvProd, Kind: api.LogKindRDS, Location: api.LogLocation{Region: "ap-northeast-2",
		Endpoint: url, MSSQLAuditUser: "audit_ro"}, CollectorID: "a-coll", Enabled: true}
	plan := api.LogPlan{Env: api.EnvProd, Hostname: "ctl-01", BackfillHours: 2, Sink: api.LogSink{Kind: api.LogSinkRelay},
		Remote: &api.LogRemotePlan{Sources: []api.LogSource{src}, Secrets: map[string]string{"rds-prod": "audit-pw"}, DatabasePrefix: "dba_logs"}}
	// the synthesized events are at about 01:00 UTC: the collector's clock is after them
	clock := newClock(tsBase.Add(30 * time.Minute))
	co := newCollector(t, t.TempDir(), clock, deps, plan)

	for key, want := range map[string]string{
		"rds:rds-prod/shop-1/general": api.LogStateAbsent, "rds:rds-prod/shop-1/audit": api.LogStateAbsent,
		"rds:rds-prod/pay-cluster-instance-1/error": api.LogStateAbsent, "rds:rds-prod/ms-1/agent": api.LogStateAbsent,
		"rds:rds-prod/pg-1/upgrade": api.LogStateAbsent,
	} {
		if s := co.statusOf(t, key); s.State != want {
			t.Errorf("%s: %s %s", key, s.State, s.Error)
		}
	}
	defer func() {
		if t.Failed() {
			co.dump(t)
		}
	}()
	waitFor(t, "rds rows", func() bool {
		return len(ofSource(co.c.sink.all(), "rds:rds-prod/audit")) >= 5 && len(ofSource(co.c.sink.all(), "rds:rds-prod/slowquery")) >= 2 &&
			len(ofSource(co.c.sink.all(), "rds:rds-prod/postgresql")) >= 2 && len(ofSource(co.c.sink.all(), "rds:rds-prod/error")) >= 8
	})
	rows := co.c.sink.all()
	failed := map[string]string{}
	for _, r := range rows {
		host := fmt.Sprint(r["host"])
		if host == "pay-cluster-instance-2" || host == "other-9" || host == "maria-1" {
			t.Errorf("row of %s: %v", host, r)
		}
		if r["env"] != map[string]string{"shop-1": "stg"}[host] && host == "shop-1" {
			t.Errorf("shop-1 row env %v (tag stg)", r["env"])
		}
		if r["managed"] != false {
			t.Errorf("managed row %v", r)
		}
		if r["_table"] == logparse.TableQuery && r["op"] == logparse.OpFailedConnect {
			failed[host] = fmt.Sprint(r["user"])
		}
		if r["_table"] == logparse.TableLogs && host == "shop-1" {
			if a, _ := r["attrs"].(map[string]any); a["rds_instance"] != "shop-1" || a["service"] != "rds" {
				t.Errorf("attrs %v", r["attrs"])
			}
		}
	}
	if failed["shop-1"] != "app" || failed["pay-cluster-instance-1"] != "admin" || failed["pg-1"] != "app" || failed["ms-1"] != "sa" {
		t.Errorf("FAILED_CONNECT by host %v", failed)
	}
	var pgSlow bool
	for _, r := range ofSource(rows, "rds:rds-prod/postgresql") {
		if r["_table"] == logparse.TableSlow && r["user"] == "app" && r["db"] == "appdb" {
			pgSlow = true // parsed with the parameter group's log_line_prefix (LA29)
		}
	}
	if !pgSlow {
		t.Errorf("postgresql slow row not parsed with the custom prefix: %v", ofSource(rows, "rds:rds-prod/postgresql"))
	}
	if cw.calls["FilterLogEvents"] == 0 {
		t.Fatal("no FilterLogEvents")
	}
	st := co.statusOf(t, "rds:rds-prod/shop-1/error")
	var cur cwCursor
	if err := json.Unmarshal(st.Cursor, &cur); err != nil || cur.TS < tsBase.UnixMilli() {
		t.Fatalf("cursor %s %v", st.Cursor, err)
	}
	cursors := map[string]json.RawMessage{}
	for _, s := range co.m.Status() {
		if len(s.Cursor) > 0 {
			cursors[s.Source] = s.Cursor
		}
	}
	before := co.c.sink.count()
	sentIDs := map[string]bool{}
	for _, r := range co.c.sink.all() {
		sentIDs[rowKey(r)] = true
	}
	co.stop()

	// hand-over: a collector with no local state goes on from the controller's positions (7.3)
	late := tsBase.Add(45 * time.Minute)
	cw.add("/aws/rds/instance/shop-1/error", "shop-1", late, late.Format("2006-01-02T15:04:05.000000Z")+" 0 [Warning] [MY-000001] [Server] after hand-over")
	clock2 := newClock(late.Add(time.Minute))
	plan.Remote.Cursors = cursors
	co2 := newCollector(t, t.TempDir(), clock2, deps, plan)
	defer co2.stop()
	waitFor(t, "row after hand-over", func() bool {
		for _, m := range co2.c.sink.messages() {
			if strings.Contains(m, "after hand-over") {
				return true
			}
		}
		return false
	})
	time.Sleep(500 * time.Millisecond)
	for _, r := range co2.c.sink.all() {
		// the lookback (7.2) reads the last 5 minutes again: same row_id, merged by ClickHouse (6.3)
		if !strings.Contains(fmt.Sprint(r["message"]), "after hand-over") && !sentIDs[rowKey(r)] {
			t.Errorf("row after hand-over that is neither new nor a merged repeat: %v", r)
		}
	}
	if before == 0 {
		t.Fatal("no rows before")
	}
}

func TestRemoteEC2AndUpload(t *testing.T) {
	cw, url := newFakeCW(t)
	at := t0.Add(-30 * time.Minute)
	cw.add("/aws/ec2/instance/db-prod-01/slowquery", "i-1", at, "# Time: 2026-12-23T00:30:00Z\n# User@Host: a[a] @ [1.2.3.4]  Id: 1\n# Query_time: 2.0  Lock_time: 0 Rows_sent: 1  Rows_examined: 1\nSELECT 1;")
	cw.add("/aws/ec2/instance/db-prod-01/messages", "i-1", at, "Dec 23 00:30:00 db-prod-01 kernel: x") // journal:system is off there
	cw.add("/aws/ec2/instance/unknown-01/error", "i-2", at, "x")
	cw.add("/aws/ec2/instance/pg-ec2-01/error", "i-3", at,
		"2026-12-23 00:30:01 UTC:10.0.0.1(5000):app@shop:[7]:ERROR:  relation \"x\" does not exist",
		"2026-12-23 00:30:02 UTC:10.0.0.1(5000):app@shop:[7]:LOG:  duration: 1500.5 ms  statement: SELECT *",
		"\tFROM big")
	cw.add("/aws/ec2/instance/win-db-01/error", "i-4", at,
		"2026-12-23 00:30:00.12 Server      Microsoft SQL Server 2022",
		"2026-12-23 00:30:15.31 Logon       Login failed for user 'sa'. [CLIENT: 10.4.0.12]",
		"2026-12-23 00:30:16.00 spid52      first line", "    continued line")
	cw.add("/aws/ec2/instance/win-db-01/system", "i-4", at,
		`<Event xmlns='http://schemas.microsoft.com/win/2004/08/events/event'><System><Provider Name='Disk'/><EventID>7</EventID><Level>2</Level><TimeCreated SystemTime='2026-12-23T00:30:03Z'/><EventRecordID>5</EventRecordID><Channel>System</Channel><Computer>WIN</Computer></System><EventData><Data>bad block</Data></EventData></Event>`)
	cw.add("/aws/ec2/instance/up-host/messages", "i-5", at, "Dec 23 00:30:04 up-host systemd[1]: Started x.")

	s3 := s3test.New(t)
	gz := func(s string) []byte {
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		_, _ = io.WriteString(zw, s)
		_ = zw.Close()
		return b.Bytes()
	}
	slow1 := "# Time: 2026-12-23T00:20:00Z\n# User@Host: u[u] @ [1.1.1.1]  Id: 9\n# Query_time: 3.0  Lock_time: 0 Rows_sent: 1  Rows_examined: 9\nSELECT 2;\n"
	slowKey := "backups/prod/up-host/logs/mysql_slow/2026/12/23/slow.log-20261223T0030.gz"
	s3.Put("bk", slowKey, gz(slow1), at)
	s3.Put("bk", "backups/prod/up-host/logs/mysql_slow/2026/12/22/slow.log-old.gz", gz(slow1), t0.Add(-48*time.Hour)) // before the start
	errlog := append([]byte{0xFF, 0xFE}, utf16le("2026-12-23 00:31:00.00 Logon       Login failed for user 'bob'. [CLIENT: 10.9.9.9]\r\n")...)
	s3.Put("bk", "backups/dev/win-01/logs/mssql_error/2026/12/23/ERRORLOG-20261223", errlog, at)
	s3.Put("bk", "backups/prod/db-prod-01/logs/mysql_error/2026/12/23/err.log-1.gz", gz("x\n"), at)
	s3.Put("bk", "backups/prod/up-host/logs/mysql_binlog/2026/12/23/bin.000001-1", fixture(t, "binlog/mysql97-gtid.000001"), at)

	plan := api.LogPlan{Env: api.EnvProd, Hostname: "ctl-01", BackfillHours: 2, Sink: api.LogSink{Kind: api.LogSinkRelay},
		Remote: &api.LogRemotePlan{
			Sources: []api.LogSource{
				{Name: "up", Env: api.EnvProd, Kind: api.LogKindUpload, Location: api.LogLocation{Bucket: "bk", Region: "us-east-1", Endpoint: s3.URL},
					SkipManaged: true, CollectorID: "a-coll", Enabled: true},
				{Name: "ec2-cw", Env: api.EnvProd, Kind: api.LogKindEC2, Location: api.LogLocation{Region: "r", Endpoint: url},
					SkipManaged: true, CollectorID: "a-coll", Enabled: true},
			},
			Managed: []api.LogManagedHost{{Hostname: "db-prod-01", Env: api.EnvProd, Engines: []string{"mysql"},
				Sources: []string{api.LogSrcMySQLSlow, api.LogSrcMySQLError}}},
			HostMap: []api.LogHostMap{{Hostname: "pg-ec2-01", Env: api.EnvStg, Engine: "postgresql"},
				{Hostname: "win-db-01", Env: api.EnvProd, Engine: "mssql"}},
			DatabasePrefix: "dba_logs"}}
	deps := remoteDeps{cw: defaultCW, s3: func(ctx context.Context, cfg s3store.Config) (s3API, error) {
		return s3store.New(ctx, cfg, s3store.WithKeys("test", "test"))
	}}
	co := newCollector(t, t.TempDir(), newClock(t0), deps, plan)
	defer co.stop()

	for key, want := range map[string]string{
		"ec2:ec2-cw/db-prod-01/slowquery":       api.LogStateSkipped,
		"ec2:ec2-cw/unknown-01/error":           api.LogStateUnmapped,
		"upload:up/prod/db-prod-01/mysql_error": api.LogStateSkipped,
	} {
		if s := co.statusOf(t, key); s.State != want {
			t.Errorf("%s: %s %s", key, s.State, s.Error)
		}
	}
	defer func() {
		if t.Failed() {
			co.dump(t)
		}
	}()
	waitFor(t, "ec2 and upload rows", func() bool {
		rows := co.c.sink.all()
		return len(ofSource(rows, "upload:up/mysql_slow")) >= 1 && len(ofSource(rows, "upload:up/mssql_error")) >= 2 &&
			len(ofSource(rows, "ec2:ec2-cw/error")) >= 6 && len(ofSource(rows, "ec2:ec2-cw/system")) == 1 &&
			len(ofSource(rows, "ec2:ec2-cw/messages")) >= 2 && len(ofSource(rows, "upload:up/mysql_binlog")) >= 20
	})
	rows := co.c.sink.all()
	byHost := map[string][]map[string]any{}
	for _, r := range rows {
		byHost[fmt.Sprint(r["host"])] = append(byHost[fmt.Sprint(r["host"])], r)
	}
	if len(byHost["unknown-01"]) != 0 {
		t.Errorf("unmapped host read: %v", byHost["unknown-01"])
	}
	for _, r := range byHost["db-prod-01"] {
		if r["source"] != "ec2:ec2-cw/messages" || r["managed"] != true {
			t.Errorf("db-prod-01 row %v (slow and error are read locally)", r)
		}
	}
	for _, r := range byHost["pg-ec2-01"] {
		if r["env"] != "stg" || r["engine"] != "postgresql" {
			t.Errorf("pg row %v", r)
		}
		if r["_table"] == logparse.TableSlow && !strings.Contains(fmt.Sprint(r["query"]), "FROM big") {
			t.Errorf("slow statement not stitched: %v", r["query"])
		}
	}
	big := 0.0
	for _, r := range ofSource(rows, "upload:up/mysql_binlog") {
		if r["_table"] != logparse.TableChange || r["host"] != "up-host" {
			t.Errorf("binlog row %v", r)
		}
		if r["kind"] == logparse.ChangeSummary && r["object"] == "big" {
			big += r["rows"].(float64)
		}
	}
	if big != 12000 {
		t.Errorf("uploaded binlog: big insert rows %v", big)
	}
	var stitched, winFail bool
	for _, r := range byHost["win-db-01"] {
		if strings.Contains(fmt.Sprint(r["message"]), "first line\n    continued line") {
			stitched = true
		}
		if r["op"] == logparse.OpFailedConnect && r["user"] == "sa" {
			winFail = true
		}
	}
	if !stitched || !winFail {
		t.Errorf("win-db-01 rows %v", byHost["win-db-01"])
	}
	for _, r := range byHost["up-host"] {
		if r["env"] != "prod" { // from the upload key (3.5.1 step 2)
			t.Errorf("up-host row %v", r)
		}
	}
	var bob bool
	for _, r := range byHost["win-01"] {
		if r["env"] == "dev" && r["op"] == logparse.OpFailedConnect && r["user"] == "bob" {
			bob = true // UTF-16LE with BOM read from S3
		}
	}
	if !bob {
		t.Errorf("win-01 rows %v", byHost["win-01"])
	}
	if n := len(ofSource(rows, "upload:up/mysql_slow")); n != 1 {
		t.Errorf("slow rows %d: the old object is before the start", n)
	}

	// the same key written again (new ETag) is read from the start; the first record has the same row_id
	first := ofSource(rows, "upload:up/mysql_slow")[0]
	slow2 := slow1 + "# Time: 2026-12-23T00:40:00Z\n# User@Host: u[u] @ [1.1.1.1]  Id: 9\n# Query_time: 4.0  Lock_time: 0 Rows_sent: 1  Rows_examined: 9\nSELECT 3;\n"
	s3.Put("bk", slowKey, gz(slow2), t0)
	co.clock.add(2 * time.Minute)
	waitFor(t, "rewritten object", func() bool { return len(ofSource(co.c.sink.all(), "upload:up/mysql_slow")) >= 3 })
	ids := map[string]int{}
	for _, r := range ofSource(co.c.sink.all(), "upload:up/mysql_slow") {
		ids[rowKey(r)]++
	}
	if ids[rowKey(first)] != 2 || len(ids) != 2 {
		t.Errorf("row ids after rewrite %v", ids)
	}
}

func utf16le(s string) []byte {
	var b []byte
	for _, r := range s {
		b = append(b, byte(r), byte(r>>8))
	}
	return b
}

func TestRemoteCursorAndLookback(t *testing.T) {
	if got := lookback("backups/prod/h/logs/mysql_slow/2026/12/01/x.gz"); got != "backups/prod/h/logs/mysql_slow/2026/11/30/" {
		t.Errorf("lookback %q", got)
	}
	if got := lookback("logs/a/b.gz"); got != "logs/a/" {
		t.Errorf("lookback %q", got)
	}
	a, b := json.RawMessage(`{"ts":1,"at":5}`), json.RawMessage(`{"ts":2,"at":9}`)
	if string(newestCursor(a, b)) != string(b) || string(newestCursor(b, a)) != string(b) || string(newestCursor(nil, a)) != string(a) {
		t.Error("newestCursor")
	}
	if engineFormat("error", api.EngineMSSQL) != logparse.FormatMSSQLError || engineFormat("slowquery", api.EngineMongoDB) != logparse.FormatMongod ||
		engineFormat("weird", "") != logparse.FormatText || engineFormat("security", "") != logparse.FormatWindowsXML {
		t.Error("engineFormat")
	}
}

func TestLogSourceCheck(t *testing.T) {
	cw, url := newFakeCW(t)
	at := t0.Add(-30 * time.Minute)
	cw.add("/aws/ec2/instance/pg-ec2-01/error", "i-3", at,
		"2026-12-23 00:30:01 UTC:10.0.0.1(5000):app@shop:[7]:ERROR:  relation \"x\" does not exist",
		"2026-12-23 00:30:02 UTC:10.0.0.1(5000):app@shop:[7]:LOG:  duration: 1500.5 ms  statement: SELECT 1")
	cw.add("/aws/ec2/instance/unknown-01/error", "i-2", at, "x")
	s3 := s3test.New(t)
	s3.Put("bk", "old/h1/a.log", []byte("this is not a slow log\nnor this\n"), at)

	clock := newClock(t0)
	deps := remoteDeps{cw: defaultCW, s3: func(ctx context.Context, cfg s3store.Config) (s3API, error) {
		return s3store.New(ctx, cfg, s3store.WithKeys("test", "test"))
	}}
	co := newCollector(t, t.TempDir(), clock, deps, api.LogPlan{Env: api.EnvProd, Hostname: "ctl-01"})
	hm := []api.LogHostMap{{Hostname: "pg-ec2-01", Env: api.EnvStg, Engine: "postgresql"}}

	ec2 := api.LogSource{Name: "ec2-cw", Env: api.EnvProd, Kind: api.LogKindEC2, Location: api.LogLocation{Region: "r", Endpoint: url}}
	r := co.m.CheckSource(context.Background(), api.LogSourceCheckParams{Source: ec2, HostMap: hm})
	t.Logf("%+v", r)
	if !r.OK || len(r.Streams) != 2 {
		t.Fatalf("ec2 check: %+v", r)
	}
	for _, s := range r.Streams {
		switch s.Source {
		case "ec2:ec2-cw/pg-ec2-01/error":
			if s.State != api.LogStateOK || s.Rows < 2 || s.ParseFailed != 0 {
				t.Errorf("pg stream %+v", s)
			}
			// the sample shows how the lines were split (the web form shows it)
			if len(s.Sample) < 2 || s.Sample[0].Host != "pg-ec2-01" || s.Sample[0].Level != "error" ||
				!strings.Contains(s.Sample[0].Text, `relation "x" does not exist`) || s.Sample[0].TS == "" {
				t.Errorf("pg sample %+v", s.Sample)
			}
		case "ec2:ec2-cw/unknown-01/error":
			if s.State != api.LogStateUnmapped {
				t.Errorf("unknown stream %+v", s)
			}
		default:
			t.Errorf("stream %+v", s)
		}
	}
	// nothing was sent or saved
	if n := co.c.sink.count(); n != 0 {
		t.Errorf("check sent %d rows", n)
	}
	if l, _ := co.m.store.get("remote:ec2:ec2-cw/pg-ec2-01/error"); l.Cursor != "" {
		t.Errorf("check saved a position %s", l.Cursor)
	}

	bad := api.LogSource{Name: "old", Env: api.EnvProd, Kind: api.LogKindS3, Format: logparse.FormatMySQLSlow, HostFrom: `old/(?P<host>[^/]+)/`,
		Location: api.LogLocation{Bucket: "bk", Region: "us-east-1", Endpoint: s3.URL, Prefix: "old/"}}
	r = co.m.CheckSource(context.Background(), api.LogSourceCheckParams{Source: bad})
	t.Logf("%+v", r)
	if r.OK || len(r.Streams) != 1 || r.Streams[0].ParseFailed == 0 {
		t.Errorf("wrong format passed: %+v", r)
	} else if sm := r.Streams[0].Sample; len(sm) == 0 || sm[0].Attrs["parse"] != "failed" {
		t.Errorf("a line the format did not understand is shown as failed: %+v", sm)
	}

	// a DMS replication instance: the log group is the instance, a stream per task (host_by group)
	cw.add("dms-prod-01", "dms-task-AAA", at,
		"2026-12-23T00:30:01 [TASK_MANAGER    ]I:  Task 'AAA' running  (replicationtask.c:1)",
		"2026-12-23T00:30:02 [SOURCE_CAPTURE  ]E:  boom [1020403]  (x.c:2)")
	cw.add("dms-prod-01", "dms-task-BBB", at, "2026-12-23T00:30:03 [TARGET_APPLY    ]W:  slow")
	dms := api.LogSource{Name: "dms", Env: api.EnvProd, Kind: api.LogKindCloudWatch, Format: logparse.FormatDMSTask,
		HostFrom: `^(?P<host>.+)$`, HostBy: api.LogHostByGroup,
		Location: api.LogLocation{Region: "r", Endpoint: url, Groups: []string{"dms-prod-01"}, StreamPrefix: "dms-task-"}}
	r = co.m.CheckSource(context.Background(), api.LogSourceCheckParams{Source: dms})
	if !r.OK || len(r.Streams) != 1 || r.Streams[0].Rows != 3 || r.Streams[0].ParseFailed != 0 {
		t.Fatalf("dms check: %+v", r)
	}
	streams := map[string]bool{}
	for _, sm := range r.Streams[0].Sample {
		if sm.Host != "dms-prod-01" {
			t.Errorf("dms host %+v", sm)
		}
		streams[sm.Attrs["log_stream"]] = true
		if sm.Attrs["log_stream"] == "dms-task-AAA" && sm.Level == "error" && sm.Text != "boom" {
			t.Errorf("dms error row %+v", sm)
		}
	}
	if !streams["dms-task-AAA"] || !streams["dms-task-BBB"] {
		t.Errorf("dms streams %+v", r.Streams[0].Sample)
	}

	gone := api.LogSource{Name: "gone", Env: api.EnvProd, Kind: api.LogKindCloudWatch, Format: logparse.FormatText, HostFrom: `(?P<host>.+)`,
		Location: api.LogLocation{Region: "r", Endpoint: "http://127.0.0.1:1", GroupPrefix: "/x/"}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r = co.m.CheckSource(ctx, api.LogSourceCheckParams{Source: gone})
	if r.OK || !strings.HasPrefix(r.Error, "discovery:") {
		t.Errorf("unreachable source passed: %+v", r)
	}
}

// TestRemoteSkipsLocalWindows: a Windows server whose dba-agent reads ERRORLOG and the event
// log locally is skipped in its CloudWatch upload (docs/windows-mssql.md 7.5, LA13); a kind it
// does not read locally (SQLAGENT.OUT here) is still collected.
func TestRemoteSkipsLocalWindows(t *testing.T) {
	cw, url := newFakeCW(t)
	at := t0.Add(-30 * time.Minute)
	cw.add("/aws/ec2/instance/win-db-02/error", "i-1", at, "2026-12-23 00:30:00.12 Server      Microsoft SQL Server 2022")
	cw.add("/aws/ec2/instance/win-db-02/system", "i-1", at,
		`<Event xmlns='http://schemas.microsoft.com/win/2004/08/events/event'><System><Provider Name='Disk'/><EventID>7</EventID><Level>2</Level><TimeCreated SystemTime='2026-12-23T00:30:03Z'/><EventRecordID>5</EventRecordID><Channel>System</Channel><Computer>WIN</Computer></System></Event>`)
	cw.add("/aws/ec2/instance/win-db-02/agent", "i-1", at, "2026-12-23 00:30:00 - ? [100] Microsoft SQLServerAgent version 16")
	plan := api.LogPlan{Env: api.EnvProd, Hostname: "ctl-01", BackfillHours: 2, Sink: api.LogSink{Kind: api.LogSinkRelay},
		Remote: &api.LogRemotePlan{
			Sources: []api.LogSource{{Name: "ec2-cw", Env: api.EnvProd, Kind: api.LogKindEC2, Location: api.LogLocation{Region: "r", Endpoint: url},
				SkipManaged: true, CollectorID: "a-coll", Enabled: true}},
			Managed: []api.LogManagedHost{{Hostname: "win-db-02", Env: api.EnvProd, Engines: []string{"mssql"},
				Sources: []string{api.LogSrcMSSQLError, api.LogSrcEventLog}}},
			DatabasePrefix: "dba_logs"}}
	co := newCollector(t, t.TempDir(), newClock(t0), remoteDeps{cw: defaultCW}, plan)
	defer co.stop()
	for key, want := range map[string]string{
		"ec2:ec2-cw/win-db-02/error":  api.LogStateSkipped,
		"ec2:ec2-cw/win-db-02/system": api.LogStateSkipped,
	} {
		if s := co.statusOf(t, key); s.State != want {
			t.Errorf("%s: %s %s", key, s.State, s.Error)
		}
	}
	if s := co.statusOf(t, "ec2:ec2-cw/win-db-02/agent"); s.State == api.LogStateSkipped {
		t.Errorf("SQLAGENT.OUT is not read locally here: %+v", s)
	}
}

// TestLogSourceBrowse: the collector lists log groups, the streams of a group (newest first) and
// the S3 prefixes and objects under a prefix, reading no log lines (9 ②).
func TestLogSourceBrowse(t *testing.T) {
	cw, url := newFakeCW(t)
	cw.add("dms-prod-01", "dms-task-AAA", t0.Add(-2*time.Hour), "x")
	cw.add("dms-prod-01", "dms-task-BBB", t0.Add(-time.Hour), "y")
	cw.add("dms-prod-02", "dms-task-CCC", t0, "z")
	cw.add("/aws/rds/instance/a/error", "a", t0, "w")
	s3 := s3test.New(t)
	s3.Put("bk", "logs/h1/a.log", []byte("a"), t0)
	s3.Put("bk", "logs/h2/b.log", []byte("b"), t0)
	s3.Put("bk", "logs/top.log", []byte("top"), t0)

	clock := newClock(t0)
	deps := remoteDeps{cw: defaultCW, s3: func(ctx context.Context, cfg s3store.Config) (s3API, error) {
		return s3store.New(ctx, cfg, s3store.WithKeys("test", "test"))
	}}
	co := newCollector(t, t.TempDir(), clock, deps, api.LogPlan{Env: api.EnvProd, Hostname: "ctl-01"})
	ctx := context.Background()

	g := co.m.Browse(ctx, api.LogBrowseRequest{Env: api.EnvProd, Kind: api.LogKindCloudWatch,
		Location: api.LogLocation{Region: "r", Endpoint: url, GroupPrefix: "dms-"}})
	if g.Error != "" || len(g.Groups) != 2 || g.Groups[0].Name != "dms-prod-01" || g.Groups[1].Name != "dms-prod-02" {
		t.Fatalf("groups %+v", g) // two pages of the fake: the browse follows nextToken
	}
	pt := co.m.Browse(ctx, api.LogBrowseRequest{Env: api.EnvProd, Kind: api.LogKindCloudWatch, Pattern: "prod-02",
		Location: api.LogLocation{Region: "r", Endpoint: url}})
	if pt.Error != "" || len(pt.Groups) != 1 || pt.Groups[0].Name != "dms-prod-02" {
		t.Fatalf("groups by pattern %+v", pt) // the form searches as one types when the list was cut
	}
	st := co.m.Browse(ctx, api.LogBrowseRequest{Env: api.EnvProd, Kind: api.LogKindCloudWatch, Group: "dms-prod-01",
		Location: api.LogLocation{Region: "r", Endpoint: url, StreamPrefix: "dms-task-"}})
	if st.Error != "" || len(st.Streams) != 2 || st.Streams[0].Name != "dms-task-BBB" || st.Streams[0].Last == nil {
		t.Fatalf("streams %+v", st) // newest first even under a prefix
	}
	b := co.m.Browse(ctx, api.LogBrowseRequest{Env: api.EnvProd, Kind: api.LogKindS3,
		Location: api.LogLocation{Region: "us-east-1", Endpoint: s3.URL, Bucket: "bk", Prefix: "logs/"}})
	if b.Error != "" || len(b.Prefixes) != 2 || b.Prefixes[0] != "logs/h1/" || len(b.Objects) != 1 || b.Objects[0].Name != "logs/top.log" ||
		b.Objects[0].Bytes != 3 {
		t.Fatalf("s3 %+v", b)
	}
	bad := co.m.Browse(ctx, api.LogBrowseRequest{Env: api.EnvProd, Kind: api.LogKindCloudWatch,
		Location: api.LogLocation{Region: "r", Endpoint: "http://127.0.0.1:1"}})
	if bad.Error == "" {
		t.Errorf("an unreachable endpoint: %+v", bad)
	}
	if n := co.c.sink.count(); n != 0 {
		t.Errorf("browse sent %d rows", n)
	}
}
