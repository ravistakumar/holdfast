package wal

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

// FuzzOpenSegment opens a log whose only segment holds arbitrary bytes and
// reads it to the end. Damage must be reported (or a torn tail cut off),
// never a panic, a hang or an allocation the file's own size does not
// justify.
//
//	go test -run '^$' -fuzz FuzzOpenSegment -fuzztime 60s ./internal/wal/
func FuzzOpenSegment(f *testing.F) {
	// Seeds: a real log of a few batches, and its truncations.
	dir := f.TempDir()
	l, err := Open(dir, Options{Sync: SyncNever})
	if err != nil {
		f.Fatal(err)
	}
	for _, batch := range [][][]byte{{[]byte("one")}, {[]byte("two"), []byte("three")}, {make([]byte, 300)}} {
		if _, err := l.Append(batch...); err != nil {
			f.Fatal(err)
		}
	}
	l.Close()
	entries, _ := os.ReadDir(dir)
	for _, en := range entries {
		if filepath.Ext(en.Name()) == segmentSuffix {
			data, _ := os.ReadFile(filepath.Join(dir, en.Name()))
			f.Add(data)
			f.Add(data[:len(data)/2])
		}
	}
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "00000000000000000000"+segmentSuffix), data, 0o600); err != nil {
			t.Fatal(err)
		}
		l, err := Open(dir, Options{Sync: SyncNever})
		if err != nil {
			return
		}
		defer l.Close()
		total := 0
		l.Read(0, math.MaxInt, func(_ uint64, p []byte) error {
			total += len(p)
			return nil
		})
		if total > len(data) {
			t.Fatalf("read %d bytes of records from a %d-byte file", total, len(data))
		}
	})
}
