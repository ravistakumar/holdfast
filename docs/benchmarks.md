# How the performance numbers were measured

The README and [ARCHITECTURE.md](../ARCHITECTURE.md) quote a few numbers to
give a sense of scale. This page says where each one comes from, so that
anyone can rerun it, and how far to trust it. They are a sanity check on one
machine, not a benchmark suite and not a comparison with other systems.

## Machine

- iMac, Apple M4 (4 performance and 6 efficiency cores), 24 GB memory,
  internal SSD
- macOS 27.2, Go 1.27.0
- Benchmarks run with Go's default `GOMAXPROCS` (10 here); "one writer"
  means one calling goroutine, not one thread.

## Commands

```bash
make bench
```

runs everything below and prints the commit, Go version and the machine's
load before and after. The pieces:

```bash
# writes, reads, search and entities: 2,000 iterations each, three runs
go test -run '^$' -bench 'AddMemory|SearchMemories|StatePutAndGet|AppendEvent|Entities' -benchtime 2000x -count 3 ./engine/
# opening a namespace and writing a snapshot: slow, so 10 iterations each
go test -run '^$' -bench 'OpenNamespace|Snapshot' -benchtime 10x -count 3 -timeout 60m ./engine/
# vector index against an exact scan at 50,000 vectors; logs recall and training time
go test -run '^$' -bench 'BenchmarkIVF' -benchtime 200x -v ./internal/vector/
# vector index recall at 12,000 vectors
go test -count=1 -run 'TestIVFRecall' -v ./internal/vector/
```

The benchmarks are in [`engine/bench_test.go`](../engine/bench_test.go) and
[`internal/vector/ivf_test.go`](../internal/vector/ivf_test.go); each says
what it measures.

## Data

- One namespace, in a temporary directory on the internal SSD.
- Memories are synthetic 20-word sentences drawn from a 60-word vocabulary,
  with one metadata field (`project`, ten values). Search queries are 6-word
  sentences from the same vocabulary. The filtered search matches one tenth
  of the memories.
- Embeddings come from the built-in hash embedder (256 dimensions), which
  costs microseconds. With a model server, a write or a search also pays for
  the embedding call, usually far more than everything measured here.
- Writes use `fsync=never` unless the row says otherwise. On macOS Go's file
  sync issues `F_FULLFSYNC`, a full flush of the drive's cache, which is what
  the roughly 3.9 ms per flush measures. Linux `fsync` on a server SSD is
  usually much faster.
- The vector benchmarks use three kinds of vectors: random vectors around
  subtopics of topics (clustered, like embeddings of texts on a range of
  subjects), random vectors scattered around a few hundred centres (no
  clusters the index can use, the hard case), and the hash embedder's
  vectors of the synthetic sentences.

## Results

### Recall of the vector index (measured at commit 4442cdf)

Recall is the share of the exact nearest k that the index also returns.
These runs use fixed random seeds, so they do not depend on the machine or
its load and give the same result every time.

| Vectors | recall@10 | recall@50 |
|---|---|---|
| Clustered, 12,000 / 50,000 | 1.000 / 1.000 | 1.000 / 1.000 |
| Unclustered noise, 12,000 / 50,000 | 0.982 / 0.973 | 0.966 / 0.946 |
| Hash embedder's vectors, 50,000 | 0.997 | 0.986 |

Below 20,000 vectors in a namespace (12,000 here uses a lower threshold to
exercise the index), the engine does not use the index at all: every search is
exact. Filtered searches are exact at any size.

### Timings (measured at commit f398be3 on 2026-12-06)

One `make bench` run on an idle machine: the load average, sampled every 30
seconds, stayed between 1.7 and 4.1 for the whole run. Each benchmark ran
three times; the table gives the middle value, and the three agreed within a
few percent except where a range is shown.

| Operation | Time |
|---|---|
| `memory_add`, without the disk flush | 31 µs (30 to 45) |
| `memory_add`, with `fsync=always`, one writer | 3.9 ms (the flush) |
| `memory_add`, with `fsync=always`, 8 / 32 concurrent writers | 0.99 ms / 0.26 ms per write |
| `state_put` / `state_get`, without the disk flush | 5.7 µs (5.6 to 6.6) / 0.17 µs (0.15 to 0.17) |
| `event_append`, without the disk flush | 10 µs (9.5 to 10.9) |
| `memory_search` hybrid over 1,000 / 10,000 / 50,000 memories | 0.17 ms / 1.5 ms / 6.0 ms |
| `memory_search` vector only over 1,000 / 10,000 / 50,000 memories | 0.07 ms / 0.67 ms / 1.7 ms |
| `memory_search` keyword only over 1,000 / 10,000 / 50,000 memories | 0.07 ms / 0.82 ms / 4.2 ms |
| `memory_search` hybrid with a metadata filter, 1,000 / 10,000 / 50,000 | 0.21 ms / 2.0 ms / 18 ms (17.2 to 18.0) |
| Opening a namespace of 10,000 / 50,000 memories: replaying the log | 0.11 s / 0.61 s |
| Opening it from a snapshot / a snapshot and 1,000 later records | 0.04 s / 0.05 s (10,000); 0.24 s / 0.25 s (50,000) |
| Opening 10,000 memories with 100,000 records of history: log / snapshot | 1.2 s / 0.04 s |
| Writing a snapshot of 10,000 / 50,000 memories | 59 ms (57 to 61) / 0.23 s |
| `entity_resolve` of an unknown name among 1,000 / 10,000 / 50,000 entities | 0.13 ms / 2.3 ms / 13 ms |
| `entity_list`, one page of 1,000 / 10,000 / 50,000 entities | 0.27 ms / 3.2 ms / 19 ms |
| Learning the vector clustering at 50,000 vectors (first search) | 0.36 s |

The clustering time is logged once per kind of vector by `BenchmarkIVF`
(357 to 362 ms across the three kinds), so it is three measurements, not
nine. It times the index alone; in a namespace the first search after the
index is (re)learned pays it on top of the search itself.

The table that stood here before was measured on 2026-12-05 at an earlier
commit, in single runs at a load that was not recorded. This run confirmed
its write-flush, concurrent-writer, opening, snapshot and entity figures;
its searches and its writes without a flush were slower than measured here
(hybrid search over 10,000 memories 2.5 ms, `memory_add` 41 µs,
`state_put` 15 µs). Whether that was load or code changed since is not
known, so only this run is quoted.

An earlier attempt on 2026-12-06 ran with a load average between 38 and 57
from other work on the machine. Under that load `memory_add` took 106 to
139 µs without the flush and 7.6 to 13.9 ms with it, and learning the vector
clustering at 50,000 took 4.8 to 7.3 s: what load does to these numbers,
not what Holdfast costs.

The crash demo's "reopened the data directory in 8ms" in the README is the
output of one run of `make demo`. It times opening a small namespace, and it
varies from run to run.

## Caveats

- **Run on an idle machine.** Check `uptime` first: the load average should
  be well below the number of cores. These benchmarks use several cores at
  once, and other work changes the results severalfold.
- **One machine, synthetic data.** Real text gives the keyword index more
  distinct terms and real embeddings cluster differently. Measure your own
  workload before relying on a number.
- **In-process.** The engine benchmarks call the engine directly. Over HTTP
  or MCP, each call also pays for JSON encoding and the round trip.
- **Single runs are noisy.** Use `-count` and
  [benchstat](https://pkg.go.dev/golang.org/x/perf/cmd/benchstat) to compare
  two commits.
