# CG query plans

How the tempo-rs engine runs TraceQL over a CG file. This is the engine, not the format: the
format is in [CG_SPEC.md](CG_SPEC.md), and another engine could read CG files with other plans.
The optimizer rules are in [OPTIMIZER_RULES.md](OPTIMIZER_RULES.md).

A query runs by executing a physical plan, node by node; what `explain` prints is what ran.

## 1. Layers

```text
TraceQL text
  -> AST                    filter and pipeline (spanset boundaries not kept yet:
                            `{A} && {B}` parses as `{A && B}`)
  -> TraceQL logical plan   meaning: level conditions, SameEvent, TraceJoin, Search, Metric (§2)
  -> table logical plan     relational algebra over tables, valid for any file of the schema (§3)
  -> physical plan          per processing window, from its statistics (§4)
  -> interpreter            runs the physical plan; explain / explain analyze print it
```

The first two are TraceQL (`traceql`). The TraceQL compiler (server, CG backend) turns the
TraceQL logical plan into the table logical plan. The last two are generic (`fmt-cg`).

## 2. TraceQL logical plan (`traceql`)

What the query means. No tables or columns.

| node | meaning |
|---|---|
| `Cond(level, field, pred)` | `level` = trace, resource, span or event; `field` = an intrinsic (`duration`, `trace:id`) or an attribute key |
| `And[..]`, `Or[..]` | boolean, over spans |
| `SameEvent[conds]` | the event conditions under one `&&`: all hold on one event of the span |
| `TraceJoin(op, lhs, rhs)` | spanset `&&` / `\|\|`: spans of traces where both / either side matches (later) |
| `LevelFilter(level, pred, child)` | the spans of `child` whose `level` row (their trace, their resource, or the span itself) satisfies `pred`; `pred` may use fields TraceQL does not expose (trace start and end time) |
| `Search(limit, spans_per_spanset, filter)` | the first `limit` traces with a matching span, with each trace's metadata, its first spans, their matched-condition attributes and the match count |
| `Metric(fn, by, grid, filter)` | `fn` = `rate` or `count_over_time`; `by` = one field; `grid` = `(start, end, step)`, the buckets; the filter's spans counted per bucket and `by` value |

**Request parameters are not TraceQL.** The time range, limit, spans per spanset and the metrics
grid come with the request. The parser's tree has none of them. The request handler wraps the
parsed filter, without editing it:

- search: `LevelFilter(trace, start_time <= end and end_time >= start, filter)` (Tempo keeps
  the traces that overlap the range; TraceQL has no trace end time field, so this cannot be
  written as TraceQL conditions);
- metrics: `LevelFilter(span, start_time > start and start_time <= end, filter)`, and `grid`
  on `Metric`.

The wrapper sits at the top; the table-plan optimizer moves it to its place (§3.1). Picking the
blocks whose `meta.json` time range overlaps the request happens before any plan, also in the
caller.

## 3. Table logical plan (`fmt-cg`): relational algebra

Operators over relations (rows with named columns), as in relational algebra. Every table has
an implicit `#row` column (the row id).

| node | gives |
|---|---|
| `Scan(t, cols)` | the rows of table `t` with the listed columns |
| `Filter(pred, in)` | the rows of `in` where `pred` holds |
| `Project(exprs, in)` | per row of `in`, the listed expressions (`bucket = (start_ns - start) / step`, `trace_id`, ...) |
| `Join(kind, on, l, r)` | `kind` = inner, left, semi; `on` = `l.x = r.#row`, or `l.#row in r.range` |
| `Aggregate(keys, aggs, in)` | one row per distinct `keys`; `aggs` = `count()`, `first(x)` (first in `#row` order that is not null), `first_n(n, cols)`, `any(x)`, `min` / `max` |
| `Union`, `Intersect` | rows of relations with the same columns, deduplicated |
| `Limit(n, in)` | the first `n` rows of `in`, in its order |

Two column expressions make the generic operators fit nested data without a nesting concept:

- **Range of an offset column**: `t.c..next` is the range `[c[r], c[r+1])` (the last row: up to
  the other table's row count). `traces.first_span..next` is "the spans of this trace". Any int
  column can be read this way; only the query compiler knows when it makes sense.
- **Key of a semi-structured column**: `t.attrs["k"]`. In a predicate it compares the values of
  the literal's type (`span.x = 5`: the int values of `x`, no cast; Tempo's rule) and holds
  when some entry of the row holds it. In a projection it is the row's first entry with key
  `k` (null when absent).

TraceQL rules become plain relational shapes:

| TraceQL | table plan |
|---|---|
| span condition | `Filter` on a `spans` scan |
| trace / resource condition | `Join(semi, on spans.#row in t.first_span..next)` with the filtered `traces` / `resources` |
| event conditions under one `&&` | one `Filter` on an `events` scan (all on the same event row), then `Join(semi, on events.#row in spans.first_event..next)` |
| `Or` across tables | `Union` of the span relations |
| `{A} && {B}` (later) | traces semi-joined with A and with B, `Intersect`, then each side semi-joined back |
| `by(resource.x)` | `Join(inner)` span -> its resource, then `Project` the key |
| `by(event.x)` (first hit) | `Aggregate(keys = span, first(events.attrs["x"]))`, `Join(left)` back to spans |
| search output | `Join(inner)` span -> its trace, `Aggregate(keys = trace, count(), first_n(..))`, `Limit` |
| `LevelFilter(trace, pred, child)` | `Join(semi, on s.#row in t.first_span..next)(child, Filter(pred, Scan(traces t)))` at the top |
| `LevelFilter(span, pred, child)` | `Filter(pred, child)` at the top |

## 3.1. Table-plan rewrites: predicate pushdown

A filter added at the top is moved down to where its table is read, as in any relational
optimizer:

| rule | rewrite |
|---|---|
| P1 into the scan | `Filter(p, Scan(t))` where `p` uses only `t`'s columns: one `Filter` on that scan, ANDed with the one already there |
| P2 merge semi joins | two semi joins with the same table on the same range -> one, with the two filters ANDed (one `traces` scan, not two) |
| P3 through set operations | `Filter(p, Union(a, b))` -> `Union(Filter(p, a), Filter(p, b))`; the same for `Intersect` and for a semi join's left side |
| P4 stop at existence | a span filter is not pushed below a semi join whose right side it does not belong to, nor into the sides of `{A} && {B}`: there it would change which traces qualify, not only which spans are returned. It stays above the `Union` that returns the spans |

A trace-level filter can go into both sides of `{A} && {B}`: both sides are spans of the same
trace, so filtering the trace first gives the same traces.

## 4. Physical plan (`fmt-cg`)

How, for one window, from its statistics (`fmt_cg::plan::physical::Phy`, built by
`plan::planner`). Every node is one executable operation. Every relation is sorted by the `#row`
of its driving table, so joins and set operations are merges on row ids.

| node | implements | does |
|---|---|---|
| `Fetch(reads)` | - | one I/O wave: the column pages, key-major runs and dictionaries known before execution |
| `All(t)` | `Scan` | every row of `t` in the window |
| `Empty(t)` | any | proven empty from footer statistics (zones, the run directory, window rows) |
| `ColScan(t.c, pages, test)` | `Scan` + `Filter` on a column | walk the listed pages; `test` = `DictIds{..}` (dictionary resolved first), `IntRange`, `RawEq`, `Regex` |
| `RunScan(t.c, key, runs, test)` | `Scan` + `Filter` on a key | walk the key's runs in a key-major group; gives their rows, optionally with carried columns |
| `RowMajorScan(t.c, key, test)` | same | walk the row-major entries for the key |
| `Gather(cols)` | `Scan` columns at rows | read columns at the input's rows (pages chosen by their row ranges); deferred to the aggregate above it, so only kept rows are read |
| `RowTest(pred)` | `Filter` | a residual filter over gathered columns |
| `RangeExpand(l.c..next)` | `Join(.., on r.#row in l.c..next)` driven by `l` | per left row, the right rows of its range |
| `RangeLocate(l.c..next)` | the same join driven by `r` | per right row, the left row whose range holds it (binary search) |
| `Carried(col)`, `CarriedRange(c, count)` | the same join, removed | the key-major group stores the left row (or a row range) per entry (`events.span`, `resources` span ranges); no offset column read |
| `MergeSemi`, `MergeJoin(inner \| left)`, `HashJoin` | `Join` | joins on row ids; `HashJoin` on equal values of two expressions |
| `MergeIntersect`, `GallopIntersect` | `Intersect` | row-id set operations; stop once empty |
| `MergeUnion` | `Union` | |
| `Project(exprs)` | `Project` | |
| `StreamAggregate`, `DictAggregate`, `HashAggregate` | `Aggregate` | input sorted by keys (events by span, spans by trace); keys that are dictionary columns grouped by dictionary ids, strings mapped once at the end; else hashed |
| `BucketOf(t.c, start, step)` | `Project(bucket = ..)` + the metrics time `Filter` | reads the coarsest stored rounded start column that divides both the step and `start` (15s, 60s, 300s, 3600s; else nanoseconds), drops rows outside `(start, end]` and buckets the rest |
| `StreamLimit(n)` | `Limit` | stops once `n` rows are out; across windows, the remaining windows are not opened |
| `Named(name)`, `Ref(name)` | a relation used twice | computed once, then reused: the plan is a DAG |

One logical node can become different physical nodes; the planner picks by footer statistics:

- `Filter(t.attrs["k"] ..)` on a `Scan` -> `RunScan` (key-major group) or `RowMajorScan`, by
  bytes to read (the cost rule in `OPTIMIZER_RULES.md`);
- a range join -> `RangeExpand` from the side with fewer rows, `RangeLocate` from the other, or
  `Carried` / `CarriedRange` when the right rows come from a key-major group that carries the
  left row.

`Fetch` is explicit so a window costs one request per region it reads, not a request per leaf.
Not built yet: `Restrict(range, scan)`, a scan limited to a row range taken from a sibling (a
second wave that saves the bytes of a run outside the range; `CG_EXAMPLE_PLANS.md` E4).

## 5. Example plans

`CG_EXAMPLE_PLANS.md` holds the plans `rustquerier explain --analyze` prints for seven example
queries: trace + span + event search with a time range and limit, same-event conditions, OR across
levels, a selective trace id, two spansets, and metrics `by()` a resource and an event attribute.

## 6. Execution and explain

- One interpreter (`plan::exec`) walks the physical plan; a node does only its own operation.
- `rustquerier explain` prints the TraceQL logical, table logical and physical plans (first
  window).
- `explain --analyze` adds, per node, rows in and out, bytes and time, recorded by the same run.
  The plan cannot drift from what ran.
- The vP5 backend keeps its own path: its Dremel row numbers do not fit these nodes.
