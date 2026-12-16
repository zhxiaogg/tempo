# CG: rationale

Why the format is the way it is: the cost model, each decision with the alternatives that were
rejected, and the reasons for the writer's default settings. The history of who agreed what, and
when, is in [NEW_FORMAT.md](NEW_FORMAT.md).

## 1. Cost model

Tempo reads a block with effectively one request in flight per query, through 2 MiB buffered
reads per region. On an object store:

- one request is one round trip (S3: about 10-20 ms to the first byte, then about 50-100 MB/s
  per connection), so a 1-2 MiB read spends about as long transferring as waiting;
- every separate byte range costs at least one request;
- metadata that must be read before data adds a dependent round trip, unless it is in the footer
  (read once per request) or arrives in the same request as the data.

Tracing every request of the benchmark suite on vParquet5 (`rustquerier probe --io-trace`)
showed where a columnar layout spends requests:

| request cost | cause |
|---|---|
| one per file footer | metadata split across several files or footers |
| per column read page-selectively | page indexes (ColumnIndex, OffsetIndex), read before the pages |
| per row group | per-child pointer columns joining tables, read before the child rows |
| per row group per string filter | one dictionary per column chunk, shared by every attribute key, read whole even for a key with a handful of values |

**Goal:** requests per query no higher than vParquet5 for every suite query, bytes and latency
no worse, with a generic (not tracing-specific) layout. The format is chosen on size and I/O
merit, not on what is easiest to build.

**Method:** compute requests and bytes per suite query from the spec first, then build and verify
with `--io-trace` and benchmarks. A variant earns its place by measurement.

## 2. Decisions

| # | decision | rejected alternatives and why |
|---|---|---|
| D1 | File → tables → column groups → pages → one buffer per column per page | One nested record (Parquet): levels cost 42% of the block and every scan replays them |
| D2 | Tables link by offsets on the parent (`first_span`); a trace points straight at its first span | Rep/def levels (above). A pointer on every child (`span.trace_row`): 8x more entries, and a separate column read before the child rows (+48 requests on one metrics query in round 1). Chains (trace → resource → scope → span): one dependent read per level |
| D3 | A column group is schema config: the columns usually read together. Each group flushes chunks on its own, and chunks of different groups interleave | One column per group: a gather of k co-read columns costs k requests. Row groups or segments shared by all groups: the writer must buffer a whole row group, and small groups are cut into many small pieces |
| D4 | One footer, read in one request, holds every page and run | A page map at the start of each page, or Parquet page indexes: a dependent read before the data (up to 144 requests per query on vParquet5). Several footers (one per table file, as in the flat-Parquet experiment): 22 footer requests |
| D5 | No row groups, checkpoints or anchors: rows are numbered over the whole file, and readers cut windows from zone maps | Checkpoints every ~10 MB (the first design) and footer anchors per trace page (up to version 3): extra footer data that zone maps already imply once the `traces.first_*` pages share their cuts (`cut_with`) |
| D6 | A semi-structured column is stored by one or both of: a row-major copy (every attribute of these rows) and a key-major copy (runs of one (key, type), each with its own dictionary and carried owner columns) | Key-major only: one trace's attributes are spread over every key's runs (an estimated 10-20 reads for trace by id). Row-major only: a filter reads every key. The second copy costs about 20% of the file |
| D7 | One value buffer per type (string, int, double, bool); arrays are typed and stored per element | A dense union with type ids: rarely supported by decoders, and a per-row type tag that runs make unnecessary |
| D8 | Parquet's value encodings through shared encoders, zstd level 1 unless raw is smaller | A new encoding set first: answers must match Go Tempo's exactly, so the first version reuses proven encoders. Cascading encodings are a proposed variant ([CG_VARIANTS.md](CG_VARIANTS.md) §7) |
| D9 | Variants everywhere: the footer, group layout and encodings carry codes; new ones are added for experiments | A fixed layout: every experiment would fork the format |
| D10 | Tempo's dedicated columns are not part of the format; the reader applies their semantics from `meta.json` | Fixed spare columns: per-key runs already give every key its own storage |
| D11 | `fmt-cg` knows no tracing: tables, columns and groups come from the schema, which is stored as data | A tracing-specific format: the same layout serves any nested or semi-structured data |
| D12 | Trace-major sort order (trace id, resource, scope, span); no time slabs | Time slabs break trace-by-ID locality: one trace would span several slabs |
| D13 | Attribute index key is (key, value type), with no type cast at write time | Casting `"500"` to an int at write time changes Tempo's answers: TraceQL matches by the literal's type |

## 3. Writer settings and why

| setting | default | reason |
|---|---|---|
| chunk size | 2 MiB, including dictionaries | one chunk is one read window: a point read gets the dictionary and any page in one request; a scan costs about one request per chunk however chunks interleave. 1 MiB chunks doubled a scan's requests; 4 MiB chunks cost two windows per point read |
| dictionary fallback | a quarter of the chunk | near-unique strings (`events.name`: a 52 MB dictionary) would otherwise fill chunks with dictionary |
| page size | 256 KiB uncompressed (4 MiB for the row-major copy) | gathers read pages as finely as Tempo's parquet-go does; the point copy is read by whole pages, so larger pages mean fewer footer entries |
| key-major flush | about 256 MiB of entries per level | a rare key costs one request per flush; 8-12 flushes per level on the 2.4 GB bench block (24 at one flush per row group). It is also the writer's largest memory cost |
| per-run dictionaries | one per string run, unless ≥ 64 values and > 50% distinct | removes the shared-dictionary cost: a filter on a small key reads only that key's dictionary |
| carried columns | resource and scope entries carry `[first_span, span_count]`; event and link entries carry `span` | a filter or group-by on a resource or event attribute maps to spans with no link column read |
| footer streams | 12 column-wise streams per section, zstd | about half the bytes of a row-wise footer (553 KB on the 2.4 GB block) |
| read windows | about 512K spans, cut at trace boundaries | smaller windows let a limited search stop sooner; larger ones cost metrics more requests and dictionary merges |

## 4. Measured anchors

On the 2.4 GB vParquet5 benchmark block (tenant 3, block `000528f4`):

| measure | value |
|---|---|
| vParquet5 block | 2,394 MB |
| CG block (version 4) | 1,353 MB |
| rep/def levels in vParquet5 | about 1.0 GB (42%) |
| columns more than 90% null in vParquet5 | 43, 472 MB |
| suite answers equal to Go Tempo's | all |

Query results against Go Tempo are in [benchmark/](benchmark/README.md).

## 5. Open questions

- **Writer memory.** The key-major copy is sorted by key, so it buffers about 256 MiB per level;
  writer peak was 3.4 GB on the bench block. Options: count real bytes instead of an estimate,
  avoid the merged copy at flush, or flush the largest keys first and let compaction re-sort.
- **Integrity.** Version 4 has no checksums.
- **Footer growth.** The footer grows with page and run count; past one read window, zone maps
  or groups' sections may move out of it.
