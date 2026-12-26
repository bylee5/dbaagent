package api

import (
	"strings"
	"testing"
)

const patchesTSV = "# file\tkb\tkind\tbuild\tlevel\tapplies_from\tapplies_to\treleased\n" +
	"SQLServer2022-KB5000001-x64.exe\tKB5000001\tCU\t16.0.4175.1\tCU19\t16.0.1000.6\t16.0.4174.9\t2026-05-15\n" +
	"SQLServer2022-KB5000002-x64.exe\tKB5000002\tGDR\t16.0.1140.6\tGDR\t16.0.1000.6\t16.0.1139.9\t2026-07-08\n" +
	"SQLServer2022-KB5000003-x64.exe\tKB5000003\tCU-GDR\t16.0.4185.3\tCU19+GDR\t16.0.4175.1\t16.0.4185.2\t2026-07-08\n" +
	"SQLServer2019-KB5000004-x64.exe\tKB5000004\tCU\t15.0.4430.1\tCU32\t15.0.2000.5\t15.0.4429.9\t2026-06-01\n"

func TestMSSQLBranchAndCompare(t *testing.T) {
	for b, want := range map[string]string{"16.0.1230.4": BranchGDR, "16.0.4175.1": BranchCU, "15.0.2000.5": BranchGDR, "15.0.4430.1": BranchCU, "16.0": ""} {
		if got := MSSQLBranch(b); got != want {
			t.Errorf("MSSQLBranch(%s) = %q, want %q", b, got, want)
		}
	}
	if CompareBuild("16.0.4175.1", "16.0.4175.10") >= 0 || CompareBuild("16.0.1000.6", "16.0.1000.6") != 0 || CompareBuild("15.9.9999.9", "16.0.0.0") >= 0 {
		t.Fatal("CompareBuild")
	}
	if MSSQLPatchRepo(16) != "mssql2022-patch" || MSSQLPatchRepo(15) != "mssql2019-patch" || MSSQLPatchRepo(17) != "" {
		t.Fatal("MSSQLPatchRepo")
	}
}

func TestParseMSSQLPatches(t *testing.T) {
	ps, err := ParseMSSQLPatches(patchesTSV)
	if err != nil || len(ps) != 4 {
		t.Fatalf("%d %v", len(ps), err)
	}
	if ps[2].Kind != PatchCUGDR || !ps[2].Security() || ps[0].Security() || ps[1].Branch() != BranchGDR {
		t.Fatalf("%+v", ps)
	}
	line := func(cols ...string) string { return strings.Join(cols, "\t") + "\n" }
	ok := []string{"SQLServer2022-KB5000001-x64.exe", "KB5000001", "CU", "16.0.4175.1", "CU19", "16.0.1000.6", "16.0.4174.9", "2026-05-15"}
	bad := map[string]func([]string){
		"columns":        func(c []string) { c[7] = c[7] + "\textra" },
		"file":           func(c []string) { c[0] = "..\\evil.exe" },
		"kb vs file":     func(c []string) { c[1] = "KB5999999" },
		"kind":           func(c []string) { c[2] = "SP" },
		"build":          func(c []string) { c[3] = "16.0.4175" },
		"major vs file":  func(c []string) { c[3], c[5], c[6] = "15.0.4175.1", "15.0.1000.6", "15.0.4174.9" },
		"applies order":  func(c []string) { c[6] = "16.0.4175.1" },
		"other major":    func(c []string) { c[5] = "15.0.1000.6" },
		"branch vs kind": func(c []string) { c[2] = "GDR" },
		"date":           func(c []string) { c[7] = "2026/05/15" },
	}
	for name, mut := range bad {
		c := append([]string(nil), ok...)
		mut(c)
		if _, err := ParseMSSQLPatches(line(c...)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := ParseMSSQLPatches(line(ok...) + line(ok...)); err == nil {
		t.Error("the same KB twice: accepted")
	}
}

func TestApplicableMSSQLPatches(t *testing.T) {
	ps, _ := ParseMSSQLPatches(patchesTSV)
	// GDR branch RTM: the GDR and the CU fit, the GDR (same branch) is suggested
	fit := ApplicableMSSQLPatches(ps, "16.0.1000.6")
	if len(fit) != 2 || fit[0].KB != "KB5000001" || fit[1].KB != "KB5000002" {
		t.Fatalf("%+v", fit)
	}
	if b := BestMSSQLPatch(ps, "16.0.1000.6"); b == nil || b.KB != "KB5000002" || b.ChangesBranch("16.0.1000.6") {
		t.Fatalf("best %+v", b)
	}
	if !fit[0].ChangesBranch("16.0.1000.6") {
		t.Fatal("the CU on a GDR server changes the branch")
	}
	// past the GDR: only the CU
	if b := BestMSSQLPatch(ps, "16.0.1140.6"); b == nil || b.KB != "KB5000001" {
		t.Fatalf("best after the GDR %+v", b)
	}
	// on the CU: the CU+GDR
	if b := BestMSSQLPatch(ps, "16.0.4175.1"); b == nil || b.KB != "KB5000003" {
		t.Fatalf("best on CU19 %+v", b)
	}
	// up to date, and another major
	if b := BestMSSQLPatch(ps, "16.0.4185.3"); b != nil {
		t.Fatalf("nothing newer: %+v", b)
	}
	if fit := ApplicableMSSQLPatches(ps, "15.0.2000.5"); len(fit) != 1 || fit[0].KB != "KB5000004" {
		t.Fatalf("2019 %+v", fit)
	}
	if FindMSSQLPatch(ps, "kb5000003") == nil || FindMSSQLPatch(ps, "KB1") != nil {
		t.Fatal("FindMSSQLPatch")
	}
}
