package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/grafana/tempo/v3/pkg/cache"
)

// OptionSecondaryVersion is the BlockMeta.Options key recording the version of a
// secondary block format stored alongside the primary block in the same directory
// (e.g. "vCG1" -> data.vcg1 + meta.vcg1.json).
const OptionSecondaryVersion = "secondary_version"

// SecondaryMetaName returns the sidecar metadata object name for a secondary
// block format stored alongside a primary block in the same block directory,
// e.g. "meta.vcg1.json" for version "vCG1".
func SecondaryMetaName(version string) string {
	return fmt.Sprintf("meta.%s.json", strings.ToLower(version))
}

// SecondaryDataName returns the conventional data object name for a secondary
// block format, e.g. "data.vcg1" for version "vCG1".
func SecondaryDataName(version string) string {
	return fmt.Sprintf("data.%s", strings.ToLower(version))
}

// ReadSecondaryBlockMeta reads and decodes meta.<version>.json from a block directory,
// caching it under the footer cache role.
func ReadSecondaryBlockMeta(ctx context.Context, r Reader, blockID uuid.UUID, tenantID, version string) (*BlockMeta, error) {
	raw, err := r.Read(ctx, SecondaryMetaName(version), blockID, tenantID, &CacheInfo{Role: cache.RoleParquetFooter})
	if err != nil {
		return nil, err
	}
	out := &BlockMeta{}
	if err := json.Unmarshal(raw, out); err != nil {
		return nil, MetaDecodeError(err)
	}
	return out, nil
}

// NewSecondaryWriter wraps w so that writing a secondary block format into an
// existing primary block's directory:
//   - writes its BlockMeta to meta.<version>.json instead of overwriting meta.json,
//   - skips bloom-* shards (already written by the primary block for the same traces),
//   - skips WriteNoCompactFlag (managed by the primary block).
//
// All other writes (e.g. data.vcg1 via Append or StreamWriter) pass through unchanged.
func NewSecondaryWriter(w Writer, version string) Writer {
	return &secondaryWriter{
		Writer:   w,
		metaName: SecondaryMetaName(version),
	}
}

type secondaryWriter struct {
	Writer
	metaName string
}

func (s *secondaryWriter) WriteBlockMeta(ctx context.Context, meta *BlockMeta) error {
	bMeta, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return s.Writer.Write(ctx, s.metaName, uuid.UUID(meta.BlockID), meta.TenantID, bMeta, nil)
}

func (s *secondaryWriter) Write(ctx context.Context, name string, blockID uuid.UUID, tenantID string, buffer []byte, cacheInfo *CacheInfo) error {
	if strings.HasPrefix(name, "bloom-") {
		return nil
	}
	return s.Writer.Write(ctx, name, blockID, tenantID, buffer, cacheInfo)
}

func (s *secondaryWriter) WriteNoCompactFlag(context.Context, uuid.UUID, string) error {
	return nil
}
