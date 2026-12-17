package backend

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type stubSecondaryWriter struct {
	Writer
	t       *testing.T
	written map[string][]byte
}

func (s *stubSecondaryWriter) Write(_ context.Context, name string, _ uuid.UUID, _ string, buffer []byte, _ *CacheInfo) error {
	s.written[name] = append([]byte(nil), buffer...)
	return nil
}

func (s *stubSecondaryWriter) WriteNoCompactFlag(context.Context, uuid.UUID, string) error {
	s.t.Fatal("WriteNoCompactFlag should not be called on SecondaryWriter")
	return nil
}

func (s *stubSecondaryWriter) WriteBlockMeta(context.Context, *BlockMeta) error {
	s.t.Fatal("WriteBlockMeta should be redirected to Write(meta.<version>.json)")
	return nil
}

func TestSecondaryNames(t *testing.T) {
	require.Equal(t, "meta.vcg1.json", SecondaryMetaName("vCG1"))
	require.Equal(t, "data.vcg1", SecondaryDataName("vCG1"))
	require.Equal(t, "meta.vparquet5.json", SecondaryMetaName("vParquet5"))
	require.Equal(t, "data.vparquet5", SecondaryDataName("vParquet5"))
}

func TestSecondaryWriterAndReadMeta(t *testing.T) {
	written := map[string][]byte{}
	sw := NewSecondaryWriter(&stubSecondaryWriter{t: t, written: written}, "vCG1")

	id := NewUUID()
	meta := NewBlockMeta("tenant-a", uuid.UUID(id), "vCG1")
	meta.Size_ = 1234
	meta.FooterSize = 99

	require.NoError(t, sw.Write(context.Background(), "bloom-0", uuid.UUID(id), "tenant-a", []byte("skip"), nil))
	require.NoError(t, sw.WriteNoCompactFlag(context.Background(), uuid.UUID(id), "tenant-a"))
	require.NoError(t, sw.Write(context.Background(), "data.vcg1", uuid.UUID(id), "tenant-a", []byte("payload"), nil))
	require.NoError(t, sw.WriteBlockMeta(context.Background(), meta))

	require.NotContains(t, written, "bloom-0")
	require.Equal(t, []byte("payload"), written["data.vcg1"])
	require.Contains(t, written, "meta.vcg1.json")

	mr := &MockReader{
		ReadFn: func(name string, _ uuid.UUID, _ string) ([]byte, error) {
			b, ok := written[name]
			if !ok {
				return nil, ErrDoesNotExist
			}
			return b, nil
		},
	}
	got, err := ReadSecondaryBlockMeta(context.Background(), mr, uuid.UUID(id), "tenant-a", "vCG1")
	require.NoError(t, err)
	require.Equal(t, meta.BlockID, got.BlockID)
	require.Equal(t, "vCG1", got.Version)
	require.Equal(t, uint64(1234), got.Size_)
	require.Equal(t, uint32(99), got.FooterSize)
}
