package server

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/configfile"
	"github.com/bylee5/dbaagent/internal/controller/policy"
)

// The conf backup page (docs/webui.md 6.5, docs/conf-backup-redesign.md 10). Its automatic tab
// shows a server's engine configuration file, its copies newest first with who changed it, and
// two copies compared option by option or as a unified diff; secrets arrive masked from the
// agent (DESIGN 8.2). The manual and policy tabs are in web_conf.go.

const configRows = 30

type hostLink struct {
	Host string
	Env  api.Env
	On   bool
}

// fileLink is one file of the selected server.
type fileLink struct {
	api.ConfFile
	URL, Name string
	On        bool
}

type configRow struct {
	api.ConfigEntry
	Who, WhoClass, JobType string
	Sum                    string
	Sel                    bool
	RestoreURL             string // this copy against the newest one with the restore form open; "" = nothing to restore
}

type diffLine struct{ Text, Class string }

// configOverviewRow is one file of one server on the page without a server (every server's files).
type configOverviewRow struct {
	api.ConfFile
	Host string
	Env  api.Env
	Name string
	URL  string
}

type configView struct {
	Hosts         []hostLink
	AllServers    bool                // no server asked for: Overview lists every server's files
	Overview      []configOverviewRow // newest copy first
	Files         []fileLink
	Host, Engine  string
	Path, Package string
	Env           api.Env
	File          string
	Rows          []configRow
	From, To      *configRow
	Options       []api.ConfigOption
	Lines         []diffLine
	Content       string
	View          string
	DiffError     string
	TextLines     string // a text file: no options, the line counts
	Error         string
	LastChecked   string
	OptionsURL    string
	DiffURL       string
	FileURL       string
	HiddenEntries int
	// conf backup (docs/conf-backup-redesign.md 10)
	Tab         string // all (the history, every kind), auto (automatic copies only), manual
	TabQ        string // "&tab=auto" on the history's links while the auto button is pressed
	Errors      []string
	Policy      *api.ConfPolicy // the selected server's (history)
	Where       string          // where its copies go
	CanPolicy   bool
	CanBackup   bool
	Manual      *confManualView
	Restore     *confRestoreForm // the selected copies can be written back (docs/conf-backup-redesign.md 13)
	RestoreOpen bool             // ?restore=1: a row's 복원 button opened the page
}

// confRestoreForm writes one of the selected copies back to the file.
type confRestoreForm struct {
	Copies  []confRestoreCopy
	Unit    string // the service a restore may restart; "" = write only
	Confirm bool   // prod: the host name must be typed
	NowURL  string // the older selected copy against the newest one, when that is not the pair shown
}

type confRestoreCopy struct {
	Key, Label string
	Default    bool
}

func (s *Server) handleConfigPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	v := configView{Host: q.Get("host"), Engine: q.Get("engine"), Path: q.Get("path"), View: q.Get("view"), Tab: q.Get("tab"),
		RestoreOpen: q.Get("restore") == "1"}
	switch v.Tab {
	case "manual":
		s.confManualTab(r, &v)
		s.render(w, http.StatusOK, "layout", "config", s.appPage(r, "/config", v))
		return
	case "policy": // the policies moved to the 백업정책 menu: links shared before still open
		qq := cloneValues(q)
		qq.Set("tab", "file")
		http.Redirect(w, r, "/policies?"+qq.Encode(), http.StatusSeeOther)
		return
	case "auto":
		v.TabQ = "&tab=auto"
	default:
		v.Tab = "all"
	}
	if v.View != "diff" && v.View != "file" {
		v.View = "options"
	}
	var agents []api.Agent
	_ = s.apiGet(r, "/v1/agents", &agents)
	for _, a := range agents {
		if a.Inventory == nil {
			continue
		}
		if a.Hostname == v.Host {
			v.Env = a.Env
		}
		v.Hosts = append(v.Hosts, hostLink{Host: a.Hostname, Env: a.Env, On: a.Hostname == v.Host})
	}
	if v.Host == "" {
		// every server's files, newest copy first: pick one to see its history
		v.AllServers = true
		for _, h := range v.Hosts {
			var files []api.ConfFile
			_ = s.apiGet(r, "/v1/conf/files?host="+url.QueryEscape(h.Host), &files)
			for _, f := range files {
				row := configOverviewRow{ConfFile: f, Host: h.Host, Env: h.Env, Name: f.Path,
					URL: "/config?host=" + url.QueryEscape(h.Host) + "&path=" + url.QueryEscape(f.Path) + v.TabQ}
				if f.Engine != "" {
					row.URL = "/config?host=" + url.QueryEscape(h.Host) + "&engine=" + url.QueryEscape(f.Engine) + v.TabQ
					if row.Name == "" {
						row.Name = configfile.Name(f.Engine)
					}
				}
				v.Overview = append(v.Overview, row)
			}
		}
		sort.SliceStable(v.Overview, func(i, j int) bool { return v.Overview[i].Last.After(v.Overview[j].Last) })
		if len(v.Hosts) == 0 {
			v.Error = "설정 파일을 보관하는 서버가 없습니다."
		}
		s.render(w, http.StatusOK, "layout", "config", s.appPage(r, "/config", v))
		return
	}
	// the server's files: the one asked for, else the first (an engine's)
	var files []api.ConfFile
	_ = s.apiGet(r, "/v1/conf/files?host="+url.QueryEscape(v.Host), &files)
	for _, f := range files {
		fl := fileLink{ConfFile: f, Name: f.Path}
		if f.Engine != "" {
			fl.URL = "/config?host=" + url.QueryEscape(v.Host) + "&engine=" + url.QueryEscape(f.Engine) + v.TabQ
			if fl.Name == "" {
				fl.Name = configfile.Name(f.Engine)
			}
		} else {
			fl.URL = "/config?host=" + url.QueryEscape(v.Host) + "&path=" + url.QueryEscape(f.Path) + v.TabQ
		}
		if v.Engine == "" && v.Path == "" {
			v.Engine, v.Path = f.Engine, f.Path
			if f.Engine != "" {
				v.Path = ""
			}
		}
		fl.On = (v.Engine != "" && f.Engine == v.Engine) || (v.Engine == "" && v.Path != "" && f.Path == v.Path)
		if fl.On {
			v.Package, v.File = f.Package, fl.Name
		}
		v.Files = append(v.Files, fl)
	}
	if v.Engine == "" && v.Path == "" {
		v.Error = "이 서버에는 아직 파일 사본이 없습니다."
		s.render(w, http.StatusOK, "layout", "config", s.appPage(r, "/config", v))
		return
	}
	if v.File == "" {
		v.File = v.Path
		if v.Engine != "" {
			v.File = configfile.Name(v.Engine)
		}
	}
	if v.Package == "" {
		v.Package = v.Engine
	}
	var pols []api.ConfPolicy
	if err := s.apiGet(r, "/v1/conf-policies?host="+url.QueryEscape(v.Host), &pols); err == nil && len(pols) == 1 {
		v.Policy = &pols[0]
		v.Where = confWhereText(pols[0])
		v.CanPolicy = opFrom(r).can(pols[0].Env, api.RoleOperator)
		v.CanBackup = v.CanPolicy
	}
	base := "?host=" + url.QueryEscape(v.Host) + "&engine=" + url.QueryEscape(v.Engine)
	if v.Engine == "" {
		base = "?host=" + url.QueryEscape(v.Host) + "&path=" + url.QueryEscape(v.Path)
	}
	var hist []api.ConfigEntry
	if err := s.apiGet(r, "/v1/config/history"+base, &hist); err != nil {
		var ae *apiError
		if errors.As(err, &ae) {
			v.Error = ae.Msg
		} else {
			v.Error = err.Error()
		}
		s.render(w, http.StatusOK, "layout", "config", s.appPage(r, "/config", v))
		return
	}
	// newest first, the latest configRows
	for i, j := 0, len(hist)-1; i < j; i, j = i+1, j-1 {
		hist[i], hist[j] = hist[j], hist[i]
	}
	if len(hist) > configRows {
		v.HiddenEntries = len(hist) - configRows
		hist = hist[:configRows]
	}
	var jobs []api.Job
	_ = s.apiGet(r, "/v1/jobs?limit=500&host="+url.QueryEscape(v.Host), &jobs)
	jobType := map[string]string{}
	for _, j := range jobs {
		jobType[j.ID] = j.Type
	}
	ctx := r.Context()
	for i, e := range hist {
		row := configRow{ConfigEntry: e}
		switch {
		case e.Kind == api.ConfManual:
			row.Who, row.WhoClass = "수동 파일백업", "run"
		case e.Kind == api.ConfBackup:
			row.Who = "DB백업 때 사본"
		case e.JobID != "":
			row.Who, row.JobType = "Job", jobType[e.JobID]
		case e.Change == api.ConfigInitial:
			row.Who = "처음 확인"
		default:
			row.Who, row.WhoClass = "직접 수정", "warn"
		}
		switch {
		case i == len(hist)-1 && v.HiddenEntries == 0:
			row.Sum = "처음"
		case i < len(hist)-1:
			d := s.diffKeys(ctx, hist[i+1].Key, e.Key, false)
			row.Sum = changeCounts(d)
		}
		if v.Tab == "auto" && (e.Kind == api.ConfManual || e.Kind == api.ConfBackup) {
			continue // the auto button: automatic copies only (their change counts stay against the copy before)
		}
		v.Rows = append(v.Rows, row)
	}
	if len(v.Rows) > 0 {
		v.LastChecked = whenKST(v.Rows[0].DetectedAt)
		// each copy that differs from the newest one gets a 복원 button (docs/webui.md 6.5)
		if _, ok := canConfRestore(r, v.Env); ok {
			now := v.Rows[0]
			for i := 1; i < len(v.Rows); i++ {
				c := &v.Rows[i]
				if c.SHA256 == "" || c.Change == api.ConfigDeleted || c.SHA256 == now.SHA256 {
					continue
				}
				c.RestoreURL = "/config" + base + v.TabQ + "&from=" + url.QueryEscape(c.Key) + "&to=" + url.QueryEscape(now.Key) + "&restore=1#restore"
			}
		}
	}

	// the pair compared: ?from=&to= (keys), ?key= (a backup's copy), default the last change
	find := func(key string) int {
		for i, row := range v.Rows {
			if row.Key == key {
				return i
			}
		}
		return -1
	}
	from, to := find(q.Get("from")), find(q.Get("to"))
	if k := q.Get("key"); k != "" && to < 0 {
		to = find(k)
	}
	if to < 0 {
		to = 0
	}
	if from < 0 && to+1 < len(v.Rows) {
		from = to + 1
	}
	if from >= 0 && from < to { // keep from the older one
		from, to = to, from
	}
	if to < len(v.Rows) {
		v.Rows[to].Sel = true
		v.To = &v.Rows[to]
	}
	if from >= 0 && from < len(v.Rows) {
		v.Rows[from].Sel = true
		v.From = &v.Rows[from]
	}
	pair := base + v.TabQ
	if v.From != nil {
		pair += "&from=" + url.QueryEscape(v.From.Key)
	}
	if v.To != nil {
		pair += "&to=" + url.QueryEscape(v.To.Key)
	}
	v.OptionsURL, v.DiffURL, v.FileURL = "/config"+pair, "/config"+pair+"&view=diff", "/config"+pair+"&view=file"
	v.Restore = s.confRestoreFormOf(r, &v, base)
	switch {
	case v.To == nil:
	case v.View == "file" || v.From == nil:
		v.View = "file"
		if snap, err := s.readConfCopy(ctx, v.To.Key); err == nil {
			v.Content = snap.Content
		} else {
			v.DiffError = err.Error()
		}
	default:
		d := s.diffKeys(ctx, v.From.Key, v.To.Key, v.View == "diff")
		v.Options, v.DiffError, v.TextLines = d.Options, d.Error, d.Lines
		for _, l := range strings.Split(strings.TrimRight(d.Unified, "\n"), "\n") {
			cls := ""
			switch {
			case strings.HasPrefix(l, "+++"), strings.HasPrefix(l, "---"):
				cls = "dl-head"
			case strings.HasPrefix(l, "@@"):
				cls = "dl-hunk"
			case strings.HasPrefix(l, "+"):
				cls = "dl-add"
			case strings.HasPrefix(l, "-"):
				cls = "dl-del"
			}
			if l != "" || cls != "" {
				v.Lines = append(v.Lines, diffLine{Text: l, Class: cls})
			}
		}
	}
	s.render(w, http.StatusOK, "layout", "config", s.appPage(r, "/config", v))
}

func changeCounts(d api.ConfigDiff) string {
	if d.Error != "" {
		return "?"
	}
	if d.Lines != "" {
		return "줄 diff"
	}
	n := map[string]int{}
	for _, o := range d.Options {
		n[o.Kind]++
	}
	var parts []string
	for _, k := range []struct{ kind, sym string }{{"changed", "~"}, {"added", "+"}, {"removed", "-"}} {
		if n[k.kind] > 0 {
			parts = append(parts, fmt.Sprintf("%s%d", k.sym, n[k.kind]))
		}
	}
	if len(parts) == 0 {
		return "옵션 같음"
	}
	return strings.Join(parts, " ")
}

// confRestoreFormOf offers the selected copies (the older first when the newer is the newest
// entry: going back) to a caller who may restore a file on the server.
func (s *Server) confRestoreFormOf(r *http.Request, v *configView, base string) *confRestoreForm {
	if v.To == nil {
		return nil
	}
	need, ok := canConfRestore(r, v.Env)
	if !ok {
		return nil
	}
	f := &confRestoreForm{Confirm: need.NeedConfirm}
	pkg := v.To.Package
	if pkg == "" {
		pkg = v.Package
	}
	if pkg == "" {
		pkg = v.Engine
	}
	f.Unit = catalog.RestartUnit(pkg)
	newest := &v.Rows[0] == v.To
	add := func(c *configRow, label string) {
		if c == nil || c.SHA256 == "" || c.Change == api.ConfigDeleted {
			return
		}
		f.Copies = append(f.Copies, confRestoreCopy{Key: c.Key, Label: label + " " + kst(c.DetectedAt) + " · " + shortSHA(c.SHA256)})
	}
	if v.From != nil {
		add(v.From, "이전")
	}
	add(v.To, "이후")
	if len(f.Copies) == 0 {
		return nil
	}
	def := 0
	if !newest && v.From != nil && len(f.Copies) == 2 {
		def = 1 // comparing two old copies: the newer of them
	}
	f.Copies[def].Default = true
	if v.From != nil && !newest && len(v.Rows) > 0 {
		f.NowURL = "/config" + base + v.TabQ + "&from=" + url.QueryEscape(v.From.Key) + "&to=" + url.QueryEscape(v.Rows[0].Key)
	} else if v.From == nil && !newest {
		f.NowURL = "/config" + base + v.TabQ + "&from=" + url.QueryEscape(v.To.Key) + "&to=" + url.QueryEscape(v.Rows[0].Key)
	}
	return f
}

// canConfRestore: the caller may restore a file on a server of env.
func canConfRestore(r *http.Request, env api.Env) (policy.Requirement, bool) {
	if env == "" {
		return policy.Requirement{}, false
	}
	need, err := policy.ForJob(policy.JobConfRestore, env, nil)
	if err != nil || !opFrom(r).can(env, need.MinRole) {
		return policy.Requirement{}, false
	}
	return need, true
}

func shortSHA(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}
