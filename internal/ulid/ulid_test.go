package ulid

import (
	"strings"
	"testing"
	"time"
)

func TestNewShape(t *testing.T) {
	id := New("mem", time.Now())
	if !strings.HasPrefix(id, "mem_") {
		t.Fatalf("id %q is missing its prefix", id)
	}
	body := strings.TrimPrefix(id, "mem_")
	if len(body) != 26 {
		t.Fatalf("id body %q has %d characters, want 26", body, len(body))
	}
	for _, r := range body {
		if !strings.ContainsRune(alphabet, r) {
			t.Fatalf("id body %q contains %q, which is outside the alphabet", body, r)
		}
	}
}

func TestNewIsSortableAndUnique(t *testing.T) {
	// A frozen clock is the hard case: every ID lands in the same millisecond,
	// so ordering and uniqueness rest entirely on the entropy increment.
	now := time.UnixMilli(1_800_000_000_000)
	seen := make(map[string]bool)
	prev := ""
	for i := 0; i < 5000; i++ {
		id := New("evt", now)
		if seen[id] {
			t.Fatalf("duplicate id %q after %d ids", id, i)
		}
		seen[id] = true
		if id <= prev {
			t.Fatalf("id %q does not sort after %q", id, prev)
		}
		prev = id
	}

	later := New("evt", now.Add(time.Millisecond))
	if later <= prev {
		t.Fatalf("id from a later millisecond %q does not sort after %q", later, prev)
	}
}
