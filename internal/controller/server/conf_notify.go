package server

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
)

// confBatch gathers a server's conf changes made by hand for a minute and sends them as one Slack
// message: a package install or an edit session changes several files at once
// (docs/conf-backup-redesign.md 7).
type confBatch struct {
	mu      sync.Mutex
	window  time.Duration
	set     bool                    // window was set; else confWindowDefault
	pending map[string]*confPending // by hostname
}

type confPending struct {
	env   api.Env
	sev   notify.Severity
	lines []confLine
}

// confWindowDefault is how long a server's changes are gathered.
const confWindowDefault = time.Minute

// SetConfNotifyWindow sets how long conf changes by hand are gathered before Slack hears of them
// (default a minute; 0 sends each at once).
func (s *Server) SetConfNotifyWindow(d time.Duration) {
	s.confBatch.mu.Lock()
	defer s.confBatch.mu.Unlock()
	s.confBatch.window = d
	s.confBatch.set = true
}

// confOne starts the alert of one changed file.
const confOne = "설정 파일을 직접 수정했습니다.\n서버: "

// confLine is one changed file: its path, and the line plain and with chips (notify.Sprintf).
type confLine struct{ path, text, body string }

// confSubject groups repeats of the same files of a server, not of the whole server.
func confSubject(host string, lines []confLine) string {
	var paths []string
	for _, l := range lines {
		if !slices.Contains(paths, l.path) {
			paths = append(paths, l.path)
		}
	}
	slices.Sort(paths)
	return host + " " + strings.Join(paths, " ")
}

func (s *Server) confNotifyLater(a api.Agent, sev notify.Severity, line confLine) {
	b := &s.confBatch
	b.mu.Lock()
	window := b.window
	if !b.set {
		window = confWindowDefault
	}
	if window <= 0 {
		b.mu.Unlock()
		s.sendAlert(notify.Event{Env: a.Env, Subject: confSubject(a.Hostname, []confLine{line}), Severity: sev, Kind: kConfHandEdit.Key, Title: kConfHandEdit.Title, Text: confOne + a.Hostname + "\n파일: " + line.text, Body: confOne + notify.Chip(a.Hostname) + "\n파일: " + line.body})
		return
	}
	if b.pending == nil {
		b.pending = map[string]*confPending{}
	}
	p := b.pending[a.Hostname]
	if p == nil {
		p = &confPending{env: a.Env, sev: sev}
		b.pending[a.Hostname] = p
		host := a.Hostname
		time.AfterFunc(window, func() { s.confFlush(host) })
	}
	if sev == notify.Warning {
		p.sev = sev
	}
	p.lines = append(p.lines, line)
	b.mu.Unlock()
}

func (s *Server) confFlush(host string) {
	b := &s.confBatch
	b.mu.Lock()
	p := b.pending[host]
	delete(b.pending, host)
	b.mu.Unlock()
	if p == nil || len(p.lines) == 0 {
		return
	}
	text, body := confOne+host+"\n파일: "+p.lines[0].text, confOne+notify.Chip(host)+"\n파일: "+p.lines[0].body
	if len(p.lines) > 1 {
		texts, bodies := make([]string, len(p.lines)), make([]string, len(p.lines))
		for i, l := range p.lines {
			texts[i], bodies[i] = l.text, l.body
		}
		text = fmt.Sprintf("설정 파일 %d개를 직접 수정했습니다.\n서버: %s\n- %s", len(p.lines), host, strings.Join(texts, "\n- "))
		body = fmt.Sprintf("설정 파일 %s개를 직접 수정했습니다.\n서버: %s\n- %s", notify.Chip(fmt.Sprint(len(p.lines))), notify.Chip(host), strings.Join(bodies, "\n- "))
	}
	s.sendAlert(notify.Event{Env: p.env, Subject: confSubject(host, p.lines), Severity: p.sev, Kind: kConfHandEdit.Key, Title: kConfHandEdit.Title, Text: text, Body: body})
}
