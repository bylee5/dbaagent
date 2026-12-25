package mssqllog

import (
	"testing"
	"time"
)

func TestKeyParseChain(t *testing.T) {
	end := time.Date(2026, 12, 24, 7, 31, 36, 0, time.UTC)
	k := Key(Prefix("dev", "win-db-01", "shop"), end, "100", "200")
	b, ok := Parse(k)
	if !ok || b.DB != "shop" || !b.End.Equal(end) || b.FirstLSN != "100" || b.LastLSN != "200" {
		t.Fatalf("%s → %+v %v", k, b, ok)
	}
	if !Less("99", "100") || Less("100", "99") || Less("100", "100") {
		t.Fatal("Less")
	}
	at := func(m int) time.Time { return end.Add(time.Duration(m) * time.Minute) }
	bs := []Backup{{Key: "a", FirstLSN: "300", LastLSN: "400", End: at(3)}, {Key: "b", FirstLSN: "50", LastLSN: "120", End: at(1)},
		{Key: "c", FirstLSN: "120", LastLSN: "300", End: at(2)}, {Key: "d", FirstLSN: "500", LastLSN: "600", End: at(4)}}
	Sort(bs)
	c := Chain(bs, "110", at(0))
	if len(c) != 3 || c[2].LastLSN != "400" {
		t.Fatalf("chain %+v", c)
	}
	if Chain(bs, "40", at(0)) != nil { // the first log starts after the backup: broken
		t.Fatal("chain over a gap")
	}
	// The database was dropped and made again with the same name: its earlier life left logs
	// with the same LSNs that end before this full backup; they must not join the chain.
	old := []Backup{{Key: "o1", FirstLSN: "100", LastLSN: "130", End: at(-20)}, {Key: "o2", FirstLSN: "130", LastLSN: "160", End: at(-19)}}
	cur := []Backup{{Key: "n1", FirstLSN: "105", LastLSN: "140", End: at(1)}, {Key: "n2", FirstLSN: "140", LastLSN: "170", End: at(2)}}
	mix := append(append([]Backup{}, old...), cur...)
	Sort(mix)
	if c := Chain(mix, "110", at(0)); len(c) != 2 || c[0].Key != "n1" || c[1].Key != "n2" {
		t.Fatalf("recreated database chain %+v", c)
	}
	// A log backup ran while a long full backup did (started at 0, finished at 10): it holds
	// the full backup's last LSN and ended at 5, before the full backup finished.
	during := []Backup{{Key: "l1", FirstLSN: "100", LastLSN: "150", End: at(5)}, {Key: "l2", FirstLSN: "150", LastLSN: "200", End: at(12)}}
	if c := Chain(during, "120", at(0)); len(c) != 2 || c[0].Key != "l1" {
		t.Fatalf("log taken during the full backup: %+v", c)
	}
}
