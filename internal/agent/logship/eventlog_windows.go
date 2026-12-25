//go:build windows

package logship

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// The Windows event log (docs/windows-mssql.md 7.4): System and Application warnings, errors
// and critical events, and Security's failed logons (4625). Successful logons (4624) are left
// out: too many. Each channel's position is its last EventRecordID.

var eventChannels = []struct{ name, filter string }{
	{"System", "(Level=1 or Level=2 or Level=3)"},
	{"Application", "(Level=1 or Level=2 or Level=3)"},
	{"Security", "(EventID=4625)"},
}

var (
	wevtapi       = windows.NewLazySystemDLL("wevtapi.dll")
	procEvtQuery  = wevtapi.NewProc("EvtQuery")
	procEvtNext   = wevtapi.NewProc("EvtNext")
	procEvtRender = wevtapi.NewProc("EvtRender")
	procEvtClose  = wevtapi.NewProc("EvtClose")
)

const (
	evtQueryChannelPath      = 0x1
	evtQueryForwardDirection = 0x100
	evtQueryReverseDirection = 0x200
	evtRenderEventXML        = 1
	errNoMoreItems           = syscall.Errno(259)
	errInsufficientBuffer    = syscall.Errno(122)
)

var reRecordID = regexp.MustCompile(`<EventRecordID>(\d+)</EventRecordID>`)

type eventLogSource struct {
	*shipper
	store    *posStore
	backfill time.Duration
	poll     time.Duration
	retry    time.Duration
}

func evtQuery(channel, query string, flags uint32) (windows.Handle, error) {
	c, err := windows.UTF16PtrFromString(channel)
	if err != nil {
		return 0, err
	}
	q, err := windows.UTF16PtrFromString(query)
	if err != nil {
		return 0, err
	}
	h, _, e := procEvtQuery.Call(0, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(q)), uintptr(flags))
	if h == 0 {
		return 0, e
	}
	return windows.Handle(h), nil
}

func evtClose(h windows.Handle) { procEvtClose.Call(uintptr(h)) }

// evtNext returns up to n events of the result set; none at its end.
func evtNext(rs windows.Handle, n int) ([]windows.Handle, error) {
	hs := make([]windows.Handle, n)
	var got uint32
	r, _, e := procEvtNext.Call(uintptr(rs), uintptr(n), uintptr(unsafe.Pointer(&hs[0])), 1000, 0, uintptr(unsafe.Pointer(&got)))
	if r == 0 {
		if errors.Is(e, errNoMoreItems) {
			return nil, nil
		}
		return nil, e
	}
	return hs[:got], nil
}

func evtRenderXML(h windows.Handle, buf []uint16) (string, []uint16, error) {
	for {
		var used, props uint32
		var p uintptr
		if len(buf) > 0 {
			p = uintptr(unsafe.Pointer(&buf[0]))
		}
		r, _, e := procEvtRender.Call(0, uintptr(h), evtRenderEventXML, uintptr(len(buf)*2), p,
			uintptr(unsafe.Pointer(&used)), uintptr(unsafe.Pointer(&props)))
		if r != 0 {
			return windows.UTF16ToString(buf[:used/2]), buf, nil
		}
		if !errors.Is(e, errInsufficientBuffer) {
			return "", buf, e
		}
		buf = make([]uint16, used/2+1)
	}
}

// newestRecord is the channel's newest EventRecordID, 0 when it is empty.
func newestRecord(channel string) (uint64, error) {
	rs, err := evtQuery(channel, "*", evtQueryChannelPath|evtQueryReverseDirection)
	if err != nil {
		return 0, err
	}
	defer evtClose(rs)
	hs, err := evtNext(rs, 1)
	if err != nil || len(hs) == 0 {
		return 0, err
	}
	defer evtClose(hs[0])
	x, _, err := evtRenderXML(hs[0], make([]uint16, 4096))
	if err != nil {
		return 0, err
	}
	if m := reRecordID.FindStringSubmatch(x); m != nil {
		return strconv.ParseUint(m[1], 10, 64)
	}
	return 0, nil
}

func (s *eventLogSource) run(ctx context.Context) {
	cur := map[string]uint64{}
	p, have := s.store.get(s.name)
	if have && p.Cursor != "" {
		_ = json.Unmarshal([]byte(p.Cursor), &cur)
	}
	if !have {
		if s.backfill > 0 {
			s.cutoff = s.now().Add(-s.backfill)
		} else {
			for _, c := range eventChannels { // read from now, like the journal
				if n, err := newestRecord(c.name); err == nil {
					cur[c.name] = n
				}
			}
		}
	}
	s.setFile("System, Application, Security(4625)")
	for ctx.Err() == nil {
		var problems []string
		ok := 0
		for _, c := range eventChannels {
			if err := s.channel(ctx, c.name, c.filter, cur); err != nil {
				problems = append(problems, c.name+": "+err.Error())
				continue
			}
			ok++
		}
		switch {
		case ok == 0:
			s.setState(api.LogStateFailing, strings.Join(problems, "; "))
		default:
			s.setState(api.LogStateOK, strings.Join(problems, "; "))
			s.caughtUp()
		}
		sleep(ctx, s.poll)
	}
}

// channel reads the channel's new matching events and sends them; then it saves the position.
func (s *eventLogSource) channel(ctx context.Context, name, filter string, cur map[string]uint64) error {
	q := fmt.Sprintf("*[System[%s and EventRecordID > %d]]", filter, cur[name])
	rs, err := evtQuery(name, q, evtQueryChannelPath|evtQueryForwardDirection)
	if err != nil {
		return err
	}
	defer evtClose(rs)
	buf := make([]uint16, 16<<10)
	save := func() error {
		if s.pending() {
			if err := s.flush(ctx); err != nil {
				return err
			}
		}
		b, _ := json.Marshal(cur)
		return s.store.put(s.name, pos{Cursor: string(b)})
	}
	for ctx.Err() == nil {
		hs, err := evtNext(rs, 64)
		if err != nil {
			return err
		}
		if len(hs) == 0 {
			break
		}
		for _, h := range hs {
			var x string
			x, buf, err = evtRenderXML(h, buf)
			evtClose(h)
			if err != nil {
				continue
			}
			m := reRecordID.FindStringSubmatch(x)
			if m == nil {
				continue
			}
			id, _ := strconv.ParseUint(m[1], 10, 64)
			if id > cur[name] {
				cur[name] = id
			}
			if s.add(ctx, logparse.Record{Key: name + ":" + m[1], Text: x, Time: s.now()}) {
				if err := save(); err != nil {
					return err
				}
			}
		}
	}
	return save()
}
