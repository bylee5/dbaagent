package agent

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bylee5/dbaagent/internal/api"
)

// Limits of the diag outbox (docs/diag.md 6.2): a controller down for long must not fill the
// disk with bundles. Past them the oldest records lose their bundle and are sent as failed.
const (
	diagBoxMaxRecords = 10
	diagBoxMaxBytes   = 500 << 20
	diagBoxDropped    = "controller에 보내지 못해 묶음을 버림"
)

// pruneDiagBox strips the bundle of the oldest records while the records holding one are more
// than diagBoxMaxRecords or diagBoxMaxBytes.
func pruneDiagBox(dir string, log *slog.Logger) {
	ents, _ := os.ReadDir(dir)
	type rec struct {
		name string
		size int64
	}
	var recs []rec
	var total int64
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		recs = append(recs, rec{e.Name(), fi.Size()})
		total += fi.Size()
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].name < recs[j].name }) // ids start with the time
	// a record without its bundle is a few KB: only the ones with data count
	withData := 0
	for _, r := range recs {
		if r.size > 64<<10 {
			withData++
		}
	}
	for _, r := range recs {
		if withData <= diagBoxMaxRecords && total <= diagBoxMaxBytes {
			return
		}
		if r.size <= 64<<10 {
			continue
		}
		path := filepath.Join(dir, r.name)
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var d api.DiagCapture
		if json.Unmarshal(raw, &d) != nil || d.Data == nil {
			continue
		}
		d.Data, d.Status, d.Message = nil, api.DiagFailed, diagBoxDropped
		b, _ := json.Marshal(d)
		if os.WriteFile(path+".tmp", b, 0o600) != nil || os.Rename(path+".tmp", path) != nil {
			continue
		}
		total -= r.size - int64(len(b))
		withData--
		log.Warn("diag bundle dropped: the controller has not taken it", "capture", d.ID)
	}
}
