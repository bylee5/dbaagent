package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// errNoBackup: a restore_test has nothing to restore. A schedule skips the run.
var errNoBackup = errors.New("no backup to test")

// prepareParams fills in what the controller decides when a job is created (by an operator or
// a schedule): a restore_test without backup_id gets the newest consistent successful backup
// of its source, so a weekly schedule always tests the latest one (DESIGN 8).
func (s *Server) prepareParams(ctx context.Context, jobType string, env api.Env, params json.RawMessage) (json.RawMessage, error) {
	if jobType == policy.JobBackup {
		_, p, err := prepareBackup(params)
		if err != nil {
			return nil, err
		}
		if err := s.resolveBackupParams(ctx, &p); err != nil {
			return nil, err
		}
		return json.Marshal(p)
	}
	if jobType == policy.JobRestore {
		return s.prepareRestore(ctx, env, params)
	}
	if jobType == policy.JobDiagCapture {
		return prepareDiagParams(params)
	}
	if jobType != policy.JobRestoreTest {
		return params, nil
	}
	var p api.RestoreTestParams
	if len(params) > 0 {
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, fmt.Errorf("restore_test params: %w", err)
		}
	}
	if p.Engine == "" || p.SourceHost == "" {
		return nil, errors.New("restore_test needs params.engine and params.source_host")
	}
	if p.SourceEnv == "" {
		p.SourceEnv = env
	}
	if p.BackupID != "" {
		b, err := s.store.GetBackup(ctx, p.BackupID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, fmt.Errorf("%w: backup %s not found", errNoBackup, p.BackupID)
			}
			return nil, err
		}
		if b.Status != api.BackupOK || b.Manifest.Hostname != p.SourceHost || b.Manifest.Engine != p.Engine || b.Manifest.Env != p.SourceEnv {
			return nil, fmt.Errorf("%w: backup %s is not a successful %s backup of %s (%s)", errNoBackup, p.BackupID, p.Engine, p.SourceHost, p.SourceEnv)
		}
	} else {
		bs, err := s.store.ListBackups(ctx, store.BackupFilter{Hostname: p.SourceHost, Env: p.SourceEnv, Engine: p.Engine, Status: api.BackupOK})
		if err != nil {
			return nil, err
		}
		for _, b := range bs { // newest first; an inconsistent dump is not what a disaster restores
			if b.Manifest.Consistent {
				p.BackupID = b.ID
				break
			}
		}
		if p.BackupID == "" {
			return nil, fmt.Errorf("%w: no successful consistent %s backup of %s (%s)", errNoBackup, p.Engine, p.SourceHost, p.SourceEnv)
		}
	}
	if b, err := s.store.GetBackup(ctx, p.BackupID); err == nil {
		rp := api.RestoreParams{Location: p.Location, Storage: p.Storage}
		if err := s.fillRestoreSource(ctx, b, &rp); err != nil {
			return nil, err
		}
		p.Location, p.Storage, p.Resolved, p.LocalPath = rp.Location, rp.Storage, rp.Resolved, rp.LocalPath
	}
	return json.Marshal(p)
}

// prepareRestore fills in the copy a restore reads from (the backup record's copies).
func (s *Server) prepareRestore(ctx context.Context, env api.Env, params json.RawMessage) (json.RawMessage, error) {
	var p api.RestoreParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, fmt.Errorf("restore params: %w", err)
	}
	if err := s.prepareMask(ctx, env, &p); err != nil {
		return nil, err
	}
	b, err := s.store.GetBackup(ctx, p.BackupID)
	if errors.Is(err, store.ErrNotFound) {
		return json.Marshal(p) // the agent reads the manifest from the bucket
	}
	if err != nil {
		return nil, err
	}
	if b.Status != api.BackupOK {
		return nil, fmt.Errorf("%w: backup %s is %s", errNoBackup, b.ID, b.Status)
	}
	if b.Manifest.MethodOf() == api.MethodPhysical && p.Mode == api.RestorePartial {
		return nil, errors.New("a physical backup restores the whole server: partial restores need a logical backup")
	}
	if err := s.fillRestoreSource(ctx, b, &p); err != nil {
		return nil, err
	}
	return json.Marshal(p)
}

// restoreTested records a successful restore_test: the backup is verified, and a restore
// slower than the RTO target is reported (the agent's dba_restore_duration_seconds alerts too).
func (s *Server) restoreTested(ctx context.Context, j api.Job) {
	var r api.RestoreTestResult
	if err := json.Unmarshal(j.Result, &r); err != nil || r.BackupID == "" {
		s.log.Error("restore_test result without backup_id", "job", j.ID, "err", err)
		return
	}
	at := s.now()
	if j.FinishedAt != nil {
		at = *j.FinishedAt
	}
	if err := s.store.SetBackupVerified(ctx, r.BackupID, at); err != nil {
		s.log.Error("marking backup verified", "backup", r.BackupID, "job", j.ID, "err", err)
		return
	}
	took := time.Duration(r.Seconds * float64(time.Second)).Round(time.Second)
	target := time.Duration(r.RTOTarget * float64(time.Second))
	s.audit(ctx, "agent:"+j.Hostname, "backup.verified", r.BackupID, j.Env,
		map[string]any{"job": j.ID, "source": r.Source, "seconds": r.Seconds, "rto_target_seconds": r.RTOTarget})
	if r.RTOExceeded {
		s.alertAbout(j.Env, j.Hostname, notify.Warning, kRestoreTestRTO, "DB복구 검증이 RTO 목표를 넘었습니다.\n시험 서버: %s\n원본: %s (%s, DB백업 %s)\n걸린 시간: %s (목표 %s)\n실행: %s",
			j.Hostname, r.Source, r.Engine, r.BackupID, took, target, j.ID)
	}
}
