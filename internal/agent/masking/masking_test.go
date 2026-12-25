package masking

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
)

type fakeRestore struct{ ran bool }

func (f *fakeRestore) Precheck(context.Context, api.Job, jobrunner.Progress) error { return nil }
func (f *fakeRestore) Run(context.Context, api.Job, jobrunner.Progress) (json.RawMessage, error) {
	f.ran = true
	return json.Marshal(api.RestoreResult{Engine: api.EngineMySQL, Mode: api.RestorePartial, BackupID: "b1", Schemas: 1})
}
func (f *fakeRestore) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

type fakeMasker struct {
	err   error
	salts []string
}

func (m *fakeMasker) Mask(_ context.Context, rules []api.MaskRule, salt string, _ func(string)) ([]api.MaskedColumn, error) {
	m.salts = append(m.salts, salt)
	if m.err != nil {
		return nil, m.err
	}
	var out []api.MaskedColumn
	for _, r := range rules {
		out = append(out, api.MaskedColumn{Rule: r.String(), Rows: 3})
	}
	return out, nil
}

func job(p api.RestoreParams) api.Job {
	b, _ := json.Marshal(p)
	return api.Job{ID: "j1", Type: "restore", Params: b}
}

func TestHandler(t *testing.T) {
	ctx := context.Background()
	prog := func(string, float64) {}
	rules := []api.MaskRule{{DB: "app", Table: "users", Column: "email", Method: api.MaskEmail}}
	masked := api.RestoreParams{Engine: api.EngineMySQL, Mode: api.RestorePartial, BackupID: "b1", MaskSet: "app-users", Mask: rules}

	m := &fakeMasker{}
	h := Handler{Restore: &fakeRestore{}, Maskers: map[string]Masker{api.EngineMySQL: m}}
	if err := h.Precheck(ctx, job(masked), prog); err != nil {
		t.Fatal(err)
	}
	out, err := h.Run(ctx, job(masked), prog)
	if err != nil {
		t.Fatal(err)
	}
	var r api.RestoreResult
	_ = json.Unmarshal(out, &r)
	if r.Schemas != 1 || r.Masked == nil || r.Masked.Set != "app-users" || len(r.Masked.Columns) != 1 || r.Masked.Columns[0].Rows != 3 {
		t.Fatalf("result %+v", r)
	}
	_, _ = h.Run(ctx, job(masked), prog)
	if len(m.salts) != 2 || m.salts[0] == m.salts[1] || len(m.salts[0]) != 32 {
		t.Fatalf("salts %v: one random salt per job", m.salts)
	}

	// no rules: the restore result as it is
	plain := masked
	plain.MaskSet, plain.Mask = "", nil
	out, _ = h.Run(ctx, job(plain), prog)
	if strings.Contains(string(out), "masked") || len(m.salts) != 2 {
		t.Fatalf("plain restore masked: %s", out)
	}

	// failed masking fails the job and says the data is not masked
	h.Maskers[api.EngineMySQL] = &fakeMasker{err: errors.New("Duplicate entry")}
	if _, err := h.Run(ctx, job(masked), prog); err == nil || !strings.Contains(err.Error(), "NOT fully masked") {
		t.Fatalf("failed masking: %v", err)
	}

	// an engine without a masker, or bad rules, stop before the restore
	pg := masked
	pg.Engine = api.EngineMSSQL
	fr := &fakeRestore{}
	h = Handler{Restore: fr, Maskers: map[string]Masker{}}
	if err := h.Precheck(ctx, job(pg), prog); err == nil {
		t.Fatal("no masker: precheck passed")
	}
	bad := masked
	bad.Mask = []api.MaskRule{{DB: "app", Table: "users", Column: "x;drop", Method: api.MaskNull}}
	h.Maskers[api.EngineMySQL] = m
	if err := h.Precheck(ctx, job(bad), prog); err == nil || fr.ran {
		t.Fatalf("bad rule: %v", err)
	}
}

func TestSetExpr(t *testing.T) {
	r := func(m, v string) api.MaskRule {
		return api.MaskRule{DB: "app", Table: "users", Column: "c", Method: m, Value: v}
	}
	vc := Column{Type: "varchar", Nullable: true, MaxLen: 100}
	for _, c := range []struct {
		d      Dialect
		rule   api.MaskRule
		col    Column
		want   string
		args   int
		errHas string
	}{
		{MySQLDialect, r(api.MaskNull, ""), vc, "NULL", 0, ""},
		{MySQLDialect, r(api.MaskNull, ""), Column{Type: "varchar"}, "", 0, "NOT NULL"},
		{MySQLDialect, r(api.MaskHash, ""), vc, "LEFT(SHA2(CONCAT(?, `c`), 256), 16)", 1, ""},
		{MySQLDialect, r(api.MaskHash, ""), Column{Type: "char", MaxLen: 8}, "LEFT(SHA2(CONCAT(?, `c`), 256), 8)", 1, ""},
		{MySQLDialect, r(api.MaskEmail, ""), vc, "CONCAT(?, LEFT(SHA2(CONCAT(?, `c`), 256), 10), ?)", 3, ""},
		{MySQLDialect, r(api.MaskEmail, ""), Column{Type: "varchar", MaxLen: 20}, "", 0, "holds 20"},
		{MySQLDialect, r(api.MaskKeepLast, ""), vc, "CASE WHEN CHAR_LENGTH(`c`) <= 4 THEN `c` ELSE CONCAT(REPEAT(?, CHAR_LENGTH(`c`) - 4), RIGHT(`c`, 4)) END", 1, ""},
		{MySQLDialect, r(api.MaskFixed, "홍길동"), vc, "?", 1, ""},
		{MySQLDialect, r(api.MaskHash, ""), Column{Type: "int"}, "", 0, "not text"},
		{PostgresDialect, r(api.MaskHash, ""), Column{Type: "text"}, `LEFT(encode(sha256(convert_to('s' || "c"::text, 'UTF8')), 'hex'), 16)`, 0, ""},
		{PostgresDialect, r(api.MaskFixed, "O'Brien"), Column{Type: "character varying", MaxLen: 50}, `'O''Brien'`, 0, ""},
		{PostgresDialect, r(api.MaskEmail, ""), Column{Type: "text"}, `'u' || LEFT(encode(sha256(convert_to('s' || "c"::text, 'UTF8')), 'hex'), 10) || '@example.invalid'`, 0, ""},
		{MSSQLDialect, r(api.MaskHash, ""), Column{Type: "nvarchar", MaxLen: 100}, "LEFT(LOWER(CONVERT(varchar(64), HASHBYTES('SHA2_256', CONCAT(N's', CAST([c] AS nvarchar(max)))), 2)), 16)", 0, ""},
		{MSSQLDialect, r(api.MaskKeepLast, ""), vc, "CASE WHEN LEN([c]) <= 4 THEN [c] ELSE CONCAT(REPLICATE(N'*', LEN([c]) - 4), RIGHT([c], 4)) END", 0, ""},
		{MSSQLDialect, r(api.MaskFixed, "O'Brien"), Column{Type: "nchar", MaxLen: 10}, "N'O''Brien'", 0, ""},
		{MSSQLDialect, r(api.MaskHash, ""), Column{Type: "datetime2"}, "", 0, "not text"},
	} {
		got, args, err := c.d.SetExpr(c.rule, c.col, "s")
		if c.errHas != "" {
			if err == nil || !strings.Contains(err.Error(), c.errHas) {
				t.Errorf("%s %+v: err %v, want %q", c.rule, c.col, err, c.errHas)
			}
			continue
		}
		if err != nil || got != c.want || len(args) != c.args {
			t.Errorf("%s %+v:\n got %s %v %v\nwant %s (%d args)", c.rule, c.col, got, args, err, c.want, c.args)
		}
	}
}
