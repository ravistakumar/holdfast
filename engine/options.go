package engine

import (
	"log/slog"
	"time"

	"github.com/ravistakumar/holdfast/embed"
	"github.com/ravistakumar/holdfast/internal/wal"
)

// SyncPolicy says when writes are forced to stable storage.
type SyncPolicy = wal.SyncPolicy

// Sync policies.
const (
	// SyncAlways fsyncs before every write is acknowledged. Nothing that was
	// acknowledged is lost in a crash or power failure. This is the default.
	SyncAlways = wal.SyncAlways
	// SyncInterval fsyncs in the background. Faster, but a power failure can
	// lose the last interval's worth of acknowledged writes.
	SyncInterval = wal.SyncInterval
	// SyncNever leaves flushing to the operating system. For tests and
	// throwaway data.
	SyncNever = wal.SyncNever
)

// ParseSyncPolicy converts "always", "interval" or "never" to a SyncPolicy.
func ParseSyncPolicy(s string) (SyncPolicy, error) { return wal.ParseSyncPolicy(s) }

// Options configures an Engine. Only Dir is required.
type Options struct {
	// Dir is the data directory. It is created if missing, and locked so two
	// processes cannot open it at once.
	Dir string

	// Embedder turns memory text into vectors. Nil disables server-side
	// embedding: memories are then searchable by keyword, and by vector only
	// when callers supply their own embeddings.
	Embedder embed.Embedder

	// Sync is the durability policy. The zero value is SyncAlways.
	Sync SyncPolicy
	// SyncEvery is the background fsync period under SyncInterval.
	SyncEvery time.Duration
	// SegmentSize is the size at which a log segment is closed and a new one
	// started. Zero means 64 MiB.
	SegmentSize int64

	// Limits bounds the size of individual values. Zero fields take defaults.
	Limits Limits

	// StateHistory is how many past versions of each state document are kept
	// in memory for state_history. Older versions remain in the log and are
	// reachable with time travel. Zero means 16.
	StateHistory int

	// ViewCache is how many time-travel snapshots are kept in memory.
	// Zero means 4.
	ViewCache int

	// SnapshotEvery is how many records are written to a namespace between
	// snapshots of its state on disk. Opening a namespace loads its newest
	// snapshot and replays only the records after it. A snapshot is also
	// written at clean shutdown. Zero means 10,000; negative turns snapshots
	// off (and with them compaction).
	SnapshotEvery int

	// RetainFor and RetainRecords bound how much history is kept. Zero for
	// both, the default, keeps everything: time travel and log_read reach
	// back to the first record, and deleted data stays in the log. Otherwise
	// log segments and snapshots are deleted once they are older than both
	// bounds allow: history must stay readable for RetainFor back from now,
	// and for the last RetainRecords records. Reading further back is an
	// error that names the oldest point kept.
	RetainFor     time.Duration
	RetainRecords uint64

	// ExactVectorSearch makes every vector search scan every vector of the
	// namespace. By default a namespace with VectorIndexMinSize vectors or
	// more clusters them and reads only the clusters that can hold the
	// nearest ones: exact where the vectors cluster, which embeddings of
	// varied texts do, and otherwise a search stops after reading half of
	// them, which finds about 97% of the true top ten. See
	// internal/vector.IVF.
	ExactVectorSearch bool
	// VectorIndexMinSize is the number of vectors from which a namespace's
	// vector search reads selectively. Zero means 20,000; below it a search
	// takes about a millisecond anyway.
	VectorIndexMinSize int

	// MaxNamespaces is how many namespaces the data directory may hold. A
	// write that would create one more is refused with failed_precondition;
	// namespaces that already exist keep working even if there are more of
	// them than the limit. Each namespace in use keeps a file open, so this
	// also bounds open files. Zero means no limit.
	MaxNamespaces int

	// Now supplies the commit clock. Tests replace it; leave nil otherwise.
	Now func() time.Time

	// Logger receives operational messages. Nil discards them.
	Logger *slog.Logger
}

// Limits bounds the size of individual values, so that one request cannot
// take an outsized share of memory or log space.
type Limits struct {
	MaxContentBytes  int // text of one memory; default 64 KiB
	MaxValueBytes    int // one state document; default 1 MiB
	MaxPayloadBytes  int // one event payload; default 1 MiB
	MaxMetadataBytes int // metadata or attributes object; default 64 KiB
	MaxRefs          int // entity references on one record; default 64
	MaxAliases       int // aliases on one entity; default 64
	MaxBatch         int // records in one batch call; default 256
}

func (l Limits) withDefaults() Limits {
	def := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&l.MaxContentBytes, 64<<10)
	def(&l.MaxValueBytes, 1<<20)
	def(&l.MaxPayloadBytes, 1<<20)
	def(&l.MaxMetadataBytes, 64<<10)
	def(&l.MaxRefs, 64)
	def(&l.MaxAliases, 64)
	def(&l.MaxBatch, 256)
	return l
}

const (
	defaultStateHistory = 16
	defaultViewCache    = 4

	// Short strings (kinds, actors, sessions, names) share one bound.
	maxLabelBytes = 256
	// Keys and sources may be paths or URLs, so they get more room.
	maxKeyBytes = 1024
)
