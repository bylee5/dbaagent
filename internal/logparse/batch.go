package logparse

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
)

// Batch is the gzip JSONEachRow body of one table (4.4): the same for the relay and direct.
type Batch struct {
	Table string
	Rows  int
	Raw   int // bytes before compression
	buf   bytes.Buffer
	gz    *gzip.Writer
	done  bool
}

// NewBatch starts a batch for table.
func NewBatch(table string) *Batch {
	b := &Batch{Table: table}
	b.gz, _ = gzip.NewWriterLevel(&b.buf, gzip.BestSpeed)
	return b
}

// Add appends one row of the batch's table.
func (b *Batch) Add(r Row) error {
	if b.done {
		return fmt.Errorf("logparse: batch closed")
	}
	if r.Table() != b.Table {
		return fmt.Errorf("logparse: %s row in a %s batch", r.Table(), b.Table)
	}
	Normalize(r)
	j, err := json.Marshal(r)
	if err != nil {
		return err
	}
	j = append(j, '\n')
	if _, err := b.gz.Write(j); err != nil {
		return err
	}
	b.Rows++
	b.Raw += len(j)
	return nil
}

// Bytes closes the batch and returns the gzip body.
func (b *Batch) Bytes() []byte {
	if !b.done {
		_ = b.gz.Close()
		b.done = true
	}
	return b.buf.Bytes()
}
