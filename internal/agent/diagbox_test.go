package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestPruneDiagBox(t *testing.T) {
	dir := t.TempDir()
	data := make([]byte, 100<<10)
	for i := 0; i < 13; i++ {
		d := api.DiagCapture{ID: fmt.Sprintf("20261222T0102%02dZ-abcdef", i), Status: api.DiagOK, Data: data}
		b, _ := json.Marshal(d)
		if err := os.WriteFile(filepath.Join(dir, d.ID+".json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pruneDiagBox(dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ents, _ := os.ReadDir(dir)
	stripped := 0
	for i, e := range ents {
		var d api.DiagCapture
		b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		if err := json.Unmarshal(b, &d); err != nil {
			t.Fatal(err)
		}
		if d.Data == nil {
			stripped++
			if i >= 3 || d.Status != api.DiagFailed || d.Message != diagBoxDropped {
				t.Fatalf("%d stripped: %+v", i, d)
			}
		}
	}
	if len(ents) != 13 || stripped != 3 {
		t.Fatalf("files %d stripped %d", len(ents), stripped)
	}
}
