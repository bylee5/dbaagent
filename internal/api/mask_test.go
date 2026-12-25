package api

import (
	"strings"
	"testing"
)

func TestMaskSetValidate(t *testing.T) {
	ok := MaskSet{Name: "app-users", Engine: EngineMySQL, Rules: []MaskRule{{DB: "app", Table: "users", Column: "email", Method: MaskEmail}}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for want, m := range map[string]MaskSet{
		"name":            {Name: "App Users", Engine: EngineMySQL, Rules: ok.Rules},
		"engine must be":  {Name: "x", Engine: "oracle", Rules: ok.Rules},
		"no rules":        {Name: "x", Engine: EngineMySQL},
		"bad table":       {Name: "x", Engine: EngineMySQL, Rules: []MaskRule{{DB: "app", Table: "us`ers", Column: "c", Method: MaskNull}}},
		"masked twice":    {Name: "x", Engine: EngineMySQL, Rules: []MaskRule{ok.Rules[0], ok.Rules[0]}},
		"method must":     {Name: "x", Engine: EngineMySQL, Rules: []MaskRule{{DB: "a", Table: "t", Column: "c", Method: "shuffle"}}},
		"only fixed":      {Name: "x", Engine: EngineMySQL, Rules: []MaskRule{{DB: "a", Table: "t", Column: "c", Method: MaskHash, Value: "v"}}},
		"control":         {Name: "x", Engine: EngineMySQL, Rules: []MaskRule{{DB: "a", Table: "t", Column: "c", Method: MaskFixed, Value: "a\nb"}}},
		"not _id":         {Name: "x", Engine: EngineMongoDB, Rules: []MaskRule{{DB: "a", Table: "t", Column: "_id", Method: MaskHash}}},
		"bad schema name": {Name: "x", Engine: EnginePostgreSQL, Rules: []MaskRule{{DB: "a", Table: "s-x.t", Column: "c", Method: MaskHash}}},
	} {
		if err := m.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	nested := MaskSet{Name: "x", Engine: EngineMongoDB, Rules: []MaskRule{{DB: "shop", Table: "orders", Column: "buyer.phone", Method: MaskKeepLast}}}
	pg := MaskSet{Name: "x", Engine: EnginePostgreSQL, Rules: []MaskRule{{DB: "shop", Table: "sales.customers", Column: "email", Method: MaskEmail}}}
	if nested.Validate() != nil || pg.Validate() != nil {
		t.Fatal("nested field or schema.table refused")
	}
}

func TestMaskString(t *testing.T) {
	h, _ := MaskString(MaskHash, "a@b.com", "", "salt", 0)
	h8, _ := MaskString(MaskHash, "a@b.com", "", "salt", 8)
	h2, _ := MaskString(MaskHash, "a@b.com", "", "other", 0)
	// sha256("salta@b.com")
	if h != "d3bdaa92b6373f60" || h8 != h[:8] || h2 == h {
		t.Fatalf("hash %q %q %q", h, h8, h2)
	}
	e, _ := MaskString(MaskEmail, "a@b.com", "", "salt", 0)
	if e != "u"+h[:10]+MaskEmailDomain || len(e) != MaskEmailLen {
		t.Fatalf("email %q", e)
	}
	for in, want := range map[string]string{"010-1234-5678": "*********5678", "1234": "1234", "홍길동전화": "*길동전화"} {
		if got, _ := MaskString(MaskKeepLast, in, "", "", 0); got != want {
			t.Errorf("keep_last4(%q) = %q, want %q", in, got, want)
		}
	}
	if f, _ := MaskString(MaskFixed, "x", "홍길동", "", 0); f != "홍길동" {
		t.Fatal(f)
	}
}
