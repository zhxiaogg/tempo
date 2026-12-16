# CG example query plans

Real plans for the example queries of `CG_QUERY_PLANS.md`, printed by `rustquerier explain
--analyze` on the benchmark CG block (`tempo-large-block` tenant 3, converted from vParquet5 with
2 MiB chunks):

```bash
rustquerier explain --analyze --format cg --block <cg block dir> --query '<traceql>' [flags]
```

Each output has three parts:

- **TraceQL logical**: what the query means, with the request's time range added by the handler.
- **Table logical**: relational operators over the schema's tables, after the pushdown rewrites
  named in the header.
- **Physical, first window**: the operations one processing window runs, with rows in -> out,
  bytes, I/O waves and time per node. The header line gives the time, requests and bytes of the
  whole request.

Aliases: `t` traces, `r` resources, `s` spans, `e` events. Timestamps are Unix nanoseconds; the
block covers 2026-02-25 07:58:56 to 08:24:25 UTC (its `meta.json`).

## E1. Trace + span + event, with search output

`{ trace:rootService = "cortex-gateway" && span.organization != "" && event.zone = "zone-a" }`, limit 20, 3 spans per spanset, time range 08:05:00Z..08:10:00Z.

```bash
rustquerier explain --analyze --format cg --block <cg block dir> --query '{ trace:rootService = "cortex-gateway" && span.organization != "" && event.zone = "zone-a" }' --limit 20 --spp 3 --start 2026-02-25T08:05:00Z --end 2026-02-25T08:10:00Z
```

```text
TraceQL logical
  Search(limit = 20, spans_per_spanset = 3)
    LevelFilter(trace, start_time <= 1772007000000000000 and end_time >= 1772006700000000000)
      And
        Cond(trace, rootService, = "cortex-gateway")
        Cond(span, organization, != "")
        SameEvent
          Cond(event, zone, = "zone-a")
Table logical, after rewrites (p2_merge_semi_joins)
  Limit(20)
    Aggregate(keys = [t.#row], aggs = [trace = any(t.trace_id, t.root_service, t.root_span, t.start_ns, t.duration_ns), matched = count(), spans = first_n(3, s.#row, s.span_id, s.start_ns, s.duration_ns)])
      Join(inner, on s.#row in t.first_span..next)
        Join(semi, on s.#row in t.first_span..next)
          Join(semi, on e.#row in s.first_event..next)
            Filter(s.attrs["organization"] != "")
              Scan(spans s)
            Filter(e.attrs["zone"] = "zone-a")
              Scan(events e)
          Filter(t.root_service = "cortex-gateway" and t.start_ns <= 1772007000000000000 and t.end_ns >= 1772006700000000000)
            Scan(traces t)
        Scan(traces t)
Physical, first window, explain analyze (113.7 ms, 43 requests, 70482147 bytes for the request)
  Fetch traces.first_span p0-14, spans.attrs/key-major [organization/str r811], events.attrs/key-major [zone/str r688], traces.root_service p0-14, traces.start_ns p0-14, traces.end_ns p0-1; planned with the dictionaries of traces.root_service  [rows 0 -> 0, 0 B, 0 waves, 532 us]
  StreamLimit(20)  [rows 0 -> 0, 0 B, 0 waves, 530 us]
    HashAggregate(keys = [t.#row], aggs = [trace = any(t.trace_id, t.root_service, t.root_span, t.start_ns, t.duration_ns), matched = count(), spans = first_n(3, s.#row, s.span_id, s.start_ns, s.duration_ns)])  [rows 0 -> 0, 0 B, 0 waves, 530 us]
      Gather(traces.trace_id, traces.root_service, traces.root_span, traces.start_ns, traces.duration_ns, spans.span_id, spans.start_ns, spans.duration_ns)  [rows 0 -> 0, 0 B, 0 waves, 528 us]
        MergeJoin(inner)  [rows 59982 -> 0, 0 B, 0 waves, 527 us]
          RangeLocate(traces.first_span..next)  [rows 0 -> 0, 0 B, 0 waves, 428 us]
            MergeSemi  [rows 453 -> 0, 0 B, 0 waves, 428 us]
              RangeLocate(traces.first_span..next)  [rows 453 -> 453, 0 B, 0 waves, 131 us]
                MergeSemi  [rows 10548 -> 453, 0 B, 0 waves, 80 us]
                  RunScan(spans.attrs, organization/str r811, DictIds(!= ""))  [rows 0 -> 4335, 0 B, 0 waves, 13 us]
                  Carried(events.span)  [rows 6213 -> 6213, 0 B, 0 waves, 27 us]
                    RunScan(events.attrs, zone/str r688, DictIds(= "zone-a"), carry events.span)  [rows 0 -> 6213, 0 B, 0 waves, 27 us]
              MergeIntersect  [rows 61422 -> 0, 0 B, 0 waves, 296 us]
                ColScan(traces.root_service, p0-14, DictIds(= "cortex-gateway"))  [rows 0 -> 103, 0 B, 0 waves, 66 us, dictionary ids 43]
                ColScan(traces.start_ns, p0-14, IntRange(..=1772007000000000000))  [rows 0 -> 6638, 0 B, 0 waves, 99 us]
                ColScan(traces.end_ns, p0-1, IntRange(1772006700000000000..))  [rows 0 -> 54681, 0 B, 0 waves, 126 us]
          All(traces t)  [rows 0 -> 59982, 0 B, 0 waves, 2 us]
```

The request handler wraps the filter in `LevelFilter(trace, ..)` for the time range, and rewrite
P2 merges that semi join with the `rootService` one: one `traces` scan carries both filters. The
gathers run after the joins, so they read only the pages of matched rows, and `StreamLimit`
stops the window loop after 20 traces. Blocks are sorted by trace id, not time, so the time
`ColScan`s mostly filter rows rather than skip pages; in this first window no trace matches.

## E2. Same-event conditions + span intrinsic

`{ event:name = "exception" && event.exception.type =~ ".*Error" && duration > 1s }`, no limit.

```bash
rustquerier explain --analyze --format cg --block <cg block dir> --query '{ event:name = "exception" && event.exception.type =~ ".*Error" && duration > 1s }'
```

```text
TraceQL logical
  Search(limit = 0, spans_per_spanset = 0)
    And
      Cond(span intrinsic, duration, > 1000000000ns)
      SameEvent
        Cond(event intrinsic, name, = "exception")
        Cond(event, exception.type, =~ ".*Error")
Table logical
  Aggregate(keys = [t.#row], aggs = [trace = any(t.trace_id, t.root_service, t.root_span, t.start_ns, t.duration_ns), matched = count(), spans = first_n(3, s.#row, s.span_id, s.start_ns, s.duration_ns)])
    Join(inner, on s.#row in t.first_span..next)
      Join(semi, on e.#row in s.first_event..next)
        Filter(s.duration_ns > 1000000000)
          Scan(spans s)
        Filter(e.name = "exception" and e.attrs["exception.type"] =~ ".*Error")
          Scan(events e)
      Scan(traces t)
Physical, first window, explain analyze (1137.4 ms, 347 requests, 599711797 bytes for the request)
  Fetch spans.duration_ns p0-16, events.name p0-233, events.attrs/key-major [exception.type/str r185], traces.first_span p0-14; planned with the dictionaries of events.name  [rows 10 -> 10, 2343523 B, 1 wave, 25906 us]
  HashAggregate(keys = [t.#row], aggs = [trace = any(t.trace_id, t.root_service, t.root_span, t.start_ns, t.duration_ns), matched = count(), spans = first_n(3, s.#row, s.span_id, s.start_ns, s.duration_ns)])  [rows 49 -> 10, 3011048 B, 1 wave, 24075 us]
    Gather(traces.trace_id, traces.root_service, traces.root_span, traces.start_ns, traces.duration_ns, spans.span_id, spans.start_ns, spans.duration_ns)  [rows 49 -> 49, 0 B, 0 waves, 16535 us]
      MergeJoin(inner)  [rows 60031 -> 49, 0 B, 0 waves, 16535 us]
        MergeSemi  [rows 4001 -> 49, 0 B, 0 waves, 16145 us]
          ColScan(spans.duration_ns, p0-16, IntRange(1000000001..))  [rows 0 -> 49, 0 B, 0 waves, 734 us, tested at the 3952 keys of the other side]
          Carried(events.span)  [rows 3952 -> 3952, 0 B, 0 waves, 15274 us]
            MergeIntersect  [rows 7904 -> 3952, 0 B, 0 waves, 15273 us]
              ColScan(events.name, p0-233, DictIds(= "exception"))  [rows 0 -> 3952, 0 B, 0 waves, 14653 us, dictionary ids 82]
              RunScan(events.attrs, exception.type/str r185, Regex(".*Error"), carry events.span)  [rows 0 -> 3952, 0 B, 0 waves, 582 us]
        RangeExpand(traces.first_span..next)  [rows 59982 -> 59982, 0 B, 0 waves, 324 us]
          All(traces t)  [rows 0 -> 59982, 0 B, 0 waves, 3 us]
```

Same event is one `MergeIntersect` over event rows: both conditions hold on one event. The
attribute run carries `events.span`, so the span side needs no `spans.first_event` read. The
`duration` scan is tested only at the spans the event side produced.

## E3. OR across levels

`{ resource.service.name = "grafana" || span.http.status_code >= 500 }`, no limit.

```bash
rustquerier explain --analyze --format cg --block <cg block dir> --query '{ resource.service.name = "grafana" || span.http.status_code >= 500 }'
```

```text
TraceQL logical
  Search(limit = 0, spans_per_spanset = 0)
    Or
      Cond(resource, service.name, = "grafana")
      Cond(span, http.status_code, >= 500)
Table logical
  Aggregate(keys = [t.#row], aggs = [trace = any(t.trace_id, t.root_service, t.root_span, t.start_ns, t.duration_ns), matched = count(), spans = first_n(3, s.#row, s.span_id, s.start_ns, s.duration_ns)])
    Join(inner, on s.#row in t.first_span..next)
      Union
        Join(semi, on s.#row in r.first_span..next)
          Scan(spans s)
          Filter(r.service_name = "grafana")
            Scan(resources r)
        Filter(s.attrs["http.status_code"] >= 500)
          Scan(spans s)
      Scan(traces t)
Physical, first window, explain analyze (1839.1 ms, 219 requests, 396278168 bytes for the request)
  Fetch resources.first_span p0-10, resources.service_name p0-10, spans.attrs/key-major [http.status_code/int r625], traces.first_span p0-14; planned with the dictionaries of resources.service_name  [rows 30158 -> 30158, 59381 B, 1 wave, 12550 us]
  HashAggregate(keys = [t.#row], aggs = [trace = any(t.trace_id, t.root_service, t.root_span, t.start_ns, t.duration_ns), matched = count(), spans = first_n(3, s.#row, s.span_id, s.start_ns, s.duration_ns)])  [rows 117882 -> 30158, 10240131 B, 1 wave, 12070 us]
    Gather(traces.trace_id, traces.root_service, traces.root_span, traces.start_ns, traces.duration_ns, spans.span_id, spans.start_ns, spans.duration_ns)  [rows 117882 -> 117882, 0 B, 0 waves, 2844 us]
      MergeJoin(inner)  [rows 177864 -> 117882, 0 B, 0 waves, 2843 us]
        MergeUnion  [rows 117909 -> 117882, 0 B, 0 waves, 2218 us]
          MergeSemi  [rows 556192 -> 117839, 0 B, 0 waves, 1725 us]
            All(spans s)  [rows 0 -> 526042, 0 B, 0 waves, 125 us]
            RangeExpand(resources.first_span..next)  [rows 30150 -> 30150, 0 B, 0 waves, 675 us]
              ColScan(resources.service_name, p0-10, DictIds(= "grafana"))  [rows 0 -> 30150, 0 B, 0 waves, 401 us, dictionary ids 4]
          RunScan(spans.attrs, http.status_code/int r625, IntRange(500..))  [rows 0 -> 70, 0 B, 0 waves, 288 us]
        RangeExpand(traces.first_span..next)  [rows 59982 -> 59982, 0 B, 0 waves, 260 us]
          All(traces t)  [rows 0 -> 59982, 0 B, 0 waves, 2 us]
```

A `Union` of two span relations. The resource side expands each matching resource to its
span range; the semi join with every span of the window keeps exactly those spans.

## E4. Selective trace id

`{ trace:id = "2b9a22a6a023d3d21d61fbf7465b4511" && span.http.method = "GET" }`, no limit.

```bash
rustquerier explain --analyze --format cg --block <cg block dir> --query '{ trace:id = "2b9a22a6a023d3d21d61fbf7465b4511" && span.http.method = "GET" }'
```

```text
TraceQL logical
  Search(limit = 0, spans_per_spanset = 0)
    And
      Cond(trace, id, = "2b9a22a6a023d3d21d61fbf7465b4511")
      Cond(span, http.method, = "GET")
Table logical
  Aggregate(keys = [t.#row], aggs = [trace = any(t.trace_id, t.root_service, t.root_span, t.start_ns, t.duration_ns), matched = count(), spans = first_n(3, s.#row, s.span_id, s.start_ns, s.duration_ns)])
    Join(inner, on s.#row in t.first_span..next)
      Join(semi, on s.#row in t.first_span..next)
        Filter(s.attrs["http.method"] = "GET")
          Scan(spans s)
        Filter(t.trace_id = 0x2b9a22a6a023d3d21d61fbf7465b4511)
          Scan(traces t)
      Scan(traces t)
Physical, first window, explain analyze (9.2 ms, 6 requests, 6564153 bytes for the request)
  Fetch (nothing)  [rows 0 -> 0, 0 B, 0 waves, 111 us]
  HashAggregate(keys = [t.#row], aggs = [trace = any(t.trace_id, t.root_service, t.root_span, t.start_ns, t.duration_ns), matched = count(), spans = first_n(3, s.#row, s.span_id, s.start_ns, s.duration_ns)])  [rows 0 -> 0, 0 B, 0 waves, 109 us]
    Gather(traces.trace_id, traces.root_service, traces.root_span, traces.start_ns, traces.duration_ns, spans.span_id, spans.start_ns, spans.duration_ns)  [rows 0 -> 0, 0 B, 0 waves, 3 us]
      MergeJoin(inner)  [rows 0 -> 0, 0 B, 0 waves, 3 us]
        Empty(spans s)  [rows 0 -> 0, 0 B, 0 waves, 0 us]
        Empty(traces t)  [rows 0 -> 0, 0 B, 0 waves, 0 us]
```

The first window's `trace_id` zones exclude the id, so the planner proves both sides `Empty`
from the footer and fetches nothing. Only the window whose zones admit the id reads pages. A
`Restrict` node that limits the `http.method` runs to the matched trace's span range is not built
yet.

## E5. Two spansets

`{ span.http.method = "GET" } && { event.zone = "zone-a" }`, no limit.

```bash
rustquerier explain --analyze --format cg --block <cg block dir> --query '{ span.http.method = "GET" } && { event.zone = "zone-a" }'
```

```text
TraceQL logical
  Search(limit = 0, spans_per_spanset = 0)
    And
      Cond(span, http.method, = "GET")
      SameEvent
        Cond(event, zone, = "zone-a")
Table logical
  Aggregate(keys = [t.#row], aggs = [trace = any(t.trace_id, t.root_service, t.root_span, t.start_ns, t.duration_ns), matched = count(), spans = first_n(3, s.#row, s.span_id, s.start_ns, s.duration_ns)])
    Join(inner, on s.#row in t.first_span..next)
      Join(semi, on e.#row in s.first_event..next)
        Filter(s.attrs["http.method"] = "GET")
          Scan(spans s)
        Filter(e.attrs["zone"] = "zone-a")
          Scan(events e)
      Scan(traces t)
Physical, first window, explain analyze (79.0 ms, 37 requests, 33398639 bytes for the request)
  Fetch traces.first_span p0-14, spans.attrs/key-major [http.method/str r380], events.attrs/key-major [zone/str r688]  [rows 0 -> 0, 97673 B, 1 wave, 2743 us]
  HashAggregate(keys = [t.#row], aggs = [trace = any(t.trace_id, t.root_service, t.root_span, t.start_ns, t.duration_ns), matched = count(), spans = first_n(3, s.#row, s.span_id, s.start_ns, s.duration_ns)])  [rows 0 -> 0, 0 B, 0 waves, 1435 us]
    Gather(traces.trace_id, traces.root_service, traces.root_span, traces.start_ns, traces.duration_ns, spans.span_id, spans.start_ns, spans.duration_ns)  [rows 0 -> 0, 0 B, 0 waves, 1322 us]
      MergeJoin(inner)  [rows 59982 -> 0, 0 B, 0 waves, 1322 us]
        RangeLocate(traces.first_span..next)  [rows 0 -> 0, 0 B, 0 waves, 1212 us]
          MergeSemi  [rows 10747 -> 0, 0 B, 0 waves, 1001 us]
            RunScan(spans.attrs, http.method/str r380, DictIds(= "GET"))  [rows 0 -> 4534, 0 B, 0 waves, 239 us]
            Carried(events.span)  [rows 6213 -> 6213, 0 B, 0 waves, 631 us]
              RunScan(events.attrs, zone/str r688, DictIds(= "zone-a"), carry events.span)  [rows 0 -> 6213, 0 B, 0 waves, 631 us]
        All(traces t)  [rows 0 -> 59982, 0 B, 0 waves, 7 us]
```

Not the planned `TraceJoin` yet: the parser still drops spanset boundaries, so this runs as
`{ span.http.method = "GET" && event.zone = "zone-a" }` (both on one span). The two-spanset plan
(traces semi-joined with each side, `Intersect`, each side semi-joined back) is later work.

## E6. Metrics, `by()` a resource attribute

`{ span.http.status_code >= 500 } | rate() by (resource.cluster)`, range 08:00:00Z..08:20:00Z, step 60s.

```bash
rustquerier explain --analyze --format cg --block <cg block dir> --query '{ span.http.status_code >= 500 } | rate() by (resource.cluster)' --start 2026-02-25T08:00:00Z --end 2026-02-25T08:20:00Z --step 60s
```

```text
TraceQL logical
  Metric(rate, by = (resource, cluster), grid = (1772006400000000000, 1772007600000000000, step 60000000000))
    LevelFilter(span, start_time > 1772006400000000000 and start_time <= 1772007600000000000)
      Cond(span, http.status_code, >= 500)
Table logical, after rewrites (p1_into_scan)
  Aggregate(keys = [cluster, bucket], aggs = [count = count()])
    Project(cluster = r.attrs["cluster"].first(str), bucket = (s.rounded_60 - 29533440) / 1)
      Join(left, on s.#row in r.first_span..next)
        Filter(s.attrs["http.status_code"] >= 500 and s.rounded_60 >= 29533440 and s.rounded_60 < 29533460)
          Scan(spans s)
        Filter(r.attrs["cluster"] is not null)
          Scan(resources r)
Physical, first window, explain analyze (94.1 ms, 24 requests, 10690724 bytes for the request)
  Fetch resources.attrs/key-major [cluster/* r49], spans.rounded_60 p0-8, spans.attrs/key-major [http.status_code/int r625]  [rows 7 -> 7, 767043 B, 1 wave, 7440 us]
  HashAggregate(keys = [cluster, bucket], aggs = [count = count()])  [rows 42 -> 7, 0 B, 0 waves, 5902 us]
    Project(cluster = r.attrs["cluster"].first(str), bucket = (s.rounded_60 - 29533440) / 1)  [rows 42 -> 42, 0 B, 0 waves, 5724 us]
      Gather(resources.attrs["cluster"]/runs+row-major, spans.rounded_60)  [rows 42 -> 42, 0 B, 0 waves, 5722 us]
        MergeJoin(left)  [rows 72619 -> 42, 0 B, 0 waves, 5263 us]
          MergeIntersect  [rows 112 -> 42, 0 B, 0 waves, 1277 us]
            RunScan(spans.attrs, http.status_code/int r625, IntRange(500..))  [rows 0 -> 70, 0 B, 0 waves, 324 us]
            ColScan(spans.rounded_60, p0-8, IntRange(29533440..) && IntRange(..29533460))  [rows 0 -> 42, 0 B, 0 waves, 948 us, tested at the 70 rows of a smaller input]
          CarriedRange(resources.first_span..+resources.span_count)  [rows 72577 -> 72577, 0 B, 0 waves, 3917 us]
            RunScan(resources.attrs, cluster/* r49, all, carry resources.first_span, carry resources.span_count)  [rows 0 -> 72577, 0 B, 0 waves, 3906 us]
```

The request's `(start, end]` filter is pushed into the span scan (P1) and applied on the
60-second rounded start column, which also gives the bucket. The resource attribute run carries
each resource's span range (`CarriedRange`), so no `resources.first_span` read.

## E7. Metrics, `by()` an event attribute (first hit)

`{ } | count_over_time() by (event.zone)`, range 08:00:00Z..08:20:00Z, step 5m.

```bash
rustquerier explain --analyze --format cg --block <cg block dir> --query '{ } | count_over_time() by (event.zone)' --start 2026-02-25T08:00:00Z --end 2026-02-25T08:20:00Z --step 5m
```

```text
TraceQL logical
  Metric(count_over_time, by = (event, zone), grid = (1772006400000000000, 1772007600000000000, step 300000000000))
    LevelFilter(span, start_time > 1772006400000000000 and start_time <= 1772007600000000000)
      (no filter: every span)
Table logical
  Aggregate(keys = [zone, bucket], aggs = [count = count()])
    Project(zone = z.zone, bucket = (s.rounded_300 - 5906688) / 1)
      Join(left, on s.#row = z.span)
        Filter(s.rounded_300 >= 5906688 and s.rounded_300 < 5906692)
          Scan(spans s)
        z = Aggregate(keys = [span = s2.#row], aggs = [zone = first(e.attrs["zone"].first(any))])
              Join(inner, on e.#row in s2.first_event..next)
                Filter(e.attrs["zone"] is not null)
                  Scan(events e)
                Scan(spans s2)
Physical, first window, explain analyze (158.5 ms, 11 requests, 3416309 bytes for the request)
  Fetch spans.rounded_300 p0-8, events.attrs/key-major [zone/* r688]  [rows 12 -> 12, 119813 B, 1 wave, 5974 us]
  HashAggregate(keys = [zone, bucket], aggs = [count = count()])  [rows 266839 -> 12, 0 B, 0 waves, 5028 us]
    Project(zone = z.zone, bucket = (s.rounded_300 - 5906688) / 1)  [rows 266839 -> 266839, 0 B, 0 waves, 4484 us]
      Gather(spans.rounded_300)  [rows 266839 -> 266839, 0 B, 0 waves, 4483 us]
        HashJoin(left, on s.#row = z.span)  [rows 267686 -> 266839, 0 B, 0 waves, 4482 us]
          ColScan(spans.rounded_300, p0-8, IntRange(5906688..) && IntRange(..5906692))  [rows 0 -> 266839, 0 B, 0 waves, 1405 us]
          z = HashAggregate(keys = [span = s2.#row], aggs = [zone = first(e.attrs["zone"].first(any))])  [rows 9653 -> 847, 0 B, 0 waves, 2162 us]
                Gather(events.attrs["zone"]/runs+row-major)  [rows 9653 -> 9653, 0 B, 0 waves, 1681 us]
                  MergeJoin(inner)  [rows 535695 -> 9653, 0 B, 0 waves, 1640 us]
                    Carried(events.span)  [rows 9653 -> 9653, 0 B, 0 waves, 560 us]
                      RunScan(events.attrs, zone/* r688, all, carry events.span)  [rows 0 -> 9653, 0 B, 0 waves, 560 us]
                    All(spans s2)  [rows 0 -> 526042, 0 B, 0 waves, 107 us]
```

`first` is the first-hit rule for `by(event.x)` (`traceql/src/contract.rs` `GroupBy`): a span
takes the value of its first event, in stored order, that has the key; a span with none lands in
the null series (the left join).
