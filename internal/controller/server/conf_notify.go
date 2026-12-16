package server

import (
	"fmt"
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
	lines []string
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

func (s *Server) confNotifyLater(a api.Agent, sev notify.Severity, line string) {
	b := &s.confBatch
	b.mu.Lock()
	window := b.window
	if !b.set {
		window = confWindowDefault
	}
	if window <= 0 {
		b.mu.Unlock()
		s.alerts.Notify(notify.Event{Env: a.Env, Severity: sev, Text: a.Hostname + ": " + line})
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
	text := host + ": " + p.lines[0]
	if len(p.lines) > 1 {
		text = fmt.Sprintf("%s: %d conf files changed by hand\n- %s", host, len(p.lines), strings.Join(p.lines, "\n- "))
	}
	s.alerts.Notify(notify.Event{Env: p.env, Severity: p.sev, Text: text})
}
