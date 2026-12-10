package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/configfile"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Engine configuration file history (DESIGN 8.2). The agents keep the copies in the bucket;
// the controller turns a reported change into an option diff for the audit log and Slack, and
// reads the copies for dbactl config.

// maxAuditOptions bounds the options kept in one audit entry.
const maxAuditOptions = 100

func (s *Server) handleAgentConfigChange(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	var ch api.ConfigChange
	if !readJSON(w, r, &ch) {
		return
	}
	prefix := configfile.Prefix(string(a.Env), a.Hostname, ch.Engine)
	switch {
	case configfile.Name(ch.Engine) == "":
		writeErr(w, http.StatusBadRequest, "unknown engine")
		return
	case ch.Change != api.ConfigInitial && ch.Change != api.ConfigModified && ch.Change != api.ConfigCreated && ch.Change != api.ConfigDeleted:
		writeErr(w, http.StatusBadRequest, "change must be initial, modified, created or deleted")
		return
	case !strings.HasPrefix(ch.NewKey, prefix+"history/") || strings.Contains(ch.NewKey, ".."),
		ch.OldKey != "" && (!strings.HasPrefix(ch.OldKey, prefix+"history/") || strings.Contains(ch.OldKey, "..")):
		writeErr(w, http.StatusBadRequest, "keys outside "+prefix+"history/")
		return
	}
	// the outbox may deliver a change twice (the answer was lost): report it once
	if _, dup := s.configSeen.LoadOrStore(ch.NewKey, true); dup {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	ctx := r.Context()
	var opts []api.ConfigOption
	summary := ""
	switch ch.Change {
	case api.ConfigInitial:
		summary = "first copy"
	case api.ConfigDeleted:
		summary = "the file was deleted"
	default:
		d := s.diffKeys(ctx, ch.Engine, ch.OldKey, ch.NewKey, false)
		opts = d.Options
		if summary = configfile.Summary(opts, 5); d.Error != "" {
			summary = "no option diff: " + d.Error
		}
	}
	by := "by hand"
	if ch.JobID != "" {
		by = "by job " + ch.JobID
	}
	params := map[string]any{"engine": ch.Engine, "path": ch.Path, "change": ch.Change, "job_id": ch.JobID,
		"key": ch.NewKey, "old_key": ch.OldKey, "sha256": ch.SHA256, "summary": summary}
	if len(opts) > 0 {
		params["options"] = opts[:min(len(opts), maxAuditOptions)]
	}
	s.audit(ctx, "agent:"+a.Hostname, "config.changed", a.Hostname, a.Env, params)
	if ch.Change != api.ConfigInitial { // a new host or the start of the history is no news
		sev := notify.Info
		if ch.JobID == "" && a.Env == api.EnvProd {
			sev = notify.Warning
		}
		s.alerts.Notify(notify.Event{Env: a.Env, Severity: sev, Text: fmt.Sprintf("%s: %s %s %s (%s): %s",
			a.Hostname, ch.Path, ch.Change, by, ch.DetectedAt.UTC().Format(time.RFC3339), summary)})
	}
	w.WriteHeader(http.StatusNoContent)
}

// readSnapshot reads one copy.
func readSnapshot(ctx context.Context, b *s3store.Store, key string) (api.ConfigSnapshot, error) {
	var snap api.ConfigSnapshot
	raw, err := b.Get(ctx, key)
	if err != nil {
		return snap, err
	}
	if err := json.Unmarshal(raw, &snap); err != nil {
		return snap, fmt.Errorf("%s: %w", key, err)
	}
	if snap.Key == "" {
		snap.Key = key
	}
	return snap, nil
}

func entryOf(s api.ConfigSnapshot) api.ConfigEntry {
	return api.ConfigEntry{Key: s.Key, DetectedAt: s.DetectedAt, Change: s.Change, SHA256: s.SHA256, JobID: s.JobID}
}

// diffKeys compares two copies; errors go into the result.
func (s *Server) diffKeys(ctx context.Context, engine, from, to string, unified bool) api.ConfigDiff {
	var d api.ConfigDiff
	bucket, err := s.requireBucket(ctx)
	if err != nil {
		d.Error = err.Error()
		return d
	}
	var a, b api.ConfigSnapshot
	if from != "" {
		if a, err = readSnapshot(ctx, bucket, from); err != nil {
			d.Error = err.Error()
			return d
		}
	}
	if b, err = readSnapshot(ctx, bucket, to); err != nil {
		d.Error = err.Error()
		return d
	}
	return diffSnapshots(engine, a, b, unified)
}

func diffSnapshots(engine string, a, b api.ConfigSnapshot, unified bool) api.ConfigDiff {
	d := api.ConfigDiff{From: entryOf(a), To: entryOf(b)}
	oa, errA := configfile.Options(engine, a.Content)
	ob, errB := configfile.Options(engine, b.Content)
	switch {
	case errA != nil:
		d.Error = errA.Error()
	case errB != nil:
		d.Error = errB.Error()
	default:
		d.Options = configfile.Diff(oa, ob)
	}
	if d.Options == nil {
		d.Options = []api.ConfigOption{}
	}
	if unified {
		d.Unified = configfile.Unified(a.Content, b.Content, nameOf(a), nameOf(b))
	}
	return d
}

func nameOf(s api.ConfigSnapshot) string {
	if s.Key == "" {
		return "/dev/null"
	}
	return s.Path + " " + s.DetectedAt.UTC().Format(configfile.TimeFormat)
}

// configHost resolves ?host= and ?engine= of an operator request (viewer of the host's env).
func (s *Server) configHost(w http.ResponseWriter, r *http.Request) (api.Agent, string, *s3store.Store, bool) {
	q := r.URL.Query()
	a, err := s.store.GetAgentByHostname(r.Context(), q.Get("host"))
	if err != nil || !opFrom(r).can(a.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "no agent registered for host "+q.Get("host"))
		return a, "", nil, false
	}
	engine := q.Get("engine")
	if configfile.Name(engine) == "" {
		writeErr(w, http.StatusBadRequest, "engine must be mysql or mongodb")
		return a, "", nil, false
	}
	bucket, err := s.requireBucket(r.Context())
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return a, "", nil, false
	}
	return a, engine, bucket, true
}

// history lists the copies of a file, oldest first.
func history(ctx context.Context, b *s3store.Store, prefix string) ([]s3store.Object, error) {
	objs, err := b.List(ctx, prefix+"history/")
	if err != nil {
		return nil, err
	}
	sort.Slice(objs, func(i, j int) bool { return objs[i].Key < objs[j].Key })
	return objs, nil
}

// handleConfigHistory: GET /v1/config/history?host=&engine=&since=<RFC 3339>
func (s *Server) handleConfigHistory(w http.ResponseWriter, r *http.Request) {
	a, engine, bucket, ok := s.configHost(w, r)
	if !ok {
		return
	}
	var since time.Time
	if v := r.URL.Query().Get("since"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "since: want RFC 3339")
			return
		}
		since = t
	}
	ctx := r.Context()
	objs, err := history(ctx, bucket, configfile.Prefix(string(a.Env), a.Hostname, engine))
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	out := []api.ConfigEntry{}
	for _, o := range objs {
		if t, ok := configfile.HistoryTime(o.Key); ok && t.Before(since) {
			continue
		}
		snap, err := readSnapshot(ctx, bucket, o.Key)
		if err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		out = append(out, entryOf(snap))
	}
	writeJSON(w, http.StatusOK, out)
}

// resolve finds the copy an operator means: "" is the current copy, a backup id is the copy
// the backup was taken with, a time (20261210T031500Z or RFC 3339) is the copy in effect then.
func (s *Server) resolveCopy(ctx context.Context, a api.Agent, engine, at, backupID string, b *s3store.Store) (string, error) {
	prefix := configfile.Prefix(string(a.Env), a.Hostname, engine)
	var when time.Time
	switch {
	case backupID != "":
		bk, err := s.store.GetBackup(ctx, backupID)
		if err != nil || bk.Manifest.Hostname != a.Hostname || bk.Manifest.Engine != engine {
			return "", fmt.Errorf("backup %s is not a %s backup of %s", backupID, engine, a.Hostname)
		}
		if bk.Manifest.ConfigKey != "" {
			return bk.Manifest.ConfigKey, nil
		}
		when = bk.Manifest.StartedAt // taken before the history: the copy in effect then, if any
	case at == "":
		snap, err := readSnapshot(ctx, b, configfile.CurrentKey(prefix))
		if errors.Is(err, s3store.ErrNotFound) {
			return "", fmt.Errorf("no copy of %s on %s yet", configfile.Name(engine), a.Hostname)
		}
		if err != nil {
			return "", err
		}
		return snap.Key, nil
	default:
		t, err := time.Parse(configfile.TimeFormat, at)
		if err != nil {
			if t, err = time.Parse(time.RFC3339, at); err != nil {
				return "", fmt.Errorf("%q: want %s or RFC 3339", at, configfile.TimeFormat)
			}
		}
		when = t
	}
	objs, err := history(ctx, b, prefix)
	if err != nil {
		return "", err
	}
	key := ""
	for _, o := range objs {
		if t, ok := configfile.HistoryTime(o.Key); ok && !t.After(when) {
			key = o.Key
		}
	}
	if key == "" {
		return "", fmt.Errorf("no copy of %s on %s at %s", configfile.Name(engine), a.Hostname, when.UTC().Format(time.RFC3339))
	}
	return key, nil
}

// handleConfigShow: GET /v1/config/show?host=&engine=[&at=|&backup=]
func (s *Server) handleConfigShow(w http.ResponseWriter, r *http.Request) {
	a, engine, bucket, ok := s.configHost(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	key, err := s.resolveCopy(r.Context(), a, engine, q.Get("at"), q.Get("backup"), bucket)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	snap, err := readSnapshot(r.Context(), bucket, key)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

// handleConfigDiff: GET /v1/config/diff?host=&engine=&from=&to=[&unified=1]; to "" is the
// current copy.
func (s *Server) handleConfigDiff(w http.ResponseWriter, r *http.Request) {
	a, engine, bucket, ok := s.configHost(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	if q.Get("from") == "" {
		writeErr(w, http.StatusBadRequest, "from is required")
		return
	}
	ctx := r.Context()
	from, err := s.resolveCopy(ctx, a, engine, q.Get("from"), "", bucket)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	to, err := s.resolveCopy(ctx, a, engine, q.Get("to"), "", bucket)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.diffKeys(ctx, engine, from, to, q.Get("unified") == "1"))
}
