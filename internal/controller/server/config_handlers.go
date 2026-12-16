package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	pathpkg "path"
	"sort"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/configfile"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/store"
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
	if ch.Package == "" { // agents before conf backup step 2 report the engines' files only
		ch.Package = ch.Engine
	}
	prefix := configfile.FilePrefix(string(a.Env), a.Hostname, ch.Package, ch.Path, ch.Engine)
	if ch.Kind == "" {
		ch.Kind = api.ConfAuto
	}
	auto := ch.Kind == api.ConfAuto
	switch {
	case ch.Engine != "" && configfile.Name(ch.Engine) == "":
		writeErr(w, http.StatusBadRequest, "unknown engine")
		return
	case ch.Engine == "" && !confPackage(ch.Package):
		writeErr(w, http.StatusBadRequest, "unknown package "+ch.Package)
		return
	case ch.Path == "" || strings.Contains(ch.Path, ".."):
		writeErr(w, http.StatusBadRequest, "path is required")
		return
	case ch.Engine == "" && configfile.Forbidden(ch.Path) != "": // an engine's file is at its configured path
		writeErr(w, http.StatusBadRequest, ch.Path+": "+configfile.Forbidden(ch.Path))
		return
	case ch.Kind != api.ConfAuto && ch.Kind != api.ConfManual && ch.Kind != api.ConfBackup:
		writeErr(w, http.StatusBadRequest, "kind must be auto, manual or backup")
		return
	case auto && ch.Change != api.ConfigInitial && ch.Change != api.ConfigModified && ch.Change != api.ConfigCreated && ch.Change != api.ConfigDeleted:
		writeErr(w, http.StatusBadRequest, "change must be initial, modified, created or deleted")
		return
	case !auto && ch.Change != api.ConfigCopied:
		writeErr(w, http.StatusBadRequest, "a manual or backup copy has change copied")
		return
	case (ch.Kind == api.ConfManual) != (ch.SetID != ""):
		writeErr(w, http.StatusBadRequest, "set_id names the manual file backup of a manual copy, and only of one")
		return
	case !strings.HasPrefix(ch.NewKey, prefix+"history/") || strings.Contains(ch.NewKey, ".."),
		ch.OldKey != "" && (!strings.HasPrefix(ch.OldKey, prefix+"history/") || strings.Contains(ch.OldKey, "..")):
		writeErr(w, http.StatusBadRequest, "keys outside "+prefix+"history/")
		return
	}
	ctx := r.Context()
	if ch.SetID != "" {
		if cs, err := s.store.GetConfSet(ctx, ch.SetID); err != nil || cs.Hostname != a.Hostname {
			writeErr(w, http.StatusBadRequest, "no file backup "+ch.SetID+" of "+a.Hostname)
			return
		}
	}
	// the record first: a repeated report replaces it with the same values
	if err := s.store.PutConfCopy(ctx, api.ConfCopy{Key: ch.NewKey, Env: a.Env, Hostname: a.Hostname, Engine: ch.Engine,
		Package: ch.Package, Path: ch.Path, Kind: ch.Kind, SetID: ch.SetID, Change: ch.Change, JobID: ch.JobID, SHA256: ch.SHA256,
		DetectedAt: ch.DetectedAt}); err != nil {
		s.storeErr(w, err)
		return
	}
	// the outbox may deliver a change twice (the answer was lost): report it once
	if _, dup := s.configSeen.LoadOrStore(ch.NewKey, true); dup || !auto {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var opts []api.ConfigOption
	summary := ""
	switch ch.Change {
	case api.ConfigInitial:
		summary = "first copy"
	case api.ConfigDeleted:
		summary = "the file was deleted"
	default:
		d := s.diffKeys(ctx, ch.OldKey, ch.NewKey, false)
		opts = d.Options
		switch summary = configfile.Summary(opts, 5); {
		case d.Error != "":
			summary = "no option diff: " + d.Error
		case d.Lines != "":
			summary = d.Lines
		}
	}
	by := "by hand"
	if ch.JobID != "" {
		by = "by job " + ch.JobID
	}
	params := map[string]any{"engine": ch.Engine, "package": ch.Package, "path": ch.Path, "change": ch.Change, "job_id": ch.JobID,
		"key": ch.NewKey, "old_key": ch.OldKey, "sha256": ch.SHA256, "summary": summary}
	if len(opts) > 0 {
		params["options"] = opts[:min(len(opts), maxAuditOptions)]
	}
	s.audit(ctx, "agent:"+a.Hostname, "config.changed", a.Hostname, a.Env, params)
	// Slack for a change by hand only: a job's change is in its job and the audit log, and a new
	// host or the start of the history is no news (docs/conf-backup-redesign.md 5.1)
	if sev, ok := s.confNotify(ctx, a, ch); ok {
		s.confNotifyLater(a, sev, fmt.Sprintf("%s %s %s (%s): %s", ch.Path, ch.Change, by, ch.DetectedAt.UTC().Format(time.RFC3339), summary))
	}
	w.WriteHeader(http.StatusNoContent)
}

// confNotify is the Slack severity of a change, if it is reported: by hand, not the first copy,
// and the server's policy does not turn it off.
func (s *Server) confNotify(ctx context.Context, a api.Agent, ch api.ConfigChange) (notify.Severity, bool) {
	if ch.Change == api.ConfigInitial || ch.JobID != "" {
		return "", false
	}
	p, err := s.effectiveConfPolicy(ctx, a.Env, a.Hostname)
	if err != nil {
		p = api.DefaultConfPolicy(a.Env, a.Hostname)
	}
	switch p.NotifyOf(ch.Path) { // the file's own level, else the server's (5.5)
	case api.ConfNotifyOff:
		return "", false
	case api.ConfNotifyInfo:
		return notify.Info, true
	case api.ConfNotifyWarning:
		return notify.Warning, true
	}
	if a.Env == api.EnvProd {
		return notify.Warning, true
	}
	return notify.Info, true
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
	kind := s.Kind
	if kind == "" {
		kind = api.ConfAuto
	}
	pkg := s.Package
	if pkg == "" {
		pkg = s.Engine
	}
	return api.ConfigEntry{Key: s.Key, DetectedAt: s.DetectedAt, Change: s.Change, SHA256: s.SHA256, JobID: s.JobID, Kind: kind, SetID: s.SetID,
		Package: pkg, Path: s.Path}
}

// formatOf is a copy's format: the engine's for copies of the engines' files.
func formatOf(s api.ConfigSnapshot) string {
	if s.Format != "" {
		return s.Format
	}
	return configfile.EngineFormat(s.Engine)
}

// confPackage says whether a package may report conf copies.
func confPackage(p string) bool {
	if p == catalog.ExtraPackage {
		return true
	}
	for _, c := range catalog.ConfPackages() {
		if c == p {
			return true
		}
	}
	return false
}

// diffKeys compares two copies; errors go into the result.
func (s *Server) diffKeys(ctx context.Context, from, to string, unified bool) api.ConfigDiff {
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
	return diffSnapshots(a, b, unified)
}

func diffSnapshots(a, b api.ConfigSnapshot, unified bool) api.ConfigDiff {
	d := api.ConfigDiff{From: entryOf(a), To: entryOf(b)}
	format := formatOf(b)
	if format == "" {
		format = formatOf(a)
	}
	if !configfile.HasOptions(format) { // text: lines only
		d.Options = []api.ConfigOption{}
		d.Unified = configfile.Unified(a.Content, b.Content, nameOf(a), nameOf(b))
		d.Lines = lineSummary(d.Unified)
		if !unified {
			d.Unified = ""
		}
		return d
	}
	oa, errA := configfile.OptionsAs(format, a.Content)
	ob, errB := configfile.OptionsAs(format, b.Content)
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

// lineSummary counts the lines a unified diff adds and removes.
func lineSummary(u string) string {
	add, del := 0, 0
	for _, l := range strings.Split(u, "\n") {
		switch {
		case strings.HasPrefix(l, "+++"), strings.HasPrefix(l, "---"):
		case strings.HasPrefix(l, "+"):
			add++
		case strings.HasPrefix(l, "-"):
			del++
		}
	}
	return fmt.Sprintf("%d line(s) added, %d removed (text file: no options)", add, del)
}

func nameOf(s api.ConfigSnapshot) string {
	if s.Key == "" {
		return "/dev/null"
	}
	return s.Path + " " + s.DetectedAt.UTC().Format(configfile.TimeFormat)
}

// confTarget is the file of a host an operator request reads.
type confTarget struct {
	Engine  string // the engine whose server file it is
	Package string
	Path    string // "" when named by its engine and never recorded
	Prefix  string
}

func (t confTarget) name() string {
	if t.Path != "" {
		return t.Path
	}
	return configfile.Name(t.Engine)
}

// confTargetOf finds a host's file by engine or path. A path is looked up in the copies the
// controller recorded, then in the catalog; a file of no package is an extra path.
func (s *Server) confTargetOf(ctx context.Context, a api.Agent, engine, path string) (confTarget, error) {
	if engine != "" {
		if configfile.Name(engine) == "" {
			return confTarget{}, errors.New("engine must be mysql or mongodb")
		}
		t := confTarget{Engine: engine, Package: engine, Prefix: configfile.Prefix(string(a.Env), a.Hostname, engine)}
		if cs, err := s.store.ListConfCopies(ctx, store.ConfCopyFilter{Hostname: a.Hostname, Path: path, Limit: 1}); err == nil && len(cs) > 0 && cs[0].Engine == engine {
			t.Path = cs[0].Path
		}
		return t, nil
	}
	if !strings.HasPrefix(path, "/") || strings.Contains(path, "..") {
		return confTarget{}, errors.New("engine or an absolute path is required")
	}
	if cs, err := s.store.ListConfCopies(ctx, store.ConfCopyFilter{Hostname: a.Hostname, Path: path, Limit: 1}); err == nil && len(cs) > 0 {
		return confTarget{Engine: cs[0].Engine, Package: cs[0].Package, Path: path, Prefix: configfile.PrefixOf(cs[0].Key)}, nil
	}
	pkg, eng := catalogPackage(path)
	return confTarget{Engine: eng, Package: pkg, Path: path, Prefix: configfile.FilePrefix(string(a.Env), a.Hostname, pkg, path, eng)}, nil
}

// catalogPackage is the package whose catalog lists path (and the engine if it is an engine's
// server file), or the extra package.
func catalogPackage(p string) (pkg, engine string) {
	for _, f := range catalog.ConfFiles {
		if f.Path == p || globMatch(f.Path, p) {
			return f.Package, f.Engine
		}
	}
	return catalog.ExtraPackage, ""
}

func globMatch(pattern, name string) bool {
	if !strings.ContainsAny(pattern, "*?[") {
		return false
	}
	pat, nm := strings.Split(pattern, "/"), strings.Split(name, "/")
	var match func(pat, nm []string) bool
	match = func(pat, nm []string) bool {
		for len(pat) > 0 {
			if pat[0] == "**" {
				for i := 0; i <= len(nm); i++ {
					if match(pat[1:], nm[i:]) {
						return true
					}
				}
				return false
			}
			if len(nm) == 0 {
				return false
			}
			if ok, _ := pathpkg.Match(pat[0], nm[0]); !ok {
				return false
			}
			pat, nm = pat[1:], nm[1:]
		}
		return len(nm) == 0
	}
	return match(pat, nm)
}

// configHost resolves ?host= and ?engine= or ?path= of an operator request (viewer of the host's
// env).
func (s *Server) configHost(w http.ResponseWriter, r *http.Request) (api.Agent, confTarget, *s3store.Store, bool) {
	q := r.URL.Query()
	a, err := s.store.GetAgentByHostname(r.Context(), q.Get("host"))
	if err != nil || !opFrom(r).can(a.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "no agent registered for host "+q.Get("host"))
		return a, confTarget{}, nil, false
	}
	t, err := s.confTargetOf(r.Context(), a, q.Get("engine"), q.Get("path"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return a, t, nil, false
	}
	bucket, err := s.requireBucket(r.Context())
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return a, t, nil, false
	}
	return a, t, bucket, true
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
	_, t, bucket, ok := s.configHost(w, r)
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
	objs, err := history(ctx, bucket, t.Prefix)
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
func (s *Server) resolveCopy(ctx context.Context, a api.Agent, t confTarget, at, backupID string, b *s3store.Store) (string, error) {
	prefix := t.Prefix
	var when time.Time
	switch {
	case backupID != "":
		bk, err := s.store.GetBackup(ctx, backupID)
		if err != nil || bk.Manifest.Hostname != a.Hostname {
			return "", fmt.Errorf("backup %s is not a backup of %s", backupID, a.Hostname)
		}
		for _, c := range bk.Manifest.ConfSet {
			if c.Path == t.Path && t.Path != "" {
				return c.Key, nil
			}
		}
		if t.Engine == "" || bk.Manifest.Engine != t.Engine {
			return "", fmt.Errorf("backup %s has no copy of %s", backupID, t.name())
		}
		if bk.Manifest.ConfigKey != "" {
			return bk.Manifest.ConfigKey, nil
		}
		when = bk.Manifest.StartedAt // taken before the history: the copy in effect then, if any
	case at == "":
		snap, err := readSnapshot(ctx, b, configfile.CurrentKey(prefix))
		if errors.Is(err, s3store.ErrNotFound) {
			return "", fmt.Errorf("no copy of %s on %s yet", t.name(), a.Hostname)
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
		return "", fmt.Errorf("no copy of %s on %s at %s", t.name(), a.Hostname, when.UTC().Format(time.RFC3339))
	}
	return key, nil
}

// handleConfigShow: GET /v1/config/show?host=&engine=[&at=|&backup=]
func (s *Server) handleConfigShow(w http.ResponseWriter, r *http.Request) {
	a, t, bucket, ok := s.configHost(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	key, err := s.resolveCopy(r.Context(), a, t, q.Get("at"), q.Get("backup"), bucket)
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
	a, t, bucket, ok := s.configHost(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	if q.Get("from") == "" {
		writeErr(w, http.StatusBadRequest, "from is required")
		return
	}
	ctx := r.Context()
	from, err := s.resolveCopy(ctx, a, t, q.Get("from"), "", bucket)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	to, err := s.resolveCopy(ctx, a, t, q.Get("to"), "", bucket)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.diffKeys(ctx, from, to, q.Get("unified") == "1"))
}
