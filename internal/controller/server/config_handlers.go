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
	if ch.Location == "" { // agents before file backup step 3 write to the bucket only
		ch.Location = api.LocationS3
	}
	local := ch.Location == api.LocationLocal || ch.Location == api.LocationBoth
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
	case ch.Location != api.LocationS3 && ch.Location != api.LocationLocal && ch.Location != api.LocationBoth:
		writeErr(w, http.StatusBadRequest, "location must be s3, local or both")
		return
	case local && (!strings.HasPrefix(ch.LocalPath, "/") || strings.Contains(ch.LocalPath, "..") || len(ch.LocalPath) > 255),
		!local && ch.LocalPath != "":
		writeErr(w, http.StatusBadRequest, "local_path is the absolute directory of a local copy")
		return
	case ch.Storage != "" && (ch.Location == api.LocationLocal || !storageNameRe.MatchString(ch.Storage)):
		writeErr(w, http.StatusBadRequest, "storage names the S3 storage of the copy")
		return
	case ch.Location == api.LocationLocal && ch.Copy == nil:
		writeErr(w, http.StatusBadRequest, "a local copy comes with the copy itself")
		return
	case ch.Copy != nil && (ch.Copy.Key != ch.NewKey || ch.Copy.Path != ch.Path || len(ch.Copy.Content) > 2*catalog.ConfMaxSize):
		writeErr(w, http.StatusBadRequest, "copy: not the reported copy, or too large")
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
		DetectedAt: ch.DetectedAt, Location: ch.Location, Storage: ch.Storage, LocalPath: ch.LocalPath, Bytes: ch.Bytes, Snapshot: localCopy(ch)}); err != nil {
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
	by := "직접"
	if ch.JobID != "" {
		by = "실행 " + ch.JobID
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
		l := confLine{path: ch.Path}
		l.text, l.body = notify.Sprintf("%s (%s, %s, %s): %s", ch.Path, confChangeKo(ch.Change), by, kst(ch.DetectedAt), summary)
		s.confNotifyLater(a, sev, l)
	}
	w.WriteHeader(http.StatusNoContent)
}

// localCopy is the copy the controller keeps itself: one with no S3 copy.
func localCopy(ch api.ConfigChange) *api.ConfigSnapshot {
	if ch.Location != api.LocationLocal {
		return nil
	}
	return ch.Copy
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
	var a, b api.ConfigSnapshot
	var err error
	if from != "" {
		if a, err = s.readConfCopy(ctx, from); err != nil {
			d.Error = err.Error()
			return d
		}
	}
	if b, err = s.readConfCopy(ctx, to); err != nil {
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
			return confTarget{}, errors.New("engine must be mysql, mongodb or mssql")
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
func (s *Server) configHost(w http.ResponseWriter, r *http.Request) (api.Agent, confTarget, bool) {
	q := r.URL.Query()
	a, err := s.store.GetAgentByHostname(r.Context(), q.Get("host"))
	if err != nil || !opFrom(r).can(a.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "no agent registered for host "+q.Get("host"))
		return a, confTarget{}, false
	}
	t, err := s.confTargetOf(r.Context(), a, q.Get("engine"), q.Get("path"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return a, t, false
	}
	return a, t, true
}

// history lists the copies of a file in a store, oldest first.
func history(ctx context.Context, b *s3store.Store, prefix string) ([]s3store.Object, error) {
	objs, err := b.List(ctx, prefix+"history/")
	if err != nil {
		return nil, err
	}
	sort.Slice(objs, func(i, j int) bool { return objs[i].Key < objs[j].Key })
	return objs, nil
}

// entryOfCopy is the history entry of a recorded copy.
func entryOfCopy(c api.ConfCopy) api.ConfigEntry {
	return api.ConfigEntry{Key: c.Key, DetectedAt: c.DetectedAt, Change: c.Change, SHA256: c.SHA256, JobID: c.JobID, Kind: c.Kind,
		SetID: c.SetID, Package: c.Package, Path: c.Path, Location: c.LocationName()}
}

// confHistory lists the copies of a host's file, oldest first: those the controller recorded,
// wherever they are kept (docs/conf-backup-redesign.md 6.3, 8), and the older ones only the
// default bucket has (read from there).
func (s *Server) confHistory(ctx context.Context, a api.Agent, t confTarget) ([]api.ConfigEntry, error) {
	byKey := map[string]api.ConfigEntry{}
	f := store.ConfCopyFilter{Hostname: a.Hostname, Path: t.Path, Live: true, All: true}
	rows, err := s.store.ListConfCopies(ctx, f)
	if err != nil {
		return nil, err
	}
	for _, c := range rows {
		if strings.HasPrefix(c.Key, t.Prefix+"history/") {
			byKey[c.Key] = entryOfCopy(c)
		}
	}
	b, err := s.backupBucket(ctx)
	if err != nil {
		return nil, err
	}
	if b != nil {
		objs, err := history(ctx, b, t.Prefix)
		if err != nil {
			return nil, err
		}
		for _, o := range objs {
			if _, ok := byKey[o.Key]; ok {
				continue
			}
			if c, err := s.store.GetConfCopy(ctx, o.Key); err == nil && c.DeletedAt != nil {
				continue // recorded as deleted: left over in the bucket
			}
			snap, err := readSnapshot(ctx, b, o.Key)
			if err != nil {
				return nil, err
			}
			e := entryOf(snap)
			e.Location = "s3:default"
			byKey[o.Key] = e
		}
	}
	out := make([]api.ConfigEntry, 0, len(byKey))
	for _, e := range byKey {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		ti, _ := configfile.HistoryTime(out[i].Key)
		tj, _ := configfile.HistoryTime(out[j].Key)
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return out[i].Key < out[j].Key
	})
	return out, nil
}

// readConfCopy reads one copy wherever it is kept: the controller's own record of a copy with no
// S3 copy (local only), the copy's S3 storage, else the default bucket (copies recorded before
// locations, or never recorded).
func (s *Server) readConfCopy(ctx context.Context, key string) (api.ConfigSnapshot, error) {
	c, err := s.store.GetConfCopy(ctx, key)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return api.ConfigSnapshot{}, err
	}
	known := err == nil
	if known && c.Snapshot != nil && !c.HasS3() {
		snap := *c.Snapshot
		if snap.Key == "" {
			snap.Key = key
		}
		return snap, nil
	}
	if known && !c.HasS3() {
		return api.ConfigSnapshot{}, fmt.Errorf("%s is kept on %s only (local:%s)", key, c.Hostname, c.LocalPath)
	}
	var b *s3store.Store
	if known && c.Storage != "" {
		b, err = s.storeOf(ctx, api.ManifestCopy{Location: api.LocationS3, Storage: c.Storage})
	} else {
		b, err = s.requireBucket(ctx)
	}
	if err != nil {
		return api.ConfigSnapshot{}, err
	}
	return readSnapshot(ctx, b, key)
}

// handleConfigHistory: GET /v1/config/history?host=&engine=&since=<RFC 3339>
func (s *Server) handleConfigHistory(w http.ResponseWriter, r *http.Request) {
	a, t, ok := s.configHost(w, r)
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
	all, err := s.confHistory(r.Context(), a, t)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	out := []api.ConfigEntry{}
	for _, e := range all {
		if t, ok := configfile.HistoryTime(e.Key); ok && t.Before(since) {
			continue
		}
		out = append(out, e)
	}
	writeJSON(w, http.StatusOK, out)
}

// resolve finds the copy an operator means: "" is the current copy (the newest automatic one),
// a backup id is the copy the backup was taken with, a time (20261210T031500Z or RFC 3339) is
// the copy in effect then.
func (s *Server) resolveCopy(ctx context.Context, a api.Agent, t confTarget, at, backupID string) (string, error) {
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
	default:
		t, err := time.Parse(configfile.TimeFormat, at)
		if err != nil {
			if t, err = time.Parse(time.RFC3339, at); err != nil {
				return "", fmt.Errorf("%q: want %s or RFC 3339", at, configfile.TimeFormat)
			}
		}
		when = t
	}
	hist, err := s.confHistory(ctx, a, t)
	if err != nil {
		return "", err
	}
	key := ""
	for _, e := range hist {
		switch {
		case at == "" && backupID == "":
			if e.Kind == api.ConfAuto || e.Kind == "" {
				key = e.Key
			}
		default:
			if ht, ok := configfile.HistoryTime(e.Key); ok && !ht.After(when) {
				key = e.Key
			}
		}
	}
	switch {
	case key != "":
		return key, nil
	case at == "" && backupID == "":
		return "", fmt.Errorf("no copy of %s on %s yet", t.name(), a.Hostname)
	}
	return "", fmt.Errorf("no copy of %s on %s at %s", t.name(), a.Hostname, when.UTC().Format(time.RFC3339))
}

// handleConfigShow: GET /v1/config/show?host=&engine=[&at=|&backup=]
func (s *Server) handleConfigShow(w http.ResponseWriter, r *http.Request) {
	a, t, ok := s.configHost(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	key, err := s.resolveCopy(r.Context(), a, t, q.Get("at"), q.Get("backup"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	snap, err := s.readConfCopy(r.Context(), key)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

// handleConfigDiff: GET /v1/config/diff?host=&engine=&from=&to=[&unified=1]; to "" is the
// current copy.
func (s *Server) handleConfigDiff(w http.ResponseWriter, r *http.Request) {
	a, t, ok := s.configHost(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	if q.Get("from") == "" {
		writeErr(w, http.StatusBadRequest, "from is required")
		return
	}
	ctx := r.Context()
	from, err := s.resolveCopy(ctx, a, t, q.Get("from"), "")
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	to, err := s.resolveCopy(ctx, a, t, q.Get("to"), "")
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.diffKeys(ctx, from, to, q.Get("unified") == "1"))
}

// confChangeKo is a conf change kind in Slack's words.
func confChangeKo(c string) string {
	switch c {
	case api.ConfigInitial:
		return "첫 사본"
	case api.ConfigModified:
		return "수정"
	case api.ConfigCreated:
		return "다시 생김"
	case api.ConfigDeleted:
		return "삭제"
	}
	return c
}
