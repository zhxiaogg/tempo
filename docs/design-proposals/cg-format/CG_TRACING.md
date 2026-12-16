# CG tracing schema

How Tempo traces are stored in CG (`crates/cg-trace`): the tables, the default column groups,
how windows are cut, and a worked two-trace example. To `fmt-cg` this is just a schema; the
meaning of every column below is known only to `cg-trace` and the engine. An interactive version
of the example is [cg-two-traces.html](cg-two-traces.html).

## 1. Tables

One row per trace, service stat, resource, scope, span, event and link, in trace-major order
(each trace's rows together, in the input block's order: resource, scope, span). A parent stores the row of its first child; a child's
rows are the range up to the next parent's first child.

| table | columns (physical type, encoding; `z` = zoned, `?` = nullable) |
|---|---|
| traces | `trace_id` Bytes raw z, `start_ns` z, `end_ns` z, `duration_ns` z (I64 delta), `root_service`, `root_span` (dict), `first_stat`, `first_resource`, `first_span`, `first_scope`, `first_event`, `first_link` (I32 delta, z) |
| service_stats | `service_name` dict, `span_count`, `error_count` |
| resources | `service_name` dict, `dropped_attrs`, `first_scope`, `first_span`, `span_count` (carry-only), `attrs` |
| scopes | `name`, `version` (dict), `dropped_attrs`, `first_span`, `span_count` (carry-only), `attrs` |
| spans | `span_id` raw, `parent_span_id` raw ?, `parent_id`, `nested_left`, `nested_right`, `child_count`, `name` dict, `kind`, `trace_state` raw, `start_ns` z, `duration_ns` z, `status_code` z, `status_message` raw, `dropped_attrs`, `dropped_events`, `dropped_links`, `rounded_15`, `rounded_60`, `rounded_300`, `rounded_3600`, `first_event`, `first_link`, `attrs` |
| events | `time_since_start_ns`, `name` dict, `dropped_attrs`, `span` (carry-only), `attrs` |
| links | `trace_id`, `span_id`, `trace_state` (raw), `dropped_attrs`, `span` (carry-only), `attrs` |

Ints without a stated type are I32 (I64 for times, durations, `kind` and `status_code`), all
`DELTA_BINARY_PACKED`. `attrs` is the semi-structured attribute column of every owner table.

## 2. Default column groups

| table | structured groups | attrs groups (row-major, key-major + carried columns) |
|---|---|---|
| traces | `tid` {trace_id}; `tmeta` {start_ns, duration_ns, root_service, root_span, first_stat, first_resource, first_span}; `trest` {end_ns}; `tcuts` {first_scope, first_event, first_link}, cut with `tmeta` | |
| service_stats | `ss` {service_name, span_count, error_count} | |
| resources | `res` {service_name, dropped_attrs, first_scope, first_span} | `attrs`, `attrs_km` carrying {first_span, span_count} |
| scopes | `scope` {name, version, dropped_attrs, first_span} | `attrs`, `attrs_km` carrying {first_span, span_count} |
| spans | `sname` {name}; `sfilter` {kind, status_code}; `sdur` {duration_ns}; `sstart` {start_ns}; `sid` {span_id}; `stree` {parent_id, nested_left, nested_right, child_count}; `r15`, `r60`, `r300`, `r3600`; `slinks` {first_event, first_link}; `srest` {parent_span_id, trace_state, status_message, dropped_*} | `attrs`, `attrs_km` |
| events | `ev` {time_since_start_ns, name, dropped_attrs} | `attrs`, `attrs_km` carrying {span} |
| links | `ln` {trace_id, span_id, trace_state, dropped_attrs} | `attrs`, `attrs_km` carrying {span} |

Row-major `attrs` groups use 4 MiB pages. A "columns" variant (one group per column, the
`traces.first_*` columns together) exists for experiments (`column_groups`).

Notes:

- **Carry-only columns.** `resources.span_count`, `scopes.span_count`, `events.span` and
  `links.span` are stored in no structured group, only as values the key-major entries carry. A
  filter on a resource or event attribute gets its spans from the run alone.
- **Rounded starts.** All four `rounded_*` columns are kept: metrics read the coarsest one that
  divides the step.
- **`parent_span_id`** is null when it equals the id derived from `parent_id` within the trace,
  and stored otherwise (for example a root whose parent is outside the trace).
- **Not stored.** `TraceIDText` (written but never read by Tempo) and Tempo's dedicated columns:
  the reader applies dedicated-column semantics from `meta.json` over `attrs`.
- **Block metadata** (time range, sizes, dedicated columns, `footerSize`) stays in Tempo's
  `meta.json`, next to the file.

## 3. Windows

A reader works in windows: a row range of every table, cut at trace boundaries
(`cg_trace::windows`). The pages of `tmeta` start at certain traces; `tcuts` is cut with `tmeta`,
so all six `traces.first_*` columns have pages starting at those same traces. At such a page
start, the zone minimum of each `first_*` column is the first row of its table for that trace. A
window is a run of these cuts, about 512K spans each. A Tempo job is a range of cuts
(`shards.json` maps vParquet5 row groups to cut ranges for benchmarks).

## 4. Worked example: two traces

Trace A: service `api`, root span `GET /users` with child `db query`, which has one event
`retry` with attribute `attempt = 1`. Trace B: service `web`, one span `GET /` with an error status.

```text
traces          row  trace_id  first_stat  first_resource  first_scope  first_span  first_event
                0    A         0           0               0            0           0
                1    B         1           1               1            2           1

resources       row  service_name  first_scope  first_span  span_count*
                0    api           0            0           2
                1    web           1            2           1

spans           row  name        status  first_event   (events of span r: [first_event[r], first_event[r+1]))
                0    GET /users  unset   0             -> []
                1    db query    unset   0             -> [0]
                2    GET /       error   1             -> []

events          row  name   span*
                0    retry  1

* carry-only: stored only in the key-major runs
```

Span attributes, row-major copy (`spans.attrs`), one entry per row, in owner order:

```text
entry  owner  key               vtype   value
0      0      http.method       string  GET
1      0      http.status_code  int     200
2      1      db.system         string  pg
3      2      http.method       string  GET
4      2      http.status_code  int     500
```

The same attributes, key-major copy (`spans.attrs_km`), one flush. Key dictionary (footer):
`0 db.system`, `1 http.method`, `2 http.status_code`.

```text
run  key               type    owners  dictionary  values   zone
0    db.system         string  1       [pg]        [0]
1    http.method       string  0, 2    [GET]       [0, 0]
2    http.status_code  int     0, 2                [200, 500]  200..500
```

Event attributes, key-major (`events.attrs_km`), with the carried `span`:

```text
run  key      type  owners  values  span (carried)
0    attempt  int   0       [1]     [1]
```

**`{ span.http.status_code = 500 }`**

1. Footer: in `spans.attrs_km`, key id 2 with type int is run 2; its zone 200..500 holds 500.
2. Read run 2 (one byte range): owners [0, 2], values [200, 500], so span 2 matches.
3. Find span 2's trace: binary search over `traces.first_span` [0, 2] gives trace 1 (B).

No other key's attributes are read.

**`{ event.attempt = 1 }`**: the `attempt` run gives event 0, and its carried `span` gives span 1
directly. The `events` table is not read.

**Trace by id `B`**: `tid` pages give row 1. Then read the pages that hold row 1 of each traces
group, resource row 1, spans [2, 3), events [1, 1), and the row-major entries with owner 2
(found with the zoned `owner` column of the entry pages).
