package cgtrace

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"

	"github.com/grafana/tempo/v3/tempodb/backend"
	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgwrite"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

// Options configures a tracing CG Writer. Zero values use cgwrite defaults.
type Options struct {
	Dedicated                backend.DedicatedColumns
	KmBytes                  int
	PartBytes                int
	ChunkBytes               int
	PageBytes, AttrPageBytes int
	Zstd                     zstd.EncoderLevel
}

// Result describes a written tracing CG file.
type Result struct {
	Size      uint64
	FooterLen uint32
	Anchors   int
	Traces    uint32
	Rows      [7]uint32
}

// Writer writes one Tempo tracing CG file on top of generic cgwrite.Writer.
type Writer struct {
	fw cgwrite.Writer

	rows    [7]uint32
	anchors int
	cut     bool

	resDed   []DedSlot
	spanDed  []DedSlot
	eventDed []DedSlot

	byLeft map[int32][]byte
	lastID []byte
	closed bool
}

var errClosed = errors.New("cgtrace: writer is closed")

func valueOr(v, d int) int {
	if v > 0 {
		return v
	}
	return d
}

// NewWriter starts a tracing CG file on w.
func NewWriter(w io.Writer, opts Options) (*Writer, error) {
	pageBytes := valueOr(opts.PageBytes, cgwrite.PageBytes)
	attrPageBytes := valueOr(opts.AttrPageBytes, cgwrite.AttrPageBytes)
	chunkBytes := valueOr(opts.ChunkBytes, cgwrite.ChunkBytes)
	kmBytes := valueOr(opts.KmBytes, cgwrite.KmBytes)

	schema := TracingSchema(pageBytes, attrPageBytes, chunkBytes, kmBytes)
	fw, err := cgwrite.New(w, schema, cgwrite.Options{
		PageBytes:     pageBytes,
		AttrPageBytes: attrPageBytes,
		ChunkBytes:    chunkBytes,
		KmBytes:       kmBytes,
		PartBytes:     opts.PartBytes,
		ZstdLevel:     opts.Zstd,
	})
	if err != nil {
		return nil, err
	}
	return &Writer{
		fw:       fw,
		resDed:   DedicatedSlots(opts.Dedicated, backend.DedicatedColumnScopeResource),
		spanDed:  DedicatedSlots(opts.Dedicated, backend.DedicatedColumnScopeSpan),
		eventDed: DedicatedSlots(opts.Dedicated, backend.DedicatedColumnScopeEvent),
		byLeft:   make(map[int32][]byte, 64),
	}, nil
}

// CutAnchor makes the next trace start a new anchor page.
func (w *Writer) CutAnchor() { w.cut = true }

// Anchors returns the number of anchors written so far.
func (w *Writer) Anchors() int { return w.anchors }

// BufferedBytes estimates the writer's currently buffered in-memory bytes.
func (w *Writer) BufferedBytes() int { return w.fw.MemBytes() }

// Add appends one trace. Traces must arrive in non-decreasing trace-ID order.
func (w *Writer) Add(tr *vparquet5.Trace) error {
	if w.closed {
		return errClosed
	}
	if w.rows[TTraces] > 0 && bytes.Compare(tr.TraceID, w.lastID) < 0 {
		return fmt.Errorf("cgtrace: trace %x after %x: traces must be in trace-ID order", tr.TraceID, w.lastID)
	}
	w.lastID = append(w.lastID[:0], tr.TraceID...)

	if w.cut && w.rows[TTraces] > 0 {
		if err := w.fw.CutPage(TTraces); err != nil {
			return err
		}
		w.anchors++
	} else if w.rows[TTraces] == 0 {
		w.anchors++
	}
	w.cut = false

	w.fw.AppendBytes(TTraces, TrTraceID, tr.TraceID)
	w.fw.AppendI64(TTraces, TrStart, int64(tr.StartTimeUnixNano))
	w.fw.AppendI64(TTraces, TrEnd, int64(tr.EndTimeUnixNano))
	w.fw.AppendI64(TTraces, TrDuration, int64(tr.DurationNano))
	w.fw.AppendBytes(TTraces, TrRootService, []byte(tr.RootServiceName))
	w.fw.AppendBytes(TTraces, TrRootSpan, []byte(tr.RootSpanName))
	w.fw.AppendI32(TTraces, TrFirstStat, int32(w.rows[TServiceStats]))
	w.fw.AppendI32(TTraces, TrFirstResource, int32(w.rows[TResources]))
	w.fw.AppendI32(TTraces, TrFirstSpan, int32(w.rows[TSpans]))
	w.fw.AppendI32(TTraces, TrFirstScope, int32(w.rows[TScopes]))
	w.fw.AppendI32(TTraces, TrFirstEvent, int32(w.rows[TEvents]))
	w.fw.AppendI32(TTraces, TrFirstLink, int32(w.rows[TLinks]))
	if err := w.fw.EndRow(TTraces); err != nil {
		return err
	}
	w.rows[TTraces]++

	for i := range tr.ServiceStats {
		s := &tr.ServiceStats[i]
		w.fw.AppendBytes(TServiceStats, SsServiceName, []byte(s.ServiceName))
		w.fw.AppendI32(TServiceStats, SsSpanCount, int32(s.SpanCount))
		w.fw.AppendI32(TServiceStats, SsErrorCount, int32(s.ErrorCount))
		if err := w.fw.EndRow(TServiceStats); err != nil {
			return err
		}
		w.rows[TServiceStats]++
	}

	if len(w.byLeft) > 1024 {
		w.byLeft = make(map[int32][]byte)
	} else {
		clear(w.byLeft)
	}
	for ri := range tr.ResourceSpans {
		for si := range tr.ResourceSpans[ri].ScopeSpans {
			sps := tr.ResourceSpans[ri].ScopeSpans[si].Spans
			for k := range sps {
				if _, ok := w.byLeft[sps[k].NestedSetLeft]; !ok {
					w.byLeft[sps[k].NestedSetLeft] = sps[k].SpanID
				}
			}
		}
	}

	for ri := range tr.ResourceSpans {
		rs := &tr.ResourceSpans[ri]
		nsp := 0
		for si := range rs.ScopeSpans {
			nsp += len(rs.ScopeSpans[si].Spans)
		}
		row, span0 := w.rows[TResources], int32(w.rows[TSpans])
		w.fw.AppendBytes(TResources, ResServiceName, []byte(rs.Resource.ServiceName))
		w.fw.AppendI32(TResources, ResDropped, rs.Resource.DroppedAttributesCount)
		w.fw.AppendI32(TResources, ResFirstScope, int32(w.rows[TScopes]))
		w.fw.AppendI32(TResources, ResFirstSpan, span0)
		if err := w.fw.EndRow(TResources); err != nil {
			return err
		}
		w.rows[TResources]++
		if err := w.attrs(LResource, row, [2]int32{span0, int32(nsp)}, rs.Resource.Attrs, &rs.Resource.DedicatedAttributes, w.resDed); err != nil {
			return err
		}
		for si := range rs.ScopeSpans {
			ss := &rs.ScopeSpans[si]
			srow, sspan0 := w.rows[TScopes], int32(w.rows[TSpans])
			w.fw.AppendBytes(TScopes, ScName, []byte(ss.Scope.Name))
			w.fw.AppendBytes(TScopes, ScVersion, []byte(ss.Scope.Version))
			w.fw.AppendI32(TScopes, ScDropped, ss.Scope.DroppedAttributesCount)
			w.fw.AppendI32(TScopes, ScFirstSpan, sspan0)
			if err := w.fw.EndRow(TScopes); err != nil {
				return err
			}
			w.rows[TScopes]++
			if err := w.attrs(LScope, srow, [2]int32{sspan0, int32(len(ss.Spans))}, ss.Scope.Attrs, nil, nil); err != nil {
				return err
			}
			for k := range ss.Spans {
				if err := w.span(&ss.Spans[k]); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (w *Writer) span(s *vparquet5.Span) error {
	row := w.rows[TSpans]
	w.fw.AppendBytes(TSpans, SpSpanID, s.SpanID)
	var derived []byte
	if s.ParentID > 0 {
		derived = w.byLeft[s.ParentID]
	}
	if bytes.Equal(s.ParentSpanID, derived) {
		w.fw.AppendNull(TSpans, SpParentSpanID)
	} else {
		w.fw.AppendBytes(TSpans, SpParentSpanID, s.ParentSpanID)
	}
	w.fw.AppendI32(TSpans, SpParentID, s.ParentID)
	w.fw.AppendI32(TSpans, SpNestedLeft, s.NestedSetLeft)
	w.fw.AppendI32(TSpans, SpNestedRight, s.NestedSetRight)
	w.fw.AppendI32(TSpans, SpChildCount, s.ChildCount)
	w.fw.AppendBytes(TSpans, SpName, []byte(s.Name))
	w.fw.AppendI64(TSpans, SpKind, int64(s.Kind))
	w.fw.AppendBytes(TSpans, SpTraceState, []byte(s.TraceState))
	w.fw.AppendI64(TSpans, SpStart, int64(s.StartTimeUnixNano))
	w.fw.AppendI64(TSpans, SpDuration, int64(s.DurationNano))
	w.fw.AppendI64(TSpans, SpStatusCode, int64(s.StatusCode))
	w.fw.AppendBytes(TSpans, SpStatusMessage, []byte(s.StatusMessage))
	w.fw.AppendI32(TSpans, SpDroppedAttrs, s.DroppedAttributesCount)
	w.fw.AppendI32(TSpans, SpDroppedEvents, s.DroppedEventsCount)
	w.fw.AppendI32(TSpans, SpDroppedLinks, s.DroppedLinksCount)
	w.fw.AppendI32(TSpans, SpRounded15, int32(s.StartTimeRounded15))
	w.fw.AppendI32(TSpans, SpRounded60, int32(s.StartTimeRounded60))
	w.fw.AppendI32(TSpans, SpRounded300, int32(s.StartTimeRounded300))
	w.fw.AppendI32(TSpans, SpRounded3600, int32(s.StartTimeRounded3600))
	w.fw.AppendI32(TSpans, SpFirstEvent, int32(w.rows[TEvents]))
	w.fw.AppendI32(TSpans, SpFirstLink, int32(w.rows[TLinks]))
	if err := w.fw.EndRow(TSpans); err != nil {
		return err
	}
	w.rows[TSpans]++
	if err := w.attrs(LSpan, row, [2]int32{}, s.Attrs, &s.DedicatedAttributes, w.spanDed); err != nil {
		return err
	}
	for i := range s.Events {
		e := &s.Events[i]
		erow := w.rows[TEvents]
		w.fw.AppendI64(TEvents, EvTime, int64(e.TimeSinceStartNano))
		w.fw.AppendBytes(TEvents, EvName, []byte(e.Name))
		w.fw.AppendI32(TEvents, EvDropped, e.DroppedAttributesCount)
		if err := w.fw.EndRow(TEvents); err != nil {
			return err
		}
		w.rows[TEvents]++
		if err := w.attrs(LEvent, erow, [2]int32{int32(row)}, e.Attrs, &e.DedicatedAttributes, w.eventDed); err != nil {
			return err
		}
	}
	for i := range s.Links {
		l := &s.Links[i]
		lrow := w.rows[TLinks]
		w.fw.AppendBytes(TLinks, LnTraceID, l.TraceID)
		w.fw.AppendBytes(TLinks, LnSpanID, l.SpanID)
		w.fw.AppendBytes(TLinks, LnTraceState, []byte(l.TraceState))
		w.fw.AppendI32(TLinks, LnDropped, l.DroppedAttributesCount)
		if err := w.fw.EndRow(TLinks); err != nil {
			return err
		}
		w.rows[TLinks]++
		if err := w.attrs(LLink, lrow, [2]int32{int32(row)}, l.Attrs, nil, nil); err != nil {
			return err
		}
	}
	return nil
}

func toSemiValue(a *vparquet5.Attribute) cgwrite.SemiValue {
	switch {
	case a.ValueUnsupported != nil:
		return cgwrite.SemiUnsupported([]byte(*a.ValueUnsupported))
	case a.IsArray:
		switch {
		case len(a.Value) > 0:
			bs := make([][]byte, len(a.Value))
			for i, s := range a.Value {
				bs[i] = []byte(s)
			}
			return cgwrite.SemiStrArray(bs)
		case len(a.ValueInt) > 0:
			return cgwrite.SemiIntArray(a.ValueInt)
		case len(a.ValueDouble) > 0:
			return cgwrite.SemiDoubleArray(a.ValueDouble)
		case len(a.ValueBool) > 0:
			return cgwrite.SemiBoolArray(a.ValueBool)
		default:
			return cgwrite.SemiNone(cg.VTEmptyArr)
		}
	case len(a.Value) > 0:
		return cgwrite.SemiStr([]byte(a.Value[0]))
	case len(a.ValueInt) > 0:
		return cgwrite.SemiInt(a.ValueInt[0])
	case len(a.ValueDouble) > 0:
		return cgwrite.SemiDouble(a.ValueDouble[0])
	case len(a.ValueBool) > 0:
		return cgwrite.SemiBool(a.ValueBool[0])
	default:
		return cgwrite.SemiNone(cg.VTEmpty)
	}
}

func (w *Writer) attrs(l int, row uint32, carry [2]int32, gen []vparquet5.Attribute, ded *vparquet5.DedicatedAttributes, slots []DedSlot) error {
	for i := range gen {
		if err := w.fw.AddSemi(l, row, carry, gen[i].Key, toSemiValue(&gen[i])); err != nil {
			return err
		}
	}
	for _, s := range slots {
		var val cgwrite.SemiValue
		if s.IsInt {
			vals := *DedInt(ded, s.Slot)
			switch len(vals) {
			case 0:
				continue
			case 1:
				val = cgwrite.SemiInt(vals[0])
			default:
				val = cgwrite.SemiIntArray(vals)
			}
		} else {
			vals := *DedStr(ded, s.Slot)
			switch len(vals) {
			case 0:
				continue
			case 1:
				val = cgwrite.SemiStr([]byte(vals[0]))
			default:
				bs := make([][]byte, len(vals))
				for i, x := range vals {
					bs[i] = []byte(x)
				}
				val = cgwrite.SemiStrArray(bs)
			}
		}
		if err := w.fw.AddSemi(l, row, carry, s.Name, val); err != nil {
			return err
		}
	}
	return nil
}

// Close flushes all pending buffers and writes the footer and trailer.
func (w *Writer) Close() (Result, error) {
	if w.closed {
		return Result{}, errClosed
	}
	w.closed = true
	res, err := w.fw.Close()
	if err != nil {
		return Result{}, err
	}
	return Result{
		Size:      res.Size,
		FooterLen: res.FooterLen,
		Anchors:   w.anchors,
		Traces:    w.rows[TTraces],
		Rows:      w.rows,
	}, nil
}
