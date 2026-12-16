package cgtrace

import (
	"context"
	"fmt"
	"sort"

	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
)

type pageSpan struct{ first, rows, lo, hi uint32 }

// TraceAnchors builds window anchors across the 7 structured tracing tables from the footer
// zone minimums of traces.tmeta / traces.tcuts.
func TraceAnchors(f *cg.Footer) ([][7]uint32, error) {
	childCols := []int{
		TrFirstStat,
		TrFirstResource,
		TrFirstScope,
		TrFirstSpan,
		TrFirstEvent,
		TrFirstLink,
	}
	cut, err := zoneMins(f, TTraces, TrFirstSpan)
	if err != nil {
		return nil, err
	}
	out := make([][7]uint32, len(cut))
	for i, p := range cut {
		out[i][TTraces] = p[0]
	}
	tables := []int{TServiceStats, TResources, TScopes, TSpans, TEvents, TLinks}
	for idx, t := range tables {
		fc := childCols[idx]
		zs := cut
		if fc != TrFirstSpan {
			if zs, err = zoneMins(f, TTraces, fc); err != nil {
				return nil, err
			}
		}
		if len(zs) != len(cut) {
			return nil, fmt.Errorf("cgtrace: traces.%s: %d pages, cut has %d", f.Cols(TTraces)[fc].Name, len(zs), len(cut))
		}
		for i, z := range zs {
			if z[0] != cut[i][0] {
				return nil, fmt.Errorf("cgtrace: traces.%s: pages do not align with cut", f.Cols(TTraces)[fc].Name)
			}
			out[i][t] = z[1]
		}
	}
	return out, nil
}

func zoneMins(f *cg.Footer, t, c int) ([][2]uint32, error) {
	gi, k, ok := f.ColumnGroup(t, c)
	if !ok {
		return nil, fmt.Errorf("cgtrace: %s.%s is in no group", f.TableName(t), f.Cols(t)[c].Name)
	}
	g, err := f.DecodeGroup(t, gi)
	if err != nil {
		return nil, err
	}
	out := make([][2]uint32, len(g.Pages))
	for i := range g.Pages {
		p := &g.Pages[i]
		z := p.Bufs[k].Zone
		if z.Kind != cg.ZoneInt || z.Min < 0 || z.Min > 1<<32-1 {
			return nil, fmt.Errorf("cgtrace: %s.%s: page at row %d has no row zone", f.TableName(t), f.Cols(t)[c].Name, p.First)
		}
		out[i] = [2]uint32{p.First, uint32(z.Min)}
	}
	return out, nil
}

// SemiZones caches the page-zone hulls of the row-major attribute entry and element tables.
type SemiZones struct {
	spans [NumLevels][2][]pageSpan
}

// LoadSemiZones decodes the page zones of all 5 row-major attribute entry/element tables.
func LoadSemiZones(f *cg.Footer) (*SemiZones, error) {
	sz := &SemiZones{}
	load := func(t, col int) ([]pageSpan, error) {
		gi, k, ok := f.ColumnGroup(t, col)
		if !ok {
			return nil, nil
		}
		g, err := f.DecodeGroup(t, gi)
		if err != nil {
			return nil, err
		}
		ps := make([]pageSpan, len(g.Pages))
		for i := range g.Pages {
			p := &g.Pages[i]
			z := p.Bufs[k].Zone
			if z.Kind != cg.ZoneInt {
				return nil, fmt.Errorf("cgtrace: %s: no row zone", f.TableName(t))
			}
			ps[i] = pageSpan{p.First, p.Rows, uint32(z.Min), uint32(z.Max)}
		}
		return ps, nil
	}
	for l := 0; l < NumLevels && l < len(f.Semi); l++ {
		var err error
		if sz.spans[l][0], err = load(f.Semi[l].EntriesTable, cg.AtRow); err != nil {
			return nil, err
		}
		if sz.spans[l][1], err = load(f.Semi[l].ElemsTable, cg.ElAttrRow); err != nil {
			return nil, err
		}
	}
	return sz, nil
}

// EntryRange returns the row-major entry row hull [lo, hi) covering table rows [rowLo, rowHi)
// for level l, and keep (rows before keep will not be needed by any row >= rowHi).
func (sz *SemiZones) EntryRange(l int, rowLo, rowHi uint32) (lo, hi, keep uint32) {
	return hull(sz.spans[l][0], rowLo, rowHi)
}

// ElemRange returns the row-major element row hull [lo, hi) covering entry rows [entryLo, entryHi)
// for level l, and keep.
func (sz *SemiZones) ElemRange(l int, entryLo, entryHi uint32) (lo, hi, keep uint32) {
	return hull(sz.spans[l][1], entryLo, entryHi)
}

func hull(ps []pageSpan, lo, hi uint32) (a, b, keep uint32) {
	i := sort.Search(len(ps), func(i int) bool { return ps[i].hi >= lo })
	j := sort.Search(len(ps), func(i int) bool { return ps[i].lo >= hi })
	if lo >= hi || i >= j {
		if i < len(ps) {
			return ps[i].first, ps[i].first, ps[i].first
		}
		if len(ps) > 0 {
			end := ps[len(ps)-1].first + ps[len(ps)-1].rows
			return end, end, end
		}
		return 0, 0, 0
	}
	a, b = ps[i].first, ps[j-1].first+ps[j-1].rows
	keep = b
	if ps[j-1].hi >= hi {
		keep = ps[j-1].first
	}
	return a, b, keep
}

// Anchor returns the starting row of table t at anchor index idx (or f.Rows[t] if idx >= len(anchors)).
func Anchor(f *cg.Footer, anchors [][7]uint32, idx, t int) uint32 {
	if idx >= len(anchors) {
		return f.Rows[t]
	}
	return anchors[idx][t]
}

// WindowRows returns the row interval [Lo, Hi) of every structured table for anchor window [a, b).
func WindowRows(f *cg.Footer, anchors [][7]uint32, a, b int) [7]cg.Interval {
	var out [7]cg.Interval
	if a >= len(anchors) {
		for t := 0; t < 7; t++ {
			out[t] = cg.Interval{Lo: f.Rows[t], Hi: f.Rows[t]}
		}
		return out
	}
	for t := 0; t < 7; t++ {
		hi := f.Rows[t]
		if b < len(anchors) {
			hi = anchors[b][t]
		}
		out[t] = cg.Interval{Lo: anchors[a][t], Hi: hi}
	}
	return out
}

// SortedBounds returns the contiguous row interval of table t whose sorted, zoned int column c
// holds a value in want. Reads at most 2 boundary pages in 1 wave.
func SortedBounds(ctx context.Context, q *cg.Request, t, c int, want cg.Interval) (cg.Interval, error) {
	col, err := q.Column(t, c)
	if err != nil || col.Group == nil {
		return cg.Interval{}, err
	}
	ps := col.Group.Pages
	k := col.K
	i := sort.Search(len(ps), func(i int) bool { return ps[i].Bufs[k].Zone.Max >= int64(want.Lo) })
	j := sort.Search(len(ps), func(i int) bool { return ps[i].Bufs[k].Zone.Min >= int64(want.Hi) })
	if want.Lo >= want.Hi || i >= j {
		r := q.Rows(t)
		if i < len(ps) {
			r = ps[i].First
		}
		return cg.Interval{Lo: r, Hi: r}, nil
	}
	var need []int
	if ps[i].Bufs[k].Zone.Min < int64(want.Lo) {
		need = append(need, i)
	}
	if ps[j-1].Bufs[k].Zone.Max >= int64(want.Hi) && (len(need) == 0 || need[0] != j-1) {
		need = append(need, j-1)
	}
	if err := q.Load(ctx, []cg.PageSel{{T: t, C: c, Pages: need}}, nil); err != nil {
		return cg.Interval{}, err
	}
	bound := func(pi int, v uint32) uint32 {
		vals := col.Values(pi)
		n := sort.Search(vals.N, func(x int) bool { return vals.Ints[x] >= int64(v) })
		return ps[pi].First + uint32(n)
	}
	out := cg.Interval{Lo: ps[i].First, Hi: ps[j-1].First + ps[j-1].Rows}
	if ps[i].Bufs[k].Zone.Min < int64(want.Lo) {
		out.Lo = bound(i, want.Lo)
	}
	if ps[j-1].Bufs[k].Zone.Max >= int64(want.Hi) {
		out.Hi = bound(j-1, want.Hi)
	}
	return out, nil
}
