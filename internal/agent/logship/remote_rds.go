package logship

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"
	_ "github.com/microsoft/go-mssqldb" // RDS MSSQL audit (LA31)

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// rdsAPI is the part of the RDS API discovery calls (3.4, IAM 7.4).
type rdsAPI interface {
	DescribeDBInstances(ctx context.Context, in *rds.DescribeDBInstancesInput, opts ...func(*rds.Options)) (*rds.DescribeDBInstancesOutput, error)
	DescribeDBParameters(ctx context.Context, in *rds.DescribeDBParametersInput, opts ...func(*rds.Options)) (*rds.DescribeDBParametersOutput, error)
	DescribeOptionGroups(ctx context.Context, in *rds.DescribeOptionGroupsInput, opts ...func(*rds.Options)) (*rds.DescribeOptionGroupsOutput, error)
}

func defaultRDS(cfg aws.Config, endpoint string) rdsAPI {
	return rds.NewFromConfig(cfg, func(o *rds.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
	})
}

// rdsTypes are the log types of each engine and their format (3.4.2).
var rdsTypes = map[string][][2]string{
	api.EngineMySQL: {{"error", logparse.FormatMySQLError}, {"slowquery", logparse.FormatMySQLSlow},
		{"general", logparse.FormatMySQLGeneral}, {"audit", logparse.FormatMySQLAudit}},
	api.EnginePostgreSQL: {{"postgresql", logparse.FormatPostgreSQL}, {"upgrade", logparse.FormatText}},
	api.EngineMSSQL:      {{"error", logparse.FormatMSSQLError}, {"agent", logparse.FormatMSSQLAgent}},
}

// rdsEngine maps the RDS engine name to ours; "" for engines not read.
func rdsEngine(e string) string {
	switch {
	case e == "mysql" || e == "aurora-mysql" || e == "aurora":
		return api.EngineMySQL
	case e == "postgres" || e == "aurora-postgresql":
		return api.EnginePostgreSQL
	case strings.HasPrefix(e, "sqlserver-"):
		return api.EngineMSSQL
	}
	return ""
}

// discoverRDS lists the instances, builds each one's CloudWatch groups by the path rule (3.4.1),
// and reads those that exist; the others are absent (LA18).
func (r *sourceRunner) discoverRDS(ctx context.Context) (map[string]*stream, error) {
	cfg, err := r.awsConfig(ctx)
	if err != nil {
		return nil, err
	}
	rc := r.rm.deps.rds(cfg, r.src.Location.Endpoint)
	cw := r.rm.deps.cw(cfg, r.src.Location.Endpoint)
	var insts []rdstypes.DBInstance
	in := &rds.DescribeDBInstancesInput{}
	for {
		page, err := rc.DescribeDBInstances(ctx, in)
		if err != nil {
			return nil, err
		}
		insts = append(insts, page.DBInstances...)
		if aws.ToString(page.Marker) == "" {
			break
		}
		in.Marker = page.Marker
	}
	groups, err := r.listGroups(ctx, cw, "/aws/rds/")
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for _, g := range groups {
		have[g] = true
	}
	prefixes := map[string]string{} // parameter group → log_line_prefix
	out := map[string]*stream{}
	for _, inst := range insts {
		id := aws.ToString(inst.DBInstanceIdentifier)
		engine := rdsEngine(aws.ToString(inst.Engine))
		if engine == "" || id == "" || (len(r.src.Location.Engines) > 0 && !contains(r.src.Location.Engines, engine)) {
			continue
		}
		env := r.src.Env
		for _, t := range inst.TagList {
			if aws.ToString(t.Key) == "env" && api.Env(aws.ToString(t.Value)).Valid() {
				env = api.Env(aws.ToString(t.Value))
			}
		}
		cluster := aws.ToString(inst.DBClusterIdentifier)
		service := "rds"
		if strings.HasPrefix(aws.ToString(inst.Engine), "aurora") {
			service = "aurora"
		}
		attrs := map[string]string{"rds_instance": id, "service": service}
		if cluster != "" {
			attrs["cluster"] = cluster
		}
		pgPrefix := ""
		if engine == api.EnginePostgreSQL && len(inst.DBParameterGroups) > 0 {
			pg := aws.ToString(inst.DBParameterGroups[0].DBParameterGroupName)
			if p, ok := prefixes[pg]; ok {
				pgPrefix = p
			} else {
				pgPrefix = r.logLinePrefix(ctx, rc, pg)
				prefixes[pg] = pgPrefix
			}
		}
		for _, tf := range rdsTypes[engine] {
			typ, format := tf[0], tf[1]
			key := api.LogSourceKey(api.LogKindRDS, r.src.Name, id, typ)
			group, prefix := "/aws/rds/instance/"+id+"/"+typ, ""
			if cluster != "" && service == "aurora" {
				group, prefix = "/aws/rds/cluster/"+cluster+"/"+typ, id
			}
			if !have[group] {
				out[key] = r.reportOnly(key, env, api.LogStateAbsent, "no log group "+group+" (export off)")
				continue
			}
			name := api.LogSourceKey(api.LogKindRDS, r.src.Name, typ)
			p, err := parserFor(env, id, engine, name, format, pgPrefix, false, attrs)
			if err != nil {
				out[key] = r.reportOnly(key, env, api.LogStateStopped, err.Error())
				continue
			}
			cr := newCWReader(r, cw, group, prefix, format, func(string) logparse.Parser { return p })
			st := r.newStream(key, env, cr.parser, r.interval(cwDefaultEvery), cr.round)
			st.idleMax = cwIdleMax
			st.sig = fmt.Sprint(group, prefix, env, pgPrefix)
			out[key] = st
		}
		if engine == api.EngineMSSQL {
			key, st := r.mssqlAuditStream(ctx, rc, inst, id, env, attrs)
			out[key] = st
		}
	}
	return out, nil
}

// logLinePrefix reads log_line_prefix from a parameter group (LA29); "" means the RDS default.
func (r *sourceRunner) logLinePrefix(ctx context.Context, rc rdsAPI, group string) string {
	in := &rds.DescribeDBParametersInput{DBParameterGroupName: aws.String(group)}
	for {
		page, err := rc.DescribeDBParameters(ctx, in)
		if err != nil {
			r.rm.log.Warn("log: log_line_prefix not read, using the RDS default", "group", group, "err", err)
			return ""
		}
		for _, p := range page.Parameters {
			if aws.ToString(p.ParameterName) == "log_line_prefix" {
				return aws.ToString(p.ParameterValue)
			}
		}
		if aws.ToString(page.Marker) == "" {
			return ""
		}
		in.Marker = page.Marker
	}
}

// ---------- RDS MSSQL audit through SQL (LA31) ----------

// auditQuerier reads audit rows newer than since from an RDS SQL Server, as JSON objects in the
// shape logparse's mssql_audit parser reads.
type auditQuerier func(ctx context.Context, host string, port int, user, password string, since time.Time, limit int) ([]string, error)

const mssqlAuditQuery = `SELECT TOP (@p2)
  CONVERT(varchar(27), event_time, 121) AS event_time, RTRIM(action_id) AS action_id, succeeded, session_id,
  server_principal_name, database_name, object_name, statement, client_ip, application_name, sequence_number
FROM msdb.dbo.rds_fn_get_audit_file('D:\rdsdbdata\SQLAudit\*.sqlaudit', default, default)
WHERE event_time >= @p1
ORDER BY event_time, session_id, sequence_number`

// sqlAudit is the default auditQuerier. The server's certificate is checked against the system
// trust store: the RDS CA bundle must be installed there (7.4).
func sqlAudit(ctx context.Context, host string, port int, user, password string, since time.Time, limit int) ([]string, error) {
	u := &url.URL{Scheme: "sqlserver", User: url.UserPassword(user, password), Host: net.JoinHostPort(host, strconv.Itoa(port)),
		RawQuery: url.Values{"database": {"master"}, "encrypt": {"true"}, "app name": {"dba-agent"},
			"dial timeout": {"10"}, "connection timeout": {"30"}}.Encode()}
	db, err := sql.Open("sqlserver", u.String())
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, mssqlAuditQuery, since.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var a struct {
			EventTime   string `json:"event_time"`
			ActionID    string `json:"action_id"`
			Succeeded   bool   `json:"succeeded"`
			SessionID   int64  `json:"session_id"`
			Principal   string `json:"server_principal_name"`
			Database    string `json:"database_name"`
			Object      string `json:"object_name"`
			Statement   string `json:"statement"`
			ClientIP    string `json:"client_ip"`
			Application string `json:"application_name"`
			Seq         int64  `json:"sequence_number"`
		}
		var db, obj, stmt, ip, app, pr sql.NullString
		if err := rows.Scan(&a.EventTime, &a.ActionID, &a.Succeeded, &a.SessionID, &pr, &db, &obj, &stmt, &ip, &app, &a.Seq); err != nil {
			return nil, err
		}
		a.Principal, a.Database, a.Object, a.Statement, a.ClientIP, a.Application = pr.String, db.String, obj.String, stmt.String, ip.String, app.String
		b, _ := json.Marshal(a)
		out = append(out, string(b))
	}
	return out, rows.Err()
}

// mssqlAuditStream is the audit stream of an RDS SQL Server: read when the option group has
// SQLSERVER_AUDIT and the source has a login with its password in the vault.
func (r *sourceRunner) mssqlAuditStream(ctx context.Context, rc rdsAPI, inst rdstypes.DBInstance, id string, env api.Env,
	attrs map[string]string) (string, *stream) {
	key := api.LogSourceKey(api.LogKindRDS, r.src.Name, id, "audit")
	audit := false
	for _, og := range inst.OptionGroupMemberships {
		out, err := rc.DescribeOptionGroups(ctx, &rds.DescribeOptionGroupsInput{OptionGroupName: og.OptionGroupName})
		if err != nil {
			return key, r.reportOnly(key, env, api.LogStateFailing, "option group: "+err.Error())
		}
		for _, g := range out.OptionGroupsList {
			for _, o := range g.Options {
				if aws.ToString(o.OptionName) == "SQLSERVER_AUDIT" {
					audit = true
				}
			}
		}
	}
	switch {
	case !audit:
		return key, r.reportOnly(key, env, api.LogStateAbsent, "no SQLSERVER_AUDIT in the option group")
	case r.src.Location.MSSQLAuditUser == "":
		return key, r.reportOnly(key, env, api.LogStateAbsent, "the source has no mssql_audit_user")
	case inst.Endpoint == nil:
		return key, r.reportOnly(key, env, api.LogStateWaiting, "the instance has no endpoint yet")
	}
	name := api.LogSourceKey(api.LogKindRDS, r.src.Name, "audit")
	p, err := parserFor(env, id, api.EngineMSSQL, name, logparse.FormatMSSQLAudit, "", false, attrs)
	if err != nil {
		return key, r.reportOnly(key, env, api.LogStateStopped, err.Error())
	}
	host, port := aws.ToString(inst.Endpoint.Address), int(aws.ToInt32(inst.Endpoint.Port))
	ar := &auditReader{r: r, host: host, port: port}
	st := r.newStream(key, env, p, r.interval(cwDefaultEvery), ar.round)
	st.sig = fmt.Sprint(host, port, env)
	return key, st
}

// auditCursor is the event_time of the newest audit row sent (LA31).
type auditCursor struct {
	EventTime string `json:"event_time"`
}

type auditReader struct {
	r    *sourceRunner
	host string
	port int
}

const auditBatch = 5000

func (ar *auditReader) round(ctx context.Context, st *stream) (bool, error) {
	r := ar.r
	pw := r.rm.secret(r.src.Name)
	if pw == "" {
		st.ship.setState(api.LogStateWaiting, "no password: dbactl log secret set mssql."+r.src.Name)
		return true, nil
	}
	now := r.rm.m.o.now()
	var cur auditCursor
	if b := st.getCursor(); len(b) > 0 {
		_ = jsonUnmarshal(b, &cur)
	}
	since := r.startTime()
	if cur.EventTime != "" {
		if t, err := time.Parse("2006-01-02 15:04:05.9999999", cur.EventTime); err == nil {
			since = t
		}
	}
	q := r.rm.deps.mssql
	if q == nil {
		q = sqlAudit
	}
	rows, err := q(ctx, ar.host, ar.port, r.src.Location.MSSQLAuditUser, pw, since, auditBatch)
	if err != nil {
		return false, err
	}
	newest := cur.EventTime
	if newest == "" {
		newest = since.UTC().Format("2006-01-02 15:04:05.0000000")
	}
	start := newest
	for _, text := range rows {
		var head struct {
			EventTime string `json:"event_time"`
			SessionID int64  `json:"session_id"`
			Seq       int64  `json:"sequence_number"`
			Action    string `json:"action_id"`
		}
		_ = json.Unmarshal([]byte(text), &head)
		// rows at the position's own time come again (>=): row_id merges them (6.3)
		st.ship.add(ctx, logparse.Record{Key: fmt.Sprint(head.EventTime, ":", head.SessionID, ":", head.Seq, ":", head.Action),
			Text: text, Time: now})
		if head.EventTime > newest {
			newest = head.EventTime
		}
		if st.ship.full() {
			if err := st.ship.flush(ctx); err != nil {
				return false, err
			}
		}
	}
	if err := st.ship.flush(ctx); err != nil {
		return false, err
	}
	if newest != cur.EventTime {
		st.setCursor(auditCursor{EventTime: newest}, now)
	}
	return newest == start, nil
}
