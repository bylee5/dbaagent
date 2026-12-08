package mysql

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func event(size int) []byte {
	b := make([]byte, size)
	binary.LittleEndian.PutUint32(b[9:13], uint32(size))
	return b
}

func TestCompleteLength(t *testing.T) {
	var f bytes.Buffer
	f.Write(binlogMagic)
	f.Write(event(120))
	f.Write(event(31))
	whole := int64(f.Len())
	f.Write(event(200)[:50]) // an event still being written

	b := f.Bytes()
	for _, c := range []struct {
		size, want int64
	}{
		{0, 0}, {4, 4}, {20, 4}, {124, 124}, {130, 124}, {whole, whole}, {int64(len(b)), whole},
	} {
		got, err := CompleteLength(bytes.NewReader(b), c.size)
		if err != nil || got != c.want {
			t.Errorf("size %d: got %d, %v; want %d", c.size, got, err, c.want)
		}
	}
	if _, err := CompleteLength(bytes.NewReader([]byte("encrypted")), 9); err == nil {
		t.Error("foreign magic accepted")
	}
	bad := append(append([]byte{}, binlogMagic...), make([]byte, 19)...) // event_size 0
	if _, err := CompleteLength(bytes.NewReader(bad), int64(len(bad))); err == nil {
		t.Error("corrupt event accepted")
	}
}

func TestBinlogIndexAndUUID(t *testing.T) {
	d := t.TempDir()
	idx := filepath.Join(d, "mysql-bin.index")
	os.WriteFile(idx, []byte("/data/mysql/binlog/mysql-bin.000001\n./mysql-bin.000002\n\n"), 0o600)
	files, err := binlogIndex(idx)
	if err != nil || len(files) != 2 || files[1] != "./mysql-bin.000002" {
		t.Fatalf("index: %v %v", files, err)
	}
	if f, err := binlogIndex(filepath.Join(d, "none")); err != nil || f != nil {
		t.Fatalf("missing index: %v %v", f, err)
	}
	os.WriteFile(filepath.Join(d, "auto.cnf"), []byte("[auto]\nserver-uuid=3e11fa47-71ca-11e1-9e33-c80aa9429562\n"), 0o600)
	if u, err := serverUUID(d); err != nil || u != "3e11fa47-71ca-11e1-9e33-c80aa9429562" {
		t.Fatalf("uuid: %q %v", u, err)
	}
}
