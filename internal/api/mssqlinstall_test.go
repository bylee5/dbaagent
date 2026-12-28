package api

import (
	"strings"
	"testing"
)

func TestMSSQLInstallParams(t *testing.T) {
	p := MSSQLInstallParams{Edition: "Standard"}
	if err := p.Normalize(); err != nil {
		t.Fatal(err)
	}
	if p.Major != 2022 || p.Edition != "standard" || p.Instance != "MSSQLSERVER" || p.Root != `D:\MSSQL` || p.Port != 1433 ||
		p.Collation != "Korean_Wansung_CI_AS" || p.Patch != "cu" {
		t.Fatalf("defaults %+v", p)
	}
	p = MSSQLInstallParams{Edition: "developer", Major: 2019, Build: "15.0.2000.5", Instance: "mssqlserver", Root: `E:\SQL\`, Patch: "gdr", PatchKB: "KB5000001"}
	if err := p.Normalize(); err != nil || p.Instance != "MSSQLSERVER" || p.Root != `E:\SQL` {
		t.Fatalf("%+v %v", p, err)
	}
	for _, bad := range []MSSQLInstallParams{
		{},
		{Edition: "enterprise"},
		{Edition: "standard", Major: 2017},
		{Edition: "standard", Build: "15.0.2000.5"}, // a 2019 build for 2022
		{Edition: "standard", Instance: "1abc"},
		{Edition: "standard", Instance: "DEFAULT"},
		{Edition: "standard", Instance: "ABCDEFGHIJKLMNOPQ"},
		{Edition: "standard", Root: `relative\dir`},
		{Edition: "standard", Root: `D:\a"b`},
		{Edition: "standard", Port: 70000},
		{Edition: "standard", Collation: "x'; DROP"},
		{Edition: "standard", MaxMemoryMB: 512},
		{Edition: "standard", Patch: "all"},
		{Edition: "standard", Patch: "none", PatchKB: "KB5000001"},
		{Edition: "standard", PatchKB: "5000001"},
	} {
		if err := bad.Normalize(); err == nil {
			t.Errorf("%+v passed", bad)
		}
	}
}

func TestMSSQLMedia(t *testing.T) {
	y, b, e, ok := ParseMSSQLMedia("mssql-2022-16.0.1000.6-developer-x64.iso")
	if !ok || y != 2022 || b != "16.0.1000.6" || e != "developer" {
		t.Fatal(y, b, e, ok)
	}
	for _, bad := range []string{"mssql-2022-15.0.2000.5-standard-x64.iso", "mssql-2017-14.0.1000.169-standard-x64.iso",
		"mssql-2022-16.0.1000.6-express-x64.iso", "x/mssql-2022-16.0.1000.6-standard-x64.iso"} {
		if _, _, _, ok := ParseMSSQLMedia(bad); ok {
			t.Errorf("%s parsed", bad)
		}
	}
	if MSSQLMediaName(2019, "15.0.2000.5", "standard") != "mssql-2019-15.0.2000.5-standard-x64.iso" {
		t.Fatal("name")
	}
	if MSSQLYear(16) != 2022 || MSSQLMajorOf(2019) != 15 || MSSQLMediaRepo(2017) != "" {
		t.Fatal("years")
	}
}

func TestInstallPatch(t *testing.T) {
	ps, err := ParseMSSQLPatches("SQLServer2022-KB5000001-x64.exe\tKB5000001\tCU\t16.0.4175.1\tCU19\t16.0.1000.6\t16.0.4174.9\t2026-05-15\n" +
		"SQLServer2022-KB5000002-x64.exe\tKB5000002\tGDR\t16.0.1140.6\tGDR\t16.0.1000.6\t16.0.1139.9\t2026-07-08\n" +
		"SQLServer2022-KB5000003-x64.exe\tKB5000003\tCU\t16.0.4185.3\tCU20\t16.0.1000.6\t16.0.4185.2\t2026-07-20\n" +
		"SQLServer2022-KB5000004-x64.exe\tKB5000004\tCU-GDR\t16.0.4190.1\tCU20+GDR\t16.0.4185.3\t16.0.4189.9\t2026-08-01\n")
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := InstallPatch(ps, "16.0.1000.6", InstallPatchCU, ""); p == nil || p.KB != "KB5000003" {
		t.Fatalf("cu: %+v", p) // CU-GDR KB5000004 does not apply to RTM
	}
	if p, _ := InstallPatch(ps, "16.0.1000.6", InstallPatchGDR, ""); p == nil || p.KB != "KB5000002" {
		t.Fatalf("gdr: %+v", p)
	}
	if p, _ := InstallPatch(ps, "16.0.1000.6", InstallPatchCU, "KB5000001"); p == nil || p.KB != "KB5000001" {
		t.Fatalf("kb: %+v", p)
	}
	if _, err := InstallPatch(ps, "16.0.1000.6", InstallPatchCU, "KB5000002"); err == nil || !strings.Contains(err.Error(), "CU-branch") {
		t.Fatalf("a GDR kb on the CU branch: %v", err)
	}
	if p, err := InstallPatch(ps, "16.0.1300.1", InstallPatchGDR, ""); p != nil || err != nil {
		t.Fatalf("nothing newer: %+v %v", p, err)
	}
}
