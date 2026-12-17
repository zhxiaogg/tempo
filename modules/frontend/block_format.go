package frontend

import (
	"fmt"
	"net/http"

	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding"
)

// urlParamBlockFormat picks the block format of requests without TraceQL hints (trace by ID,
// tag names and values).
const urlParamBlockFormat = "blockFormat"

// resolveBlockFormat returns the block version a request reads: the block_format hint, else
// the blockFormat URL parameter, else def. "" means every version. hints and r may be nil.
func resolveBlockFormat(hints *traceql.Hints, r *http.Request, def string) (string, error) {
	v := def
	if h := blockFormatHint(hints); h != nil {
		// a hint must name a format: an empty or non-string one would read every version
		if h.Value.Type != traceql.TypeString || h.Value.EncodeToString(false) == "" {
			return "", fmt.Errorf("invalid %s hint %s: want a block version string", traceql.HintBlockFormat, h.Value.EncodeToString(true))
		}
		v = h.Value.EncodeToString(false)
	} else if r != nil {
		if p := r.URL.Query().Get(urlParamBlockFormat); p != "" {
			v = p
		}
	}
	if err := validateBlockFormat(v); err != nil {
		return "", err
	}
	return v, nil
}

// validateBlockFormat accepts "" and any known block version.
func validateBlockFormat(v string) error {
	if v == "" {
		return nil
	}
	if _, err := encoding.FromVersion(v); err != nil {
		return fmt.Errorf("invalid block format %q: %w", v, err)
	}
	return nil
}

// matchesBlockFormat reports whether m can serve requests for version, either as
// its primary format or via a co-located secondary format (Options["secondary_version"]).
func matchesBlockFormat(m *backend.BlockMeta, version string) bool {
	return m.Version == version || m.Options[backend.OptionSecondaryVersion] == version
}

// withBlockFormat keeps the blocks next keeps that can serve the given version ("" = any).
func withBlockFormat(version string, next func(*backend.BlockMeta) bool) func(*backend.BlockMeta) bool {
	if version == "" {
		return next
	}
	return func(m *backend.BlockMeta) bool { return matchesBlockFormat(m, version) && next(m) }
}

// blockMetasForFormat adapts blocks selected for version. When a block serves version
// via a co-located secondary format (m.Version != version), it returns a shallow copy
// with Version set to version and FooterSize zeroed (keeping Size_ for sharding) so
// the querier/tempodb loads meta.<version>.json from the block directory.
func blockMetasForFormat(blocks []*backend.BlockMeta, version string) []*backend.BlockMeta {
	if version == "" || len(blocks) == 0 {
		return blocks
	}
	var out []*backend.BlockMeta
	for i, m := range blocks {
		if m.Version == version {
			if out != nil {
				out[i] = m
			}
			continue
		}
		if out == nil {
			out = make([]*backend.BlockMeta, len(blocks))
			copy(out[:i], blocks[:i])
		}
		cp := *m
		cp.Version = version
		cp.FooterSize = 0
		out[i] = &cp
	}
	if out == nil {
		return blocks
	}
	return out
}

// blockFormatHint returns the block_format hint, of any type, or nil.
func blockFormatHint(hints *traceql.Hints) *traceql.Hint {
	if hints == nil {
		return nil
	}
	for _, h := range hints.Hints {
		if h.Name == traceql.HintBlockFormat {
			return h
		}
	}
	return nil
}
