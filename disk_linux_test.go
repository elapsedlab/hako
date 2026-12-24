package main

import "testing"

func TestDiskUnit(t *testing.T) {
	// A 494 GB Mac disk as Docker Desktop reports it.
	d := newDisk(120_600_000, 77_600_000, 77_600_000, unit(1<<20, 4096))
	if d.Total != 493_977_600_000 || d.Free != 317_849_600_000 || d.Used != 176_128_000_000 {
		t.Fatalf("got %+v", d)
	}
	if unit(512, 0) != 512 {
		t.Fatal("no fallback to bsize")
	}
}
