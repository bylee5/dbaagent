package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// Restore plans (docs/backup-redesign.md 10): before a restore is created the controller checks
// what it can from the catalog and the inventories (the backup, its chain and copy, the target's
// engine and tools, the log coverage for PITR, the role). The agent checks the rest when the job
// runs (free space, an empty server for new-host).

const (
	checkOK    = "ok"
	checkWarn  = "warn"
	checkError = "error"
)

// handleRestorePlan: POST /v1/restores/plan.
func (s *Server) handleRestorePlan(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var req api.RestorePlanRequest
	if !readJSON(w, r, &req) {
		return
	}
	a, err := s.store.GetAgentByHostname(r.Context(), req.Hostname)
	if err != nil || !o.can(a.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "no agent registered for host "+req.Hostname)
		return
	}
	plan := s.restorePlan(r.Context(), o, a, req)
	writeJSON(w, http.StatusOK, plan)
}

// checkRestorePlan refuses a restore or restore_test job whose plan has an error, so every way
// of creating one (the restore page, dbactl restore run, dbactl job create) gets the same checks.
// params are the prepared ones (the backup and the copy filled in).
func (s *Server) checkRestorePlan(ctx context.Context, o operator, a api.Agent, typ string, params json.RawMessage) error {
	var req api.RestorePlanRequest
	switch typ {
	case policy.JobRestore:
		if err := json.Unmarshal(params, &req.Restore); err != nil {
			return fmt.Errorf("restore params: %w", err)
		}
	case policy.JobRestoreTest:
		var p api.RestoreTestParams
		if err := json.Unmarshal(params, &p); err != nil {
			return fmt.Errorf("restore_test params: %w", err)
		}
		req.Test = true
		req.Restore = api.RestoreParams{Engine: p.Engine, Mode: api.RestoreNewHost, BackupID: p.BackupID, SourceHost: p.SourceHost,
			SourceEnv: p.SourceEnv, Until: p.Until, Threads: p.Threads, Location: p.Location, Storage: p.Storage}
	default:
		return nil
	}
	req.Hostname = a.Hostname
	pl := s.restorePlan(ctx, o, a, req)
	if pl.OK {
		return nil
	}
	var errs []string
	for _, c := range pl.Checks {
		if c.Level == checkError {
			errs = append(errs, c.Name+": "+c.Message)
		}
	}
	return fmt.Errorf("restore checks failed (POST /v1/restores/plan): %s", strings.Join(errs, "; "))
}

func (s *Server) restorePlan(ctx context.Context, o operator, a api.Agent, req api.RestorePlanRequest) (pl api.RestorePlan) {
	p := req.Restore
	pl = api.RestorePlan{JobType: policy.JobRestore, Checks: []api.RestoreCheck{}}
	if req.Test {
		pl.JobType = policy.JobRestoreTest
	}
	add := func(name, level, format string, args ...any) {
		pl.Checks = append(pl.Checks, api.RestoreCheck{Name: name, Level: level, Message: fmt.Sprintf(format, args...)})
	}
	defer func() {
		pl.OK = true
		for _, c := range pl.Checks {
			if c.Level == checkError {
				pl.OK = false
			}
		}
	}()

	if p.SourceEnv == "" {
		p.SourceEnv = a.Env
	}
	if p.SourceHost == "" {
		p.SourceHost = a.Hostname
	}
	if !req.Test {
		// docs/masking.md 3: a job's params already carry the rules (prepareParams)
		mp := p
		var err error
		if len(mp.Mask) == 0 {
			err = s.prepareMask(ctx, a.Env, &mp)
		}
		switch {
		case err != nil:
			add("mask", checkError, "%s", strings.TrimPrefix(err.Error(), errMask.Error()+": "))
		case len(mp.Mask) > 0:
			add("mask", checkOK, "마스킹 규칙 %s(%d개)를 복구 뒤 적용", mp.MaskSet, len(mp.Mask))
		case mp.NoMask && p.SourceEnv == api.EnvProd && a.Env != api.EnvProd:
			add("mask", checkWarn, "prod DB백업을 마스킹 없이 %s 서버에 복구합니다(감사 기록)", a.Env)
		}
	}
	if req.Test {
		p.Mode = api.RestoreNewHost
	}
	// the backup
	b, err := s.store.GetBackup(ctx, p.BackupID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		add("backup", checkError, "DB백업 %s 이(가) 없습니다", p.BackupID)
		return pl
	case err != nil:
		add("backup", checkError, "%v", err)
		return pl
	case !o.can(b.Manifest.Env, api.RoleViewer):
		add("backup", checkError, "DB백업 %s 을(를) 볼 권한이 없습니다", p.BackupID)
		return pl
	}
	pl.Backup = &b
	m := b.Manifest
	p.Engine, p.SourceHost, p.SourceEnv = m.Engine, m.Hostname, m.Env
	switch {
	case b.Status != api.BackupOK:
		add("backup", checkError, "DB백업 상태가 %s 입니다", b.Status)
		return pl
	case !m.Consistent:
		add("backup", checkWarn, "일관성 없는 덤프입니다 (테이블마다 시점이 다르고 PITR 불가)")
	default:
		add("backup", checkOK, "%s %s %s DB백업 (%s, %s)", m.Hostname, m.Engine, m.KindOf(), m.MethodOf(), m.LevelOf())
	}

	// the copy
	c, err := restoreCopy(b, p.Location, p.Storage)
	if err != nil {
		add("copy", checkError, "%v", err)
		return pl
	}
	pl.Copy = c.Name()
	if c.Location == api.LocationLocal && a.ID != b.AgentID {
		add("copy", checkError, "로컬 사본(%s)은 %s 에서만 DB복구할 수 있습니다: S3 사본을 만들거나(사본 → S3) 원본 서버로 DB복구하세요", c.Path, m.Hostname)
	} else if c.Location != api.LocationLocal && c.Storage != "" && m.Env != a.Env {
		add("copy", checkError, "다른 환경(%s)의 DB백업은 기본 버킷 사본으로만 DB복구할 수 있습니다", m.Env)
	} else {
		add("copy", checkOK, "%s 에서 읽습니다", c.Name())
	}
	if err := s.fillRestoreSource(ctx, b, &p); err != nil {
		add("copy", checkError, "%v", err)
	}

	// the chain (physical)
	pl.Bytes = m.StoredBytes
	if m.MethodOf() == api.MethodPhysical {
		if p.Mode == api.RestorePartial {
			add("mode", checkError, "물리 DB백업은 서버 전체만 DB복구합니다: 일부 DB복구는 논리 DB백업으로 하세요")
		}
		chain, bytes, err := s.chainOf(ctx, b, c)
		if err != nil {
			add("chain", checkError, "%v", err)
		} else {
			pl.Chain, pl.Bytes = chain, bytes
			add("chain", checkOK, "전체 DB백업부터 %d개를 차례로 적용합니다", len(chain))
		}
	}

	// the target
	var inst *api.Instance
	if a.Inventory != nil {
		for i := range a.Inventory.Instances {
			if a.Inventory.Instances[i].Engine == m.Engine {
				inst = &a.Inventory.Instances[i]
			}
		}
	}
	switch {
	case inst == nil:
		add("target", checkError, "%s 에 %s 가 설치되어 있지 않습니다", a.Hostname, m.Engine)
	case !inst.Managed:
		add("target", checkError, "%s 의 %s 는 agent가 관리하지 않습니다", a.Hostname, m.Engine)
	case m.Engine == api.EngineMSSQL:
		// SQL Server restores to the same or a newer version, never an older one (docs/windows-mssql.md 5.3)
		if src, dst := leadingInt(m.EngineVersion), leadingInt(inst.Version); src > dst {
			add("target", checkError, "DB백업은 SQL Server %s, 대상은 %s 입니다 (낮은 버전으로는 DB복구 불가)", m.ServerVersion, inst.Version)
		} else {
			add("target", checkOK, "%s %s (%s)", a.Hostname, inst.Version, a.Env)
		}
	case m.Engine == api.EnginePostgreSQL && m.ServerVersion != "":
		// PostgreSQL majors are the first number (19.0 and 19.2 share the data format, docs/postgresql.md PG8)
		if leadingInt(m.ServerVersion) != leadingInt(evrVersionOf(inst.Version)) {
			add("target", checkError, "DB백업은 PostgreSQL %s, 대상은 %s 입니다 (같은 메이저로만 DB복구)", m.ServerVersion, inst.Version)
		} else {
			add("target", checkOK, "%s %s (%s)", a.Hostname, inst.Version, a.Env)
		}
	case m.ServerVersion == "":
		add("target", checkWarn, "%s %s (%s): DB백업의 서버 버전이 기록되지 않아 agent가 확인합니다", a.Hostname, inst.Version, a.Env)
	case !sameSeriesEVR(inst.Version, m.ServerVersion):
		add("target", checkError, "DB백업은 %s %s, 대상은 %s 입니다 (같은 메이저로만 DB복구)", m.Engine, m.ServerVersion, inst.Version)
	default:
		add("target", checkOK, "%s %s (%s)", a.Hostname, inst.Version, a.Env)
	}
	if tool := missingBackupTool(a, m.Engine); tool != "" && m.MethodOf() == api.MethodLogical {
		add("tool", checkError, "%s 에 %s 가 없습니다 (서버 편집 → 도구 설치)", a.Hostname, tool)
	}
	if m.MethodOf() == api.MethodPhysical {
		if tool := missingPhysicalTool(a, m.Engine); tool != "" {
			add("tool", checkError, "%s 에 %s 가 없습니다 (서버 편집 → 도구 설치)", a.Hostname, tool)
		}
	}
	switch {
	case m.Engine == api.EngineMSSQL && p.Mode == api.RestorePartial:
		add("mode", checkError, "SQL Server는 DB 단위로 DB복구합니다: new-host, in-place, rename 중에서 고르고 DB는 include로 고르세요")
	case m.Engine == api.EngineMSSQL && p.Mode == api.RestoreInPlace:
		add("mode", checkWarn, "in-place: 같은 이름의 DB를 <DB>%s<시각>으로 이름을 바꿔 남기고 교체합니다", "_before_restore_")
	case m.Engine == api.EngineMSSQL && p.Mode == api.RestoreRename:
		add("mode", checkOK, "rename: <DB>_restored_<시각> 이름으로 옆에 DB복구합니다")
	case p.Mode == api.RestoreRename:
		add("mode", checkError, "rename은 SQL Server만 됩니다")
	case m.Engine == api.EnginePostgreSQL && p.Mode == api.RestorePartial && m.MethodOf() == api.MethodPhysical:
		add("mode", checkError, "물리 DB백업은 서버 전체만 DB복구합니다: partial은 논리 DB백업에서 고르세요")
	case m.Engine == api.EnginePostgreSQL && p.Mode == api.RestorePartial:
		add("mode", checkWarn, "partial: include의 DB만 DB복구하고, 같은 이름의 DB는 <DB>%s<시각>으로 이름을 바꿔 남깁니다", "_before_restore_")
	case m.Engine == api.EnginePostgreSQL && p.Mode == api.RestoreInPlace && m.MethodOf() == api.MethodLogical:
		add("mode", checkWarn, "in-place: 같은 이름의 DB를 <DB>%s<시각>으로 이름을 바꿔 남기고 DB백업의 DB를 넣습니다", "_before_restore_")
	case p.Mode == api.RestoreNewHost && !req.Test:
		add("mode", checkWarn, "new-host: 대상에 애플리케이션 스키마가 있으면 agent가 거절합니다")
	case p.Mode == api.RestoreInPlace:
		add("mode", checkWarn, "in-place: 대상의 데이터 디렉터리를 옆으로 옮기고 교체합니다 (과거 디렉터리는 남음)")
	}

	// PITR
	if p.Until != nil {
		until := p.Until.UTC()
		switch {
		case m.Engine == api.EnginePostgreSQL && m.MethodOf() != api.MethodPhysical:
			add("pitr", checkError, "PostgreSQL 시점 DB복구는 물리 DB백업에서만 됩니다")
		case p.Mode == api.RestorePartial && m.Engine != api.EngineMySQL && m.Engine != api.EngineMSSQL:
			add("pitr", checkError, "%s 시점 DB복구는 서버 전체만 됩니다: partial과 함께 쓸 수 없습니다", m.Engine)
		case p.Mode == api.RestorePartial && m.Engine == api.EngineMySQL && missingTablePITRTool(a) != "":
			add("pitr", checkError, "테이블 시점 DB복구에는 %s 가 필요합니다 (서버 편집 → 도구 설치)", missingTablePITRTool(a))
		case !until.After(m.FinishedAt):
			add("pitr", checkError, "DB복구 시점 %s 은(는) DB백업이 끝난 %s 이후여야 합니다", until.Format(time.RFC3339), m.FinishedAt.Format(time.RFC3339))
		default:
			bucket, err := s.backupBucket(ctx)
			if err != nil || bucket == nil {
				add("pitr", checkError, "로그가 있는 기본 버킷을 열 수 없습니다: %v", err)
				break
			}
			bs, err := s.store.ListBackups(ctx, store.BackupFilter{Hostname: m.Hostname, Engine: m.Engine, Status: api.BackupOK})
			if err != nil {
				add("pitr", checkError, "%v", err)
				break
			}
			now := s.now()
			days := int(now.Sub(m.StartedAt).Hours()/24) + 2
			if days > 90 {
				days = 90
			}
			var info api.PITRInfo
			if m.Engine == api.EngineMSSQL {
				info = s.mssqlCoverage(ctx, bucket, api.Backup{Manifest: m, Status: api.BackupOK}, p.Include)
			} else {
				info = s.pitrFor(ctx, bucket, m.Env, m.Hostname, m.Engine, bs, now.Add(-time.Duration(days)*24*time.Hour), now, days)
			}
			pl.Coverage = info.Ranges
			if info.Error != "" {
				add("pitr", checkError, "로그 확인 실패: %s", info.Error)
				break
			}
			covered := false
			for _, rg := range info.Ranges {
				if !rg.From.After(m.FinishedAt) && !rg.To.Before(until) {
					covered = true
				}
			}
			if covered {
				add("pitr", checkOK, "DB백업 시점부터 %s 까지 로그가 이어집니다", until.In(kstZone).Format("2006-01-02 15:04:05"))
				if p.Mode == api.RestorePartial && m.Engine == api.EngineMySQL {
					add("pitr", checkOK, "include의 테이블만 binlog에서 골라 다시 적용하고(pt-binlog-backfill) 결과를 검증합니다")
				}
			} else {
				add("pitr", checkError, "DB백업 시점부터 %s 까지 로그가 끊김 없이 있지 않습니다", until.In(kstZone).Format("2006-01-02 15:04:05"))
			}
		}
	}

	// who may run it
	var raw json.RawMessage
	if req.Test {
		raw, _ = json.Marshal(api.RestoreTestParams{Engine: p.Engine, SourceHost: p.SourceHost, SourceEnv: p.SourceEnv, BackupID: p.BackupID})
	} else {
		raw, _ = json.Marshal(p)
	}
	need, err := policy.ForJob(pl.JobType, a.Env, raw)
	if err != nil {
		add("policy", checkError, "%v", err)
	} else {
		pl.Role, pl.Confirm = need.MinRole, need.NeedConfirm
		if !o.can(a.Env, need.MinRole) {
			add("policy", checkError, "%s 에서 %s 권한이 필요합니다", a.Env, need.MinRole)
		} else {
			add("policy", checkOK, "%s 권한으로 실행 가능%s", need.MinRole, map[bool]string{true: " (호스트 이름 확인 필요)", false: ""}[need.NeedConfirm])
		}
	}
	pl.Params = &p
	return pl
}

// chainOf is the physical chain of b, full first, with the bytes to read; every member must be
// kept with a live copy in the same place as c.
func (s *Server) chainOf(ctx context.Context, b api.Backup, c api.ManifestCopy) ([]string, int64, error) {
	chain := []string{b.ID}
	bytes := b.Manifest.StoredBytes
	cur := b
	for cur.Manifest.LevelOf() == api.LevelIncremental {
		pid := cur.Manifest.ParentID
		if pid == "" {
			return nil, 0, fmt.Errorf("증분 DB백업 %s 에 부모가 없습니다", cur.ID)
		}
		par, err := s.store.GetBackup(ctx, pid)
		if err != nil {
			return nil, 0, fmt.Errorf("부모 DB백업 %s 이(가) 없습니다", pid)
		}
		if par.Status != api.BackupOK {
			return nil, 0, fmt.Errorf("부모 DB백업 %s 의 상태가 %s 입니다", pid, par.Status)
		}
		found := false
		for _, pc := range par.Manifest.LiveCopies() {
			found = found || pc.Name() == c.Name()
		}
		if !found {
			return nil, 0, fmt.Errorf("부모 DB백업 %s 에 %s 사본이 없습니다", pid, c.Name())
		}
		if par.Manifest.ToLSN != cur.Manifest.FromLSN {
			return nil, 0, fmt.Errorf("%s(LSN ~%s)와 %s(LSN %s~)가 이어지지 않습니다", pid, par.Manifest.ToLSN, cur.ID, cur.Manifest.FromLSN)
		}
		chain = append([]string{pid}, chain...)
		bytes += par.Manifest.StoredBytes
		if len(chain) > 100 {
			return nil, 0, errors.New("체인이 100개를 넘습니다")
		}
		cur = par
	}
	return chain, bytes, nil
}

// sameSeriesEVR compares the major.minor of a package EVR (2:8.4.13-1.DBA) and a version.
func sameSeriesEVR(evr, version string) bool {
	if i := strings.IndexByte(evr, ':'); i >= 0 {
		evr = evr[i+1:]
	}
	a, b := strings.SplitN(evr, ".", 3), strings.SplitN(version, ".", 3)
	return len(a) >= 2 && len(b) >= 2 && a[0] == b[0] && a[1] == b[1]
}

// leadingInt is the number a version starts with (16 of 16.0.4335.5).
func leadingInt(v string) int {
	n := 0
	for _, c := range v {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// evrVersionOf drops the epoch of an EVR (2:19.0-1.DBA → 19.0-1.DBA).
func evrVersionOf(evr string) string {
	if i := strings.IndexByte(evr, ':'); i >= 0 {
		return evr[i+1:]
	}
	return evr
}
