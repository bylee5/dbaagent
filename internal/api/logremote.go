package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Remote log sources (docs/log-collection.md 3.4-3.6, 7): read by the collector agent.

// Kinds of remote source (3.6).
const (
	LogKindS3         = "s3"
	LogKindCloudWatch = "cloudwatch"
	LogKindRDS        = "rds"
	LogKindEC2        = "ec2"
	LogKindUpload     = "upload"
)

// LogKinds lists the kinds in display order.
// Default read intervals when interval_sec is 0 (not real time): CloudWatch-based kinds
// (cloudwatch, rds, ec2) every 30s, S3-based kinds (s3, upload) every 60s.
const (
	LogDefaultIntervalCW = 30
	LogDefaultIntervalS3 = 60
)

// LogReadInterval is the source's read interval in seconds and whether it is the default.
func LogReadInterval(kind string, sec int) (int, bool) {
	if sec > 0 {
		return sec, false
	}
	if kind == LogKindS3 || kind == LogKindUpload {
		return LogDefaultIntervalS3, true
	}
	return LogDefaultIntervalCW, true
}

// LogDefaultRegion is the region the web form and dbactl fill in when none is given.
const LogDefaultRegion = "ap-northeast-2"

var LogKinds = []string{LogKindRDS, LogKindEC2, LogKindUpload, LogKindS3, LogKindCloudWatch}

// logKindPrefix is the prefix of the status and row source names of a kind.
var logKindPrefix = map[string]string{LogKindS3: "s3", LogKindCloudWatch: "cw", LogKindRDS: "rds", LogKindEC2: "ec2",
	LogKindUpload: "upload"}

// LogHostByGroup: host_from reads the log group name of a cloudwatch source.
const LogHostByGroup = "group"

// More states of remote sources (4.7).
const (
	LogStateAbsent   = "absent"   // the export is off: nothing to read, no alert (LA18)
	LogStateUnmapped = "unmapped" // an EC2 host with no env or engine: not read (3.5.1)
	LogStateSkipped  = "skipped"  // read locally by its dba-agent (skip_managed, LA13)
)

// Remote formats a source may name (3.6). The remote parsers are in internal/logparse.
var LogRemoteFormats = []string{"mysql_error", "mysql_slow", "mysql_general", "mysql_audit", "mongod", "postgresql",
	"mssql_error", "mssql_agent", "mssql_audit", "syslog", "windows_event_xml", "text", "dms_task"}

// Engines of remote servers.
const (
	EnginePostgreSQL = "postgresql"
	EngineMSSQL      = "mssql"
)

// LogRemoteEngines are the engines a host map entry may name.
var LogRemoteEngines = []string{EngineMySQL, EngineMongoDB, EnginePostgreSQL, EngineMSSQL}

// LogLocation is where a remote source reads (3.6). Unused fields stay empty.
type LogLocation struct {
	Region string `json:"region,omitempty"`
	// Endpoint is an S3-compatible endpoint, or the AWS API endpoint for tests. Empty means AWS.
	Endpoint string `json:"endpoint,omitempty"`
	// Bucket and Prefix: s3; upload (empty bucket: the collector's backup.bucket).
	Bucket string `json:"bucket,omitempty"`
	Prefix string `json:"prefix,omitempty"`
	// Groups or GroupPrefix, and StreamPrefix: cloudwatch.
	Groups       []string `json:"groups,omitempty"`
	GroupPrefix  string   `json:"group_prefix,omitempty"`
	StreamPrefix string   `json:"stream_prefix,omitempty"`
	// Engines limits an rds source (mysql, postgresql, mssql); empty means all.
	Engines []string `json:"engines,omitempty"`
	// Types adds or changes {type} aliases of an ec2 source: type → format (3.5.1).
	Types map[string]string `json:"types,omitempty"`
	// IntervalSec is the read interval: cloudwatch 10-600 (default 30), S3 30-3600 (default 60).
	IntervalSec int `json:"interval_sec,omitempty"`
	// MSSQLAuditUser is the read-only login of RDS MSSQL audit (LA31); its password is the vault
	// secret mssql.<source>. Empty: audit is not read.
	MSSQLAuditUser string `json:"mssql_audit_user,omitempty"`
}

// LogSource is one registered remote source (log_sources, 5.2).
type LogSource struct {
	Name     string      `json:"name"`
	Env      Env         `json:"env"`
	Kind     string      `json:"kind"`
	Location LogLocation `json:"location"`
	Format   string      `json:"format,omitempty"`   // s3, cloudwatch
	Variant  string      `json:"variant,omitempty"`  // rds: RDS times and headers
	Encoding string      `json:"encoding,omitempty"` // S3 files without a BOM; default utf-8
	// HostFrom is a regexp with a named group host, over the key (s3) or the stream name
	// (cloudwatch). Other kinds find the host themselves.
	HostFrom string `json:"host_from,omitempty"`
	// HostBy says what host_from reads: empty, the key (s3) or the log stream name (cloudwatch);
	// "group", the log group name (cloudwatch: one host a group, such as a DMS replication
	// instance, with the stream name in attrs.log_stream).
	HostBy      string     `json:"host_by,omitempty"`
	SkipManaged bool       `json:"skip_managed"`
	CollectorID string     `json:"collector_id,omitempty"`
	Collector   string     `json:"collector,omitempty"` // hostname of CollectorID, for display
	StartAt     *time.Time `json:"start_at,omitempty"`  // nothing older is read
	Enabled     bool       `json:"enabled"`
	Note        string     `json:"note,omitempty"`
	UpdatedBy   string     `json:"updated_by,omitempty"`
	UpdatedAt   time.Time  `json:"updated_at,omitempty"`
}

var logSourceName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// Validate checks a source someone sent.
func (s LogSource) Validate() error {
	if !logSourceName.MatchString(s.Name) {
		return fmt.Errorf("name %q: lower-case letters, digits, . _ -, at most 63", s.Name)
	}
	if !s.Env.Valid() {
		return fmt.Errorf("env %q", s.Env)
	}
	l := s.Location
	if l.Endpoint != "" && !strings.HasPrefix(l.Endpoint, "https://") && !strings.HasPrefix(l.Endpoint, "http://") {
		return fmt.Errorf("endpoint %q must be an http(s) URL", l.Endpoint)
	}
	if strings.HasPrefix(l.Endpoint, "http://") && !loopbackURL(l.Endpoint) {
		return errors.New("endpoint: https unless loopback")
	}
	switch s.Kind {
	case LogKindS3:
		if l.Bucket == "" || l.Region == "" {
			return errors.New("s3: bucket and region are required")
		}
	case LogKindCloudWatch:
		if l.Region == "" || (len(l.Groups) == 0) == (l.GroupPrefix == "") {
			return errors.New("cloudwatch: region and either groups or group_prefix are required")
		}
	case LogKindRDS, LogKindEC2:
		if l.Region == "" {
			return fmt.Errorf("%s: region is required", s.Kind)
		}
	case LogKindUpload:
	default:
		return fmt.Errorf("kind %q: one of %v", s.Kind, LogKinds)
	}
	if s.Kind == LogKindS3 || s.Kind == LogKindCloudWatch {
		if !slices.Contains(LogRemoteFormats, s.Format) {
			return fmt.Errorf("format %q: one of %v", s.Format, LogRemoteFormats)
		}
		re, err := regexp.Compile(s.HostFrom)
		if err != nil || !slices.Contains(re.SubexpNames(), "host") {
			return fmt.Errorf("host_from %q: a regexp with (?P<host>…)", s.HostFrom)
		}
		if s.HostBy != "" && (s.Kind != LogKindCloudWatch || s.HostBy != LogHostByGroup) {
			return fmt.Errorf("host_by %q: empty, or %q for cloudwatch", s.HostBy, LogHostByGroup)
		}
	} else if s.Format != "" || s.HostFrom != "" || s.HostBy != "" {
		return fmt.Errorf("%s: format and host_from are found per server, not set", s.Kind)
	}
	for _, e := range l.Engines {
		if s.Kind != LogKindRDS || !slices.Contains([]string{EngineMySQL, EnginePostgreSQL, EngineMSSQL}, e) {
			return fmt.Errorf("engines: rds only, of mysql, postgresql, mssql")
		}
	}
	for t, f := range l.Types {
		if s.Kind != LogKindEC2 || t == "" || !slices.Contains(LogRemoteFormats, f) {
			return fmt.Errorf("types: ec2 only, type → one of %v", LogRemoteFormats)
		}
	}
	if l.MSSQLAuditUser != "" && s.Kind != LogKindRDS {
		return errors.New("mssql_audit_user: rds only")
	}
	switch s.Encoding {
	case "", "utf-8", "utf-16le", "utf-16be":
	default:
		return fmt.Errorf("encoding %q: utf-8, utf-16le or utf-16be", s.Encoding)
	}
	if s.Variant != "" && s.Variant != "rds" {
		return fmt.Errorf("variant %q: empty or rds", s.Variant)
	}
	if n := l.IntervalSec; n != 0 {
		lo, hi := 30, 3600
		if s.Kind == LogKindCloudWatch || s.Kind == LogKindRDS || s.Kind == LogKindEC2 {
			lo, hi = 10, 600
		}
		if n < lo || n > hi {
			return fmt.Errorf("interval_sec: %d to %d", lo, hi)
		}
	}
	if s.Enabled && s.CollectorID == "" {
		return errors.New("an enabled source needs a collector")
	}
	return nil
}

func loopbackURL(u string) bool {
	h := strings.TrimPrefix(u, "http://")
	h, _, _ = strings.Cut(h, "/")
	if i := strings.LastIndexByte(h, ':'); i >= 0 && !strings.HasSuffix(h, "]") {
		h = h[:i]
	}
	return h == "localhost" || h == "[::1]" || strings.HasPrefix(h, "127.")
}

// LogSourceKey is the status name of one stream of a remote source: "<kind prefix>:<source>",
// with the parts (server, type) after slashes. Row source names leave the server out.
func LogSourceKey(kind, name string, parts ...string) string {
	return strings.Join(append([]string{logKindPrefix[kind] + ":" + name}, parts...), "/")
}

// LogRemoteSourceOf returns the registered source name of a status or row source name.
func LogRemoteSourceOf(src string) (kind, name string, ok bool) {
	p, rest, found := strings.Cut(src, ":")
	if !found {
		return "", "", false
	}
	for k, kp := range logKindPrefix {
		if kp == p {
			name, _, _ = strings.Cut(rest, "/")
			return k, name, logSourceName.MatchString(name)
		}
	}
	return "", "", false
}

// LogHostMap gives an EC2 server without dba-agent its env and engine (log_host_map, 3.5.1).
type LogHostMap struct {
	Hostname  string    `json:"hostname"`
	Env       Env       `json:"env"`
	Engine    string    `json:"engine"`
	PGPrefix  string    `json:"pg_prefix,omitempty"` // log_line_prefix when not the default
	Encoding  string    `json:"encoding,omitempty"`  // S3 files without a BOM
	UpdatedBy string    `json:"updated_by,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

var logHostname = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,252}$`)

// Validate checks an entry someone sent. Hostnames are lower case (3.5.1).
func (m LogHostMap) Validate() error {
	if !logHostname.MatchString(m.Hostname) {
		return fmt.Errorf("hostname %q: lower case", m.Hostname)
	}
	if !m.Env.Valid() {
		return fmt.Errorf("env %q", m.Env)
	}
	if !slices.Contains(LogRemoteEngines, m.Engine) {
		return fmt.Errorf("engine %q: one of %v", m.Engine, LogRemoteEngines)
	}
	if m.PGPrefix != "" && m.Engine != EnginePostgreSQL {
		return errors.New("pg_prefix: postgresql only")
	}
	switch m.Encoding {
	case "", "utf-8", "utf-16le", "utf-16be":
	default:
		return fmt.Errorf("encoding %q", m.Encoding)
	}
	return nil
}

// LogCollector marks an agent as a collector (7.3): new sources go to it by default.
type LogCollector struct {
	AgentID   string    `json:"agent_id"`
	Hostname  string    `json:"hostname"`
	UpdatedBy string    `json:"updated_by,omitempty"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// LogManagedHost is a registered server, for skip_managed and host mapping (3.5.1).
type LogManagedHost struct {
	Hostname string   `json:"hostname"`
	Env      Env      `json:"env"`
	Engines  []string `json:"engines,omitempty"`
	Sources  []string `json:"sources,omitempty"` // local sources on (empty when the policy is off)
}

// LogRemotePlan is the part of a plan only a collector gets.
type LogRemotePlan struct {
	Sources []LogSource `json:"sources"`
	// Cursors are the stored positions by status name, so another collector goes on (7.3).
	Cursors map[string]json.RawMessage `json:"cursors,omitempty"`
	Managed []LogManagedHost           `json:"managed,omitempty"`
	HostMap []LogHostMap               `json:"host_map,omitempty"`
	// Secrets are the MSSQL audit passwords by source name (LA31); kept in memory.
	Secrets map[string]string `json:"secrets,omitempty"`
	// DatabasePrefix names the database of a row's env for a direct collector: <prefix>_<env>.
	DatabasePrefix string `json:"database_prefix,omitempty"`
}

// LogCursor is one stored position of a remote stream (log_cursors).
type LogCursor struct {
	Source    string          `json:"source"`
	AgentID   string          `json:"agent_id"`
	Cursor    json.RawMessage `json:"cursor"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// LogSourceCheckParams are the params of a log_source_check job (7.4): the collector finds the
// source's streams and reads a little of each without sending anything.
type LogSourceCheckParams struct {
	Source  LogSource        `json:"source"`
	Managed []LogManagedHost `json:"managed,omitempty"`
	HostMap []LogHostMap     `json:"host_map,omitempty"`
}

// LogSourceCheckStream is what the check found for one stream.
type LogSourceCheckStream struct {
	Source      string `json:"source"`
	State       string `json:"state"` // ok, failing, absent, unmapped, skipped, waiting
	Error       string `json:"error,omitempty"`
	Rows        int64  `json:"rows"`         // rows the sample made
	ParseFailed int64  `json:"parse_failed"` // records the parser did not understand
	// Sample is the first rows the sample made, cut short, so a person sees how lines are split
	// (the web form shows them before the source is saved).
	Sample []LogSampleRow `json:"sample,omitempty"`
}

// LogSampleRow is one row of a check's sample: the columns a person needs to judge the format.
type LogSampleRow struct {
	Table string `json:"table"`
	TS    string `json:"ts,omitempty"`
	Host  string `json:"host,omitempty"`
	Level string `json:"level,omitempty"`
	Text  string `json:"text,omitempty"` // message, query or statement, at most 300 characters
	// Attrs are the row's attrs (log_stream, parse: failed …).
	Attrs map[string]string `json:"attrs,omitempty"`
}

// LogSourceCheckResult is the result of a log_source_check job.
type LogSourceCheckResult struct {
	OK      bool                   `json:"ok"`
	Error   string                 `json:"error,omitempty"` // discovery failed
	Streams []LogSourceCheckStream `json:"streams"`
	More    int                    `json:"more,omitempty"` // streams found but not sampled
}

// JobLogSourceCheck is the job type of a source check; only POST /v1/log-sources/check makes it.
const JobLogSourceCheck = "log_source_check"

// JobLogSourceBrowse is the job type that lists what is at a place before a source is made
// there (docs/log-collection.md 9 ②); only POST /v1/log-sources/browse makes it.
const JobLogSourceBrowse = "log_source_browse"

// LogBrowseRequest asks a collector what is at a place: CloudWatch log groups (under
// location.group_prefix), the log streams of one group, or the S3 "directories" and objects
// under a prefix. It is also the job's params.
type LogBrowseRequest struct {
	Env      Env         `json:"env"`
	Kind     string      `json:"kind"`     // s3 or cloudwatch
	Location LogLocation `json:"location"` // region, endpoint; s3 bucket, prefix; cloudwatch group_prefix, stream_prefix
	// Group: cloudwatch, list this group's streams instead of the groups.
	Group string `json:"group,omitempty"`
	// Pattern: cloudwatch groups whose name holds this text (case-sensitive, CloudWatch's
	// logGroupNamePattern); not with location.group_prefix.
	Pattern   string `json:"pattern,omitempty"`
	Collector string `json:"collector,omitempty"` // hostname; empty means the only collector
}

// Validate checks a browse request someone sent.
func (b LogBrowseRequest) Validate() error {
	if !b.Env.Valid() {
		return fmt.Errorf("env %q", b.Env)
	}
	l := b.Location
	if l.Region == "" {
		return errors.New("region is required")
	}
	if l.Endpoint != "" && !strings.HasPrefix(l.Endpoint, "https://") && !loopbackURL(l.Endpoint) {
		return errors.New("endpoint: https unless loopback")
	}
	switch b.Kind {
	case LogKindS3:
		if l.Bucket == "" {
			return errors.New("s3: bucket is required (bucket lists are not read)")
		}
		if b.Group != "" {
			return errors.New("group: cloudwatch only")
		}
	case LogKindCloudWatch:
		if b.Pattern != "" && l.GroupPrefix != "" {
			return errors.New("pattern or group_prefix, not both")
		}
	default:
		return fmt.Errorf("kind %q: s3 or cloudwatch", b.Kind)
	}
	if b.Pattern != "" && (b.Kind != LogKindCloudWatch || b.Group != "") {
		return errors.New("pattern: cloudwatch log groups only")
	}
	return nil
}

// LogBrowseItem is one log group, log stream or S3 object found.
type LogBrowseItem struct {
	Name  string     `json:"name"`
	Bytes int64      `json:"bytes,omitempty"` // stored bytes (group), size (object)
	Last  *time.Time `json:"last,omitempty"`  // last event (stream), last modified (object)
}

// LogBrowseResult is what the collector found; More says a list was cut short.
type LogBrowseResult struct {
	Groups   []LogBrowseItem `json:"groups,omitempty"`
	Streams  []LogBrowseItem `json:"streams,omitempty"` // newest first, or by name under a stream prefix
	Prefixes []string        `json:"prefixes,omitempty"`
	Objects  []LogBrowseItem `json:"objects,omitempty"`
	More     bool            `json:"more,omitempty"`
	Error    string          `json:"error,omitempty"`
}
