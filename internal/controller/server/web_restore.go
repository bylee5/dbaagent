package server

import (
	"encoding/json"
	"net/http"
	"sort"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// The restore page (docs/backup-redesign.md 10): what to restore (a backup, or a point in time
// from it), where (a server and a mode), then the controller's plan and the job. Below it the
// restores that ran and the data directories they left aside.

type restoreSource struct {
	Host, Engine string
	Env          api.Env
}

type restoreBackupOpt struct {
	ID, Host, Engine string
	Env              api.Env
	Label            string
}

type restoreTarget struct {
	Host    string
	Env     api.Env
	Engines string // space separated
	Offline bool
}

type restoreHistRow struct {
	api.Job
	Source, Backup, Mode, Took string
	Until                      *time.Time
}

type oldDirRow struct {
	api.OldDir
	Host     string
	Env      api.Env
	CanClean bool
	Confirm  bool
}

type restoreView struct {
	Test     bool
	Sources  []restoreSource
	Source   string
	Backups  []restoreBackupOpt
	Backup   string
	Until    string
	Targets  []restoreTarget
	Target   string
	History  []restoreHistRow
	OldDirs  []oldDirRow
	CanAny   bool
	Errors   []string
	OldBytes int64
	MaskSets []api.MaskSet // docs/masking.md 5
}

func (s *Server) handleRestorePage(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	q := r.URL.Query()
	v := restoreView{Test: q.Get("test") != "", Source: q.Get("source"), Backup: q.Get("backup"), Target: q.Get("host")}
	if t, err := time.Parse(time.RFC3339, q.Get("until")); err == nil {
		v.Until = t.In(kstZone).Format("2006-01-02T15:04:05")
	}
	for _, e := range allEnvs {
		v.CanAny = v.CanAny || o.can(e, api.RoleOperator)
	}
	var agents []api.Agent
	if err := s.apiGet(r, "/v1/agents", &agents); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	if err := s.apiGet(r, "/v1/mask-sets", &v.MaskSets); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	var backups []api.Backup
	if err := s.apiGet(r, "/v1/backups?status=ok&limit=1000", &backups); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	seen := map[[2]string]bool{}
	for _, b := range backups {
		m := b.Manifest
		if v.Backup == b.ID && v.Source == "" {
			v.Source = m.Hostname
		}
		k := [2]string{m.Hostname, m.Engine}
		if !seen[k] {
			seen[k] = true
			v.Sources = append(v.Sources, restoreSource{Host: m.Hostname, Engine: m.Engine, Env: m.Env})
		}
		label := m.StartedAt.In(kstZone).Format("01-02 15:04") + " · " + backupKo(m.KindOf()) + " " + backupKo(m.MethodOf())
		if m.LevelOf() == api.LevelIncremental {
			label += " 증분"
		}
		label += " · " + humanBytes(m.StoredBytes) + " · "
		for i, c := range m.LiveCopies() {
			if i > 0 {
				label += "+"
			}
			label += copyLabel(c)
		}
		if m.Note != "" {
			label += " · " + short(m.Note, 30)
		}
		v.Backups = append(v.Backups, restoreBackupOpt{ID: b.ID, Host: m.Hostname, Engine: m.Engine, Env: m.Env, Label: label})
	}
	sort.Slice(v.Sources, func(i, j int) bool {
		a, b := v.Sources[i], v.Sources[j]
		if envRank(a.Env) != envRank(b.Env) {
			return envRank(a.Env) < envRank(b.Env)
		}
		return a.Host+a.Engine < b.Host+b.Engine
	})
	now := s.now()
	for _, a := range agents {
		t := restoreTarget{Host: a.Hostname, Env: a.Env, Offline: a.OfflineSince != nil}
		if a.Inventory != nil {
			for _, in := range a.Inventory.Instances {
				t.Engines += in.Engine + " "
			}
			for _, d := range a.Inventory.OldDirs {
				row := oldDirRow{OldDir: d, Host: a.Hostname, Env: a.Env, CanClean: o.can(a.Env, api.RoleOperator), Confirm: a.Env == api.EnvProd}
				v.OldDirs = append(v.OldDirs, row)
				v.OldBytes += d.Bytes
			}
		}
		if t.Engines != "" {
			v.Targets = append(v.Targets, t)
		}
	}
	sort.Slice(v.Targets, func(i, j int) bool {
		a, b := v.Targets[i], v.Targets[j]
		if envRank(a.Env) != envRank(b.Env) {
			return envRank(a.Env) < envRank(b.Env)
		}
		return a.Host < b.Host
	})
	sort.Slice(v.OldDirs, func(i, j int) bool { return v.OldDirs[i].MovedAt.Before(v.OldDirs[j].MovedAt) })

	var jobs []api.Job
	_ = s.apiGet(r, "/v1/jobs?limit=500", &jobs)
	for _, j := range jobs {
		if j.Type != "restore" && j.Type != "restore_test" {
			continue
		}
		var p api.RestoreParams
		_ = json.Unmarshal(j.Params, &p)
		row := restoreHistRow{Job: j, Source: p.SourceHost, Backup: p.BackupID, Mode: p.Mode, Until: p.Until}
		if row.Source == "" {
			row.Source = j.Hostname
		}
		if j.StartedAt != nil {
			end := now
			if j.FinishedAt != nil {
				end = *j.FinishedAt
			}
			row.Took = longDur(end.Sub(*j.StartedAt))
		}
		v.History = append(v.History, row)
		if len(v.History) >= 50 {
			break
		}
	}
	s.render(w, http.StatusOK, "layout", "restore", s.appPage(r, "/restore", v))
}
