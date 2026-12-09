package wal

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// redactSuffix names the copy of a segment that Redact writes before renaming
// it over the segment. It is not a segment name, so a leftover copy is never
// read as part of the log; Open removes it.
const redactSuffix = segmentSuffix + ".redact.tmp"

// AfterRedactStep, if set, is called at each step of rewriting a segment in
// Redact: "copied" once the copy is complete and flushed, "renamed" once it
// has replaced the segment, "synced" once the directory has been flushed.
// Tests use it to capture what a crash at that point would leave behind.
var AfterRedactStep func(step, path string)

func redactStep(step, path string) {
	if AfterRedactStep != nil {
		AfterRedactStep(step, path)
	}
}

// Redact replaces the payloads of records in closed segments, and returns how
// many segment files it rewrote. It is the one exception to the rule that a
// log is never rewritten, and exists only so that a purge can remove values
// from the history: the caller must have made the decision to purge durable in
// the log before calling it.
//
// It never changes how many records there are or their indexes. Each affected
// segment is copied frame by frame with the replacements substituted, every
// frame keeping its kind and getting a fresh checksum; the copy is flushed,
// read back and validated, then renamed over the segment and the directory is
// flushed. At every instant each segment file is either the old one or the
// complete new one. A crash between two segments leaves some rewritten and
// some not; calling Redact again with the same replacements finishes the job
// and rewrites a segment that is already done to the same bytes.
//
// Redact rewrites segments only. The files in which recovery set aside
// incomplete writes (.torn-*) may hold copies of the same values; the caller
// deletes them (the engine's purge does).
//
// Every index must be in a closed segment: rotate first. Nothing is changed
// if any index or payload is refused. Reads wait while a segment is swapped,
// so no read mixes the old file with the new one; appends are not held up.
func (l *Log) Redact(replacements map[uint64][]byte) (int, error) {
	for _, p := range replacements {
		switch {
		case len(p) == 0:
			return 0, ErrEmpty
		case len(p) > MaxRecordSize:
			return 0, ErrTooLarge
		}
	}
	// maint keeps DropBefore from deleting a segment while it is rewritten;
	// rmu keeps readers from reading one while it is swapped.
	l.maint.Lock()
	defer l.maint.Unlock()
	l.rmu.Lock()
	defer l.rmu.Unlock()

	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return 0, ErrClosed
	}
	closed := append([]*segment(nil), l.segments[:len(l.segments)-1]...)
	first, active := l.segments[0].first, l.segments[len(l.segments)-1].first
	l.mu.Unlock()

	indexes := make([]uint64, 0, len(replacements))
	for i := range replacements {
		switch {
		case i < first:
			return 0, fmt.Errorf("%w: record %d", ErrCompacted, i)
		case i >= active:
			return 0, fmt.Errorf("wal: record %d is not in a closed segment (the active one starts at %d); rotate first", i, active)
		}
		indexes = append(indexes, i)
	}
	sort.Slice(indexes, func(a, b int) bool { return indexes[a] < indexes[b] })

	rewritten := 0
	for _, s := range closed {
		var mine []uint64
		for _, i := range indexes {
			if i >= s.first && i < s.first+s.count {
				mine = append(mine, i)
			}
		}
		if len(mine) == 0 {
			continue
		}
		next, err := l.redactSegment(s, replacements)
		if err != nil {
			return rewritten, err
		}
		rewritten++
		l.mu.Lock()
		for k, cur := range l.segments {
			if cur == s {
				l.segments[k] = next
				l.bytes += next.size - s.size
				break
			}
		}
		l.mu.Unlock()
	}
	return rewritten, nil
}

// redactSegment rewrites one closed segment with the replacements that fall
// in it and returns its new description. The caller holds l.maint and l.rmu.
func (l *Log) redactSegment(s *segment, replacements map[uint64][]byte) (*segment, error) {
	if err := s.load(); err != nil {
		return nil, err
	}
	tmp := strings.TrimSuffix(s.path, segmentSuffix) + redactSuffix
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("wal: remove %s: %w", tmp, err)
	}
	offsets, size, err := copyRedacted(s, tmp, replacements)
	if err != nil {
		os.Remove(tmp)
		return nil, err
	}
	// Read the copy back with the code that validates segments, before it
	// replaces the only other copy of these records.
	f, err := os.Open(tmp)
	if err == nil {
		var end int64
		var damage string
		var count uint64
		if err = checkHeader(f, tmp, size); err == nil {
			end, damage, err = scanFrames(f, headerSize, size, func(int64, uint32) { count++ })
		}
		f.Close()
		if err == nil && (damage != "" || end != size || count != s.count) {
			err = fmt.Errorf("%w: %s: the copy reads back as %d records ending at %d (%s), want %d ending at %d",
				ErrCorrupt, tmp, count, end, damage, s.count, size)
		}
	}
	if err != nil {
		os.Remove(tmp)
		return nil, fmt.Errorf("wal: redact %s: %w", s.path, err)
	}
	redactStep("copied", s.path)
	if err := os.Rename(tmp, s.path); err != nil {
		os.Remove(tmp)
		return nil, fmt.Errorf("wal: redact %s: %w", s.path, err)
	}
	redactStep("renamed", s.path)
	if err := syncDir(l.dir); err != nil {
		return nil, err
	}
	redactStep("synced", s.path)
	return &segment{path: s.path, first: s.first, count: s.count, offsets: offsets, size: size, loaded: true}, nil
}

// copyRedacted writes a copy of segment s to path with the replacements
// substituted, flushes it, and returns the offsets of its frames and its size.
// Every frame of s is checked on the way: damage is never copied.
func copyRedacted(s *segment, path string, replacements map[uint64][]byte) ([]int64, int64, error) {
	src, err := os.Open(s.path)
	if err != nil {
		return nil, 0, fmt.Errorf("wal: open %s: %w", s.path, err)
	}
	defer src.Close()
	dst, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, 0, fmt.Errorf("wal: create %s: %w", path, err)
	}
	w := bufio.NewWriterSize(dst, 1<<20)
	offsets := make([]int64, 0, s.count)
	off := headerSize
	_, err = w.WriteString(magic)
	var buf []byte
	for k := uint64(0); err == nil && k < s.count; k++ {
		index := s.first + k
		var fh [frameHeaderSize]byte
		if _, err = src.ReadAt(fh[:], s.offsets[k]); err != nil {
			err = readFailure(s.path, index, err)
			break
		}
		n, kind, problem := parseLength(binary.LittleEndian.Uint32(fh[0:4]), MaxRecordSize)
		if problem != "" {
			err = fmt.Errorf("%w: %s: record %d: %s", ErrCorrupt, s.path, index, problem)
			break
		}
		if int64(cap(buf)) < n {
			buf = make([]byte, n)
		}
		buf = buf[:n]
		if _, err = src.ReadAt(buf, s.offsets[k]+frameHeaderSize); err != nil {
			err = readFailure(s.path, index, err)
			break
		}
		if crc32.Checksum(buf, castagnoli) != binary.LittleEndian.Uint32(fh[4:8]) {
			err = fmt.Errorf("%w: %s: record %d: checksum mismatch", ErrCorrupt, s.path, index)
			break
		}
		payload := buf
		if p, ok := replacements[index]; ok {
			payload = p
		}
		binary.LittleEndian.PutUint32(fh[0:4], uint32(len(payload))|kind<<kindShift)
		binary.LittleEndian.PutUint32(fh[4:8], crc32.Checksum(payload, castagnoli))
		offsets = append(offsets, off)
		if _, err = w.Write(fh[:]); err == nil {
			_, err = w.Write(payload)
		}
		off += frameHeaderSize + int64(len(payload))
	}
	if err == nil {
		err = w.Flush()
	}
	if err == nil {
		err = dst.Sync()
	}
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, 0, err
	}
	return offsets, off, nil
}

// removeRedactLeftovers deletes copies that a Redact interrupted by a crash
// left behind. They were never renamed into place, so they hold nothing the
// log needs.
func removeRedactLeftovers(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("wal: list %s: %w", dir, err)
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), redactSuffix) {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("wal: remove %s: %w", e.Name(), err)
			}
		}
	}
	return nil
}
