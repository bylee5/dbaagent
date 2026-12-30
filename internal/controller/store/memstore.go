package store

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// Mem is an in-memory Store. It is safe for concurrent use and loses everything on restart.
type Mem struct {
	mu       sync.Mutex
	tokens   map[string]*EnrollToken
	agents   map[string]api.Agent
	jobs     map[string]*api.Job
	events   map[string][]api.JobEvent
	roles    map[string]map[api.Env]api.Role
	audit    []AuditEntry
	scheds   map[string]*api.Schedule
	runs     map[string]*api.ScheduleRun
	changes  map[string]*api.Change
	rollouts map[string]*api.Rollout
	envAuto  map[api.Env]api.EnvAutoUpgrade
	recs     map[[2]string]api.Recommendation
	secs     []SecretRecord
	gsecs    []SecretRecord // controller secrets
	compat   map[[2]string]api.CompatRule
	backup   map[string]api.Backup
	policy   map[[3]string]api.BackupPolicy
	storages map[string]api.Storage
	usage    []api.StorageUsage
	webU     map[string]*WebUser
	webS     map[string]WebSession
	cf       *memConf               // conf backup (memconf.go)
	dg       *memDiag               // diagnostic capture (memdiag.go)
	masks    map[string]api.MaskSet // mask sets (memmask.go)
	alerts   []api.AlertRecord      // the alert log (memalerts.go)
	sums     []api.AlertSummary
	// alertRules are the alert rules by env and kind (memalerts.go)
	alertRules map[[2]string]api.AlertRule
	lg         *memLog       // log analysis (memlog.go)
	lr         *memLogRemote // remote log sources (memlogremote.go)
	le         *memLogExport // event export and auth exceptions (memlogexport.go)
}

// NewMem returns an empty in-memory store.
func NewMem() *Mem {
	return &Mem{
		scheds:   map[string]*api.Schedule{},
		runs:     map[string]*api.ScheduleRun{},
		changes:  map[string]*api.Change{},
		rollouts: map[string]*api.Rollout{},
		envAuto:  map[api.Env]api.EnvAutoUpgrade{},
		recs:     map[[2]string]api.Recommendation{},
		tokens:   map[string]*EnrollToken{},
		agents:   map[string]api.Agent{},
		jobs:     map[string]*api.Job{},
		events:   map[string][]api.JobEvent{},
		roles:    map[string]map[api.Env]api.Role{},
		backup:   map[string]api.Backup{},
		policy:   map[[3]string]api.BackupPolicy{},
		webU:     map[string]*WebUser{},
		webS:     map[string]WebSession{},
		compat: map[[2]string]api.CompatRule{
			{DefaultCompat.ServerPackage, DefaultCompat.Series}: DefaultCompat,
		},
	}
}

var _ Store = (*Mem)(nil)

func (m *Mem) CreateEnrollToken(_ context.Context, t EnrollToken) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.tokens[t.Hash]; ok {
		return ErrConflict
	}
	m.tokens[t.Hash] = &t
	return nil
}

func (m *Mem) ConsumeEnrollToken(_ context.Context, hash string, now time.Time) (EnrollToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[hash]
	if !ok || t.UsedAt != nil || !now.Before(t.ExpiresAt) {
		return EnrollToken{}, ErrTokenInval
	}
	t.UsedAt = &now
	return *t, nil
}

func (m *Mem) UpsertAgent(_ context.Context, a api.Agent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, o := range m.agents {
		if o.Hostname == a.Hostname && id != a.ID {
			return fmt.Errorf("%w: hostname %s already registered as %s", ErrConflict, a.Hostname, id)
		}
	}
	if old, ok := m.agents[a.ID]; ok { // like MySQL: the upsert does not touch these
		a.Inventory, a.InventoryAt, a.Address, a.MaintWindow = old.Inventory, old.InventoryAt, old.Address, old.MaintWindow
		a.AutoUpgrade = old.AutoUpgrade
	} else {
		a.Inventory, a.InventoryAt, a.Address, a.MaintWindow, a.AutoUpgrade = nil, nil, "", "", ""
	}
	m.agents[a.ID] = a
	return nil
}

func (m *Mem) SetInventory(_ context.Context, id string, inv api.Inventory, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.agents[id]
	if !ok {
		return ErrNotFound
	}
	at = at.UTC()
	a.Inventory, a.InventoryAt = &inv, &at
	m.agents[id] = a
	return nil
}

func (m *Mem) GetAgent(_ context.Context, id string) (api.Agent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.agents[id]
	if !ok {
		return api.Agent{}, ErrNotFound
	}
	return a, nil
}

func (m *Mem) GetAgentByHostname(_ context.Context, hostname string) (api.Agent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, a := range m.agents {
		if a.Hostname == hostname {
			return a, nil
		}
	}
	return api.Agent{}, ErrNotFound
}

func (m *Mem) ListAgents(_ context.Context) ([]api.Agent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]api.Agent, 0, len(m.agents))
	for _, a := range m.agents {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Hostname < out[j].Hostname })
	return out, nil
}

func (m *Mem) TouchAgent(_ context.Context, id string, hb api.HeartbeatRequest, now time.Time) (*time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.agents[id]
	if !ok {
		return nil, ErrNotFound
	}
	was := a.OfflineSince
	a.LastSeen, a.AgentVersion, a.OS, a.Arch, a.OfflineSince = now, hb.AgentVersion, hb.OS, hb.Arch, nil
	if hb.Address != "" {
		a.Address = hb.Address
	}
	m.agents[id] = a
	return was, nil
}

func (m *Mem) MarkAgentOffline(_ context.Context, id string, cutoff, at time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.agents[id]
	if !ok {
		return false, ErrNotFound
	}
	seen := a.LastSeen
	if seen.IsZero() {
		seen = a.EnrolledAt
	}
	if a.OfflineSince != nil || !seen.Before(cutoff) {
		return false, nil
	}
	t := at
	a.OfflineSince = &t
	m.agents[id] = a
	return true, nil
}

func (m *Mem) ExpireJobs(_ context.Context, now time.Time) ([]api.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.Job
	for _, j := range m.jobs {
		if j.State == api.JobPending && j.NotAfter != nil && now.After(*j.NotAfter) {
			t := now
			j.State, j.Message, j.FinishedAt = api.JobExpired, expiredMsg, &t
			out = append(out, *j)
		}
	}
	sort.Slice(out, func(i, k int) bool { return out[i].ID < out[k].ID })
	return out, nil
}

func (m *Mem) SetPendingCert(_ context.Context, id, cur, serial string, notAfter time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.agents[id]
	switch {
	case !ok:
		return ErrNotFound
	case a.CertSerial != cur:
		return fmt.Errorf("%w: certificate %s is no longer current", ErrConflict, cur)
	}
	a.PendingSerial, a.PendingNotAfter = serial, notAfter
	m.agents[id] = a
	return nil
}

func (m *Mem) PromoteCert(_ context.Context, id, serial string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.agents[id]
	switch {
	case !ok:
		return ErrNotFound
	case serial == "" || a.PendingSerial != serial:
		return fmt.Errorf("%w: %s is not the pending certificate", ErrConflict, serial)
	}
	a.CertSerial, a.CertNotAfter = a.PendingSerial, a.PendingNotAfter
	a.PendingSerial, a.PendingNotAfter = "", time.Time{}
	m.agents[id] = a
	return nil
}

func (m *Mem) CreateJob(_ context.Context, j api.Job) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.jobs[j.ID]; ok {
		return ErrConflict
	}
	if _, ok := m.agents[j.AgentID]; !ok { // same as the MySQL foreign key
		return fmt.Errorf("%w: agent %s", ErrNotFound, j.AgentID)
	}
	m.jobs[j.ID] = &j
	return nil
}

func (m *Mem) GetJob(_ context.Context, id string) (api.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok {
		return api.Job{}, ErrNotFound
	}
	return *j, nil
}

func (m *Mem) ListJobs(_ context.Context, f JobFilter) ([]api.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.Job
	for _, j := range m.jobs {
		if (f.AgentID == "" || j.AgentID == f.AgentID) && (f.State == "" || j.State == f.State) &&
			(f.RunID == "" || j.RunID == f.RunID) {
			out = append(out, *j)
		}
	}
	sort.Slice(out, func(i, k int) bool {
		if !out[i].CreatedAt.Equal(out[k].CreatedAt) {
			return out[i].CreatedAt.After(out[k].CreatedAt)
		}
		return out[i].ID > out[k].ID
	})
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

func (m *Mem) ClaimNextJob(_ context.Context, agentID string, now time.Time) (*api.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	active := map[string]int{} // run ID -> active jobs
	for _, j := range m.jobs {
		if j.RunID != "" && activeState(j.State) {
			active[j.RunID]++
		}
	}
	var due []*api.Job
	for _, j := range m.jobs {
		if j.AgentID != agentID || j.State != api.JobPending {
			continue
		}
		if j.NotAfter != nil && now.After(*j.NotAfter) {
			j.State, j.Message, j.FinishedAt = api.JobExpired, expiredMsg, &now
			continue
		}
		if j.After != "" {
			var st api.JobState
			dep, ok := m.jobs[j.After]
			if ok {
				st = dep.State
			}
			if wait, why := afterBlocks(st, ok, j.After); wait {
				continue
			} else if why != "" {
				j.State, j.Message, j.FinishedAt = api.JobCanceled, why, &now
				continue
			}
		}
		if r := m.runs[j.RunID]; r != nil && active[j.RunID] >= r.MaxParallel {
			continue
		}
		if j.ChangeID != "" && (changeBlocks(*j, m.changeJobs(j.ChangeID)) || m.rolloutBlocked(j.ChangeID)) {
			continue
		}
		if j.NotBefore == nil || !now.Before(*j.NotBefore) {
			due = append(due, j)
		}
	}
	if len(due) == 0 {
		return nil, nil
	}
	sort.Slice(due, func(i, k int) bool {
		if !due[i].CreatedAt.Equal(due[k].CreatedAt) {
			return due[i].CreatedAt.Before(due[k].CreatedAt)
		}
		return due[i].ID < due[k].ID
	})
	j := due[0]
	j.State = api.JobAccepted
	j.StartedAt = &now
	c := *j
	return &c, nil
}

func (m *Mem) UpdateJob(_ context.Context, id string, u JobUpdate) (api.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok {
		return api.Job{}, ErrNotFound
	}
	if j.State != u.From {
		return *j, fmt.Errorf("%w: job %s is %s, not %s", ErrConflict, id, j.State, u.From)
	}
	if !api.CanTransition(u.From, u.To) {
		return *j, fmt.Errorf("%w: %s -> %s not allowed", ErrConflict, u.From, u.To)
	}
	j.State = u.To
	if u.Message != "" {
		j.Message = u.Message
	}
	if u.Result != nil {
		j.Result = u.Result
	}
	if u.To.Terminal() {
		t := u.Time
		j.FinishedAt = &t
	}
	return *j, nil
}

func (m *Mem) AppendJobEvent(_ context.Context, id string, e api.JobEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.jobs[id]; !ok {
		return ErrNotFound
	}
	m.events[id] = append(m.events[id], e)
	m.logExport().jobLog = append(m.logExport().jobLog, [2]any{id, len(m.events[id]) - 1})
	return nil
}

func (m *Mem) ListJobEvents(_ context.Context, id string) ([]api.JobEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]api.JobEvent(nil), m.events[id]...), nil
}

func (m *Mem) ListUserRoles(_ context.Context, user string) ([]api.UserRole, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.UserRole
	for env, r := range m.roles[user] {
		out = append(out, api.UserRole{User: user, Env: env, Role: r})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Env < out[j].Env })
	return out, nil
}

func (m *Mem) SetUserRole(_ context.Context, r api.UserRole) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.roles[r.User] == nil {
		m.roles[r.User] = map[api.Env]api.Role{}
	}
	m.roles[r.User][r.Env] = r.Role
	return nil
}

func (m *Mem) AppendAudit(_ context.Context, e AuditEntry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	e.ID = int64(len(m.audit) + 1)
	m.audit = append(m.audit, e)
	return nil
}

func (m *Mem) ListAudit(_ context.Context, f AuditFilter) ([]AuditEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	limit := auditLimit(f.Limit)
	out := []AuditEntry{}
	for i := len(m.audit) - 1; i >= 0 && len(out) < limit; i-- {
		e := m.audit[i]
		switch {
		case f.BeforeID > 0 && e.ID >= f.BeforeID,
			f.Actor != "" && e.Actor != f.Actor,
			f.Action != "" && e.Action != f.Action,
			f.Target != "" && e.Target != f.Target,
			f.Env != "" && e.Env != f.Env,
			!f.Since.IsZero() && e.Time.Before(f.Since),
			!f.Until.IsZero() && !e.Time.Before(f.Until):
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// auditLimit applies ListAudit's default and maximum.
func auditLimit(n int) int {
	if n <= 0 || n > 500 {
		return 500
	}
	return n
}

// Audit returns a copy of the audit log (tests only).
func (m *Mem) Audit() []AuditEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]AuditEntry(nil), m.audit...)
}

// activeState: claimed and not finished; counts against a run's max_parallel.
// afterBlocks says whether a job waits for its After job (state st, found), or why it is
// canceled because that job ended without success or is gone.
func afterBlocks(st api.JobState, found bool, after string) (wait bool, cancel string) {
	switch {
	case !found:
		return false, "canceled: job " + after + " it waits for does not exist"
	case st == api.JobSucceeded:
		return false, ""
	case st.Terminal():
		return false, fmt.Sprintf("canceled: job %s it waits for ended %s", after, st)
	}
	return true, ""
}

func activeState(s api.JobState) bool {
	switch s {
	case api.JobAccepted, api.JobPrecheck, api.JobRunning, api.JobPostcheck:
		return true
	}
	return false
}

func cloneSchedule(sc *api.Schedule) api.Schedule {
	c := *sc
	c.Target.Hosts = append([]string(nil), sc.Target.Hosts...)
	return c
}

func (m *Mem) CreateSchedule(_ context.Context, sc api.Schedule) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, o := range m.scheds {
		if o.ID == sc.ID || o.Name == sc.Name {
			return fmt.Errorf("%w: schedule %s exists", ErrConflict, sc.Name)
		}
	}
	c := cloneSchedule(&sc)
	m.scheds[sc.ID] = &c
	return nil
}

func (m *Mem) GetSchedule(_ context.Context, key string) (api.Schedule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, sc := range m.scheds {
		if sc.ID == key || sc.Name == key {
			return cloneSchedule(sc), nil
		}
	}
	return api.Schedule{}, ErrNotFound
}

func (m *Mem) ListSchedules(_ context.Context) ([]api.Schedule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []api.Schedule{}
	for _, sc := range m.scheds {
		out = append(out, cloneSchedule(sc))
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Name < out[k].Name })
	return out, nil
}

func (m *Mem) SetScheduleEnabled(_ context.Context, id string, enabled bool, next *time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	sc, ok := m.scheds[id]
	if !ok {
		return ErrNotFound
	}
	sc.Enabled, sc.NextRunAt = enabled, next
	return nil
}

func (m *Mem) DueSchedules(_ context.Context, now time.Time) ([]api.Schedule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.Schedule
	for _, sc := range m.scheds {
		if sc.Enabled && sc.NextRunAt != nil && !sc.NextRunAt.After(now) {
			out = append(out, cloneSchedule(sc))
		}
	}
	sort.Slice(out, func(i, k int) bool { return out[i].NextRunAt.Before(*out[k].NextRunAt) })
	return out, nil
}

func (m *Mem) FireSchedule(_ context.Context, f Fire) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	sc, ok := m.scheds[f.ScheduleID]
	switch {
	case !ok:
		return ErrNotFound
	case sc.NextRunAt == nil || !sc.NextRunAt.Equal(f.ExpectedNext):
		return fmt.Errorf("%w: schedule %s already fired", ErrConflict, sc.Name)
	}
	for _, r := range m.runs {
		if r.ScheduleID == f.ScheduleID && r.RunAt.Equal(f.Run.RunAt) {
			return fmt.Errorf("%w: run for %s exists", ErrConflict, f.Run.RunAt)
		}
	}
	for _, j := range f.Jobs {
		if _, ok := m.agents[j.AgentID]; !ok {
			return fmt.Errorf("%w: agent %s", ErrNotFound, j.AgentID)
		}
	}
	run := f.Run
	run.Jobs = len(f.Jobs)
	m.runs[run.ID] = &run
	for _, j := range f.Jobs {
		j := j
		m.jobs[j.ID] = &j
	}
	fired := f.Run.FiredAt
	sc.NextRunAt, sc.LastRunAt = f.NewNext, &fired
	return nil
}

func (m *Mem) ListScheduleRuns(_ context.Context, scheduleID string, limit int) ([]api.ScheduleRun, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []api.ScheduleRun{}
	for _, r := range m.runs {
		if r.ScheduleID == scheduleID {
			out = append(out, *r)
		}
	}
	sort.Slice(out, func(i, k int) bool { return out[i].RunAt.After(out[k].RunAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *Mem) HaltRun(_ context.Context, runID, message string, at time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.runs[runID]
	if !ok {
		return 0, ErrNotFound
	}
	if !r.HaltOnFailure || r.Status != api.RunStarted {
		return 0, nil
	}
	r.Status, r.Message = api.RunHalted, message
	n := 0
	for _, j := range m.jobs {
		if j.RunID == runID && j.State == api.JobPending {
			t := at
			j.State, j.Message, j.FinishedAt = api.JobCanceled, message, &t
			n++
		}
	}
	return n, nil
}

func (m *Mem) PutSecret(_ context.Context, agentID, name, createdBy string, at time.Time, seal SealFunc) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.agents[agentID]; !ok {
		return 0, fmt.Errorf("%w: agent %s", ErrNotFound, agentID)
	}
	v := 1
	for _, r := range m.secs {
		if r.AgentID == agentID && r.Name == name && r.Version >= v {
			v = r.Version + 1
		}
	}
	keyID, w, ct, err := seal(v)
	if err != nil {
		return 0, err
	}
	m.secs = append(m.secs, SecretRecord{AgentID: agentID, Name: name, Version: v, KeyID: keyID,
		WrappedDEK: w, Ciphertext: ct, CreatedBy: createdBy, CreatedAt: at})
	return v, nil
}

func (m *Mem) GetSecret(_ context.Context, agentID, name string, version int) (SecretRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var best *SecretRecord
	for i := range m.secs {
		r := &m.secs[i]
		if r.AgentID != agentID || r.Name != name {
			continue
		}
		if (version == 0 && (best == nil || r.Version > best.Version)) || r.Version == version {
			best = r
		}
	}
	if best == nil {
		return SecretRecord{}, ErrNotFound
	}
	return *best, nil
}

func (m *Mem) ListSecrets(_ context.Context, agentID string) ([]SecretRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []SecretRecord{}
	for _, r := range m.secs {
		if agentID == "" || r.AgentID == agentID {
			r.WrappedDEK, r.Ciphertext = nil, nil
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, k int) bool {
		a, b := out[i], out[k]
		if a.AgentID != b.AgentID {
			return a.AgentID < b.AgentID
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Version < b.Version
	})
	return out, nil
}

func (m *Mem) SecretKeyIDs(_ context.Context) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := map[string]bool{}
	out := []string{}
	for _, r := range append(append([]SecretRecord{}, m.secs...), m.gsecs...) {
		if !seen[r.KeyID] {
			seen[r.KeyID] = true
			out = append(out, r.KeyID)
		}
	}
	for _, u := range m.webU {
		if u.Enrolled() && !seen[u.TOTPKeyID] {
			seen[u.TOTPKeyID] = true
			out = append(out, u.TOTPKeyID)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (m *Mem) RewrapSecrets(_ context.Context, rewrap func(SecretRecord) (string, []byte, error)) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := append([]SecretRecord(nil), m.secs...)
	gnext := append([]SecretRecord(nil), m.gsecs...)
	for _, list := range [][]SecretRecord{next, gnext} {
		for i := range list {
			id, w, err := rewrap(list[i])
			if err != nil {
				return 0, err // all or nothing, like the MySQL transaction
			}
			list[i].KeyID, list[i].WrappedDEK = id, w
		}
	}
	type rewrapped struct {
		u       *WebUser
		id      string
		wrapped []byte
	}
	var users []rewrapped
	for _, u := range m.webU {
		if !u.Enrolled() {
			continue
		}
		id, w, err := rewrap(TOTPRecord(*u))
		if err != nil {
			return 0, err
		}
		users = append(users, rewrapped{u, id, w})
	}
	m.secs, m.gsecs = next, gnext
	for _, x := range users {
		x.u.TOTPKeyID, x.u.TOTPWrapped = x.id, x.wrapped
	}
	return len(next) + len(gnext) + len(users), nil
}

// Health of the in-memory store always passes.
func (m *Mem) Health(context.Context) (string, error) { return "memory", nil }

func (m *Mem) ListCompat(_ context.Context) ([]api.CompatRule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]api.CompatRule, 0, len(m.compat))
	for _, r := range m.compat {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ServerPackage != out[j].ServerPackage {
			return out[i].ServerPackage < out[j].ServerPackage
		}
		return out[i].Series < out[j].Series
	})
	return out, nil
}

func (m *Mem) PutCompat(_ context.Context, r api.CompatRule) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r.UpdatedAt = r.UpdatedAt.UTC()
	m.compat[[2]string{r.ServerPackage, r.Series}] = r
	return nil
}

func (m *Mem) DeleteCompat(_ context.Context, pkg, series string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{pkg, series}
	if _, ok := m.compat[k]; !ok {
		return ErrNotFound
	}
	delete(m.compat, k)
	return nil
}

// ---------- backups ----------

func normBackup(b api.Backup) api.Backup {
	b.RecordedAt = b.RecordedAt.UTC()
	b.Manifest.StartedAt, b.Manifest.FinishedAt = b.Manifest.StartedAt.UTC(), b.Manifest.FinishedAt.UTC()
	b.Kind = b.Manifest.KindOf()
	return b
}

func (m *Mem) PutBackup(_ context.Context, b api.Backup) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	b.DeletedBy = m.backup[b.ID].DeletedBy
	m.backup[b.ID] = normBackup(b)
	return nil
}

func (m *Mem) GetBackup(_ context.Context, id string) (api.Backup, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.backup[id]
	if !ok {
		return b, ErrNotFound
	}
	return b, nil
}

func (m *Mem) ListBackups(_ context.Context, f BackupFilter) ([]api.Backup, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.Backup
	for _, b := range m.backup {
		mf := b.Manifest
		if (f.Hostname != "" && mf.Hostname != f.Hostname) || (f.Env != "" && mf.Env != f.Env) ||
			(f.Engine != "" && mf.Engine != f.Engine) || (f.Status != "" && b.Status != f.Status) ||
			(f.Kind != "" && b.Kind != f.Kind) {
			continue
		}
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Manifest.StartedAt.Equal(out[j].Manifest.StartedAt) {
			return out[i].Manifest.StartedAt.After(out[j].Manifest.StartedAt)
		}
		return out[i].ID > out[j].ID
	})
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

func (m *Mem) MarkBackupDeleted(_ context.Context, id string, at time.Time, by string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.backup[id]
	if !ok {
		return ErrNotFound
	}
	at = at.UTC()
	b.Status, b.DeletedAt, b.DeletedBy = api.BackupDeleted, &at, by
	m.backup[id] = b
	return nil
}

func (m *Mem) SetBackupVerified(_ context.Context, id string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.backup[id]
	if !ok {
		return ErrNotFound
	}
	at = at.UTC()
	b.VerifiedAt = &at
	m.backup[id] = b
	return nil
}

// ---------- backup policies ----------

func (m *Mem) PutBackupPolicy(_ context.Context, p api.BackupPolicy) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p.UpdatedAt = p.UpdatedAt.UTC()
	m.policy[[3]string{string(p.Env), p.Hostname, p.Engine}] = p
	return nil
}

func (m *Mem) GetBackupPolicy(_ context.Context, env api.Env, hostname, engine string) (api.BackupPolicy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.policy[[3]string{string(env), hostname, engine}]
	if !ok {
		return p, ErrNotFound
	}
	return p, nil
}

func (m *Mem) ListBackupPolicies(_ context.Context, env api.Env) ([]api.BackupPolicy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.BackupPolicy
	for _, p := range m.policy {
		if env == "" || p.Env == env {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Env != b.Env {
			return a.Env < b.Env
		}
		if a.Hostname != b.Hostname {
			return a.Hostname < b.Hostname
		}
		return a.Engine < b.Engine
	})
	return out, nil
}

func (m *Mem) DeleteBackupPolicy(_ context.Context, env api.Env, hostname, engine string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [3]string{string(env), hostname, engine}
	if _, ok := m.policy[k]; !ok {
		return ErrNotFound
	}
	delete(m.policy, k)
	return nil
}

func (m *Mem) PutGlobalSecret(_ context.Context, name, createdBy string, at time.Time, seal SealFunc) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := 1
	for _, r := range m.gsecs {
		if r.Name == name && r.Version >= v {
			v = r.Version + 1
		}
	}
	keyID, w, ct, err := seal(v)
	if err != nil {
		return 0, err
	}
	m.gsecs = append(m.gsecs, SecretRecord{Name: name, Version: v, KeyID: keyID, WrappedDEK: w, Ciphertext: ct,
		CreatedBy: createdBy, CreatedAt: at})
	return v, nil
}

func (m *Mem) GetGlobalSecret(_ context.Context, name string, version int) (SecretRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var best *SecretRecord
	for i := range m.gsecs {
		r := &m.gsecs[i]
		if r.Name != name {
			continue
		}
		if (version == 0 && (best == nil || r.Version > best.Version)) || r.Version == version {
			best = r
		}
	}
	if best == nil {
		return SecretRecord{}, ErrNotFound
	}
	return *best, nil
}

// ---------- storages ----------

func (m *Mem) PutStorage(_ context.Context, st api.Storage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.storages == nil {
		m.storages = map[string]api.Storage{}
	}
	st.UpdatedAt = st.UpdatedAt.UTC()
	st.Note = truncate(st.Note, 500)
	m.storages[st.Name] = st
	return nil
}

func (m *Mem) GetStorage(_ context.Context, name string) (api.Storage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.storages[name]
	if !ok {
		return st, ErrNotFound
	}
	return st, nil
}

func (m *Mem) ListStorages(_ context.Context) ([]api.Storage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.Storage
	for _, st := range m.storages {
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (m *Mem) DeleteStorage(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.storages[name]; !ok {
		return ErrNotFound
	}
	delete(m.storages, name)
	return nil
}

func (m *Mem) PutStorageUsage(_ context.Context, day string, rows []api.StorageUsage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.usage[:0:0]
	for _, r := range m.usage {
		if r.Day != day {
			kept = append(kept, r)
		}
	}
	for _, r := range rows {
		r.Day = day
		kept = append(kept, r)
	}
	m.usage = kept
	return nil
}

func (m *Mem) ListStorageUsage(_ context.Context, since string) ([]api.StorageUsage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []api.StorageUsage
	for _, r := range m.usage {
		if r.Day >= since {
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Day != b.Day {
			return a.Day < b.Day
		}
		if a.Target != b.Target {
			return a.Target < b.Target
		}
		if a.Hostname != b.Hostname {
			return a.Hostname < b.Hostname
		}
		return a.Engine < b.Engine
	})
	return out, nil
}
