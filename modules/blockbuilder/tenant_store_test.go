package blockbuilder

import (
	"context"
	"errors"
	"flag"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
	"github.com/grafana/tempo/v3/tempodb/wal"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
)

func getTenantStore(t *testing.T, startTime time.Time, cycleDuration, slackDuration time.Duration) (*tenantStore, error) {
	var (
		logger      = log.NewNopLogger()
		tmpDir      = t.TempDir()
		partition   = uint64(1)
		startOffset = uint64(1)
		blockCfg    = BlockConfig{}
	)

	blockCfg.RegisterFlagsAndApplyDefaults("", &flag.FlagSet{})
	// Simulate modules.go injection of storage.trace.block config
	blockCfg.BlockConfig.RegisterFlagsAndApplyDefaults("", &flag.FlagSet{})
	blockCfg.Version = encoding.DefaultEncoding().Version()

	w, err := wal.New(&wal.Config{
		Filepath:       tmpDir,
		IngestionSlack: 3 * time.Minute,
		Version:        encoding.DefaultEncoding().Version(),
	})
	require.NoError(t, err)
	return newTenantStore("test-tenant", partition, startOffset, startTime, cycleDuration, slackDuration, blockCfg, logger, w, []encoding.VersionedEncoding{encoding.DefaultEncoding()}, &mockOverrides{})
}

func TestTenantStoreAdjustTimeRangeForSlack(t *testing.T) {
	var (
		startCycleTime = time.Now()
		cycleDuration  = time.Minute
		slackDuration  = 3 * time.Minute
	)

	store, err := getTenantStore(t, startCycleTime, cycleDuration, slackDuration)
	require.NoError(t, err)

	tests := []struct {
		name          string
		start         time.Time
		end           time.Time
		expectedStart time.Time
		expectedEnd   time.Time
	}{
		{
			name:          "within slack range",
			start:         startCycleTime.Add(-2 * time.Minute),
			end:           startCycleTime.Add(2 * time.Minute),
			expectedStart: startCycleTime.Add(-2 * time.Minute),
			expectedEnd:   startCycleTime.Add(2 * time.Minute),
		},
		{
			name:          "start before slack range",
			start:         startCycleTime.Add(-10 * time.Minute),
			end:           startCycleTime.Add(2 * time.Minute),
			expectedStart: startCycleTime.Add(-slackDuration),
			expectedEnd:   startCycleTime.Add(2 * time.Minute),
		},
		{
			name:          "end after slack range",
			start:         startCycleTime.Add(-2 * time.Minute),
			end:           startCycleTime.Add(20 * time.Minute),
			expectedStart: startCycleTime.Add(-2 * time.Minute),
			expectedEnd:   startCycleTime.Add(slackDuration + cycleDuration),
		},
		{
			name:          "end before start",
			start:         startCycleTime.Add(-10 * time.Minute),
			end:           startCycleTime.Add(-9 * time.Minute),
			expectedStart: startCycleTime.Add(-slackDuration),
			expectedEnd:   startCycleTime.Add(-slackDuration),
		},
		{
			name:          "both start and end after slack range",
			start:         startCycleTime.Add(5 * time.Minute),
			end:           startCycleTime.Add(10 * time.Minute),
			expectedStart: startCycleTime.Add(cycleDuration + slackDuration),
			expectedEnd:   startCycleTime.Add(cycleDuration + slackDuration),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start, end := store.adjustTimeRangeForSlack(tt.start, tt.end)
			require.Equal(t, tt.expectedStart, start)
			require.Equal(t, tt.expectedEnd, end)
		})
	}
}

func TestTenantStoreEndToEndHistoricalData(t *testing.T) {
	var (
		count     = 3
		startTime = time.Now().Add(-24 * time.Hour)
	)

	testCases := []struct {
		name              string
		traceStart        time.Time // All spans will start at this time
		traceEnd          time.Time // All spans will end at this time
		cycleDuration     time.Duration
		slackDuration     time.Duration
		expectedStartTime time.Time
		expectedEndTime   time.Time
	}{
		{
			name:              "all good",
			traceStart:        startTime,
			traceEnd:          startTime.Add(time.Minute),
			cycleDuration:     5 * time.Minute,
			slackDuration:     5 * time.Minute,
			expectedStartTime: startTime,
			expectedEndTime:   startTime.Add(time.Minute),
		},
		{
			name:              "before start",
			traceStart:        startTime.Add(-10 * time.Minute),
			traceEnd:          startTime,
			cycleDuration:     5 * time.Minute,
			slackDuration:     5 * time.Minute,
			expectedStartTime: startTime.Add(-5 * time.Minute), // Only goes as early as -slack
			expectedEndTime:   startTime,
		},
		{
			name:              "after end",
			traceStart:        startTime,
			traceEnd:          startTime.Add(20 * time.Minute),
			cycleDuration:     5 * time.Minute,
			slackDuration:     5 * time.Minute,
			expectedStartTime: startTime,
			expectedEndTime:   startTime.Add(10 * time.Minute), // Only goes as far as cycle + slack
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			meta := writeHistoricalData(t, count, startTime, tc.cycleDuration, tc.slackDuration, tc.traceStart, tc.traceEnd)

			// NOTE - Roundtripped times from the meta json don't include the monotonic clock value,
			//        therefore we do the same on the test values by calling Truncate(0).
			require.Equal(t, tc.expectedStartTime.Truncate(0).UTC(), meta.StartTime.UTC())
			require.Equal(t, tc.expectedEndTime.Truncate(0).UTC(), meta.EndTime.UTC())

			// Verify other properties of the block
			require.EqualValues(t, count, meta.TotalObjects)
			require.EqualValues(t, 1, meta.TotalRecords)
			require.Greater(t, meta.Size_, uint64(0))
		})
	}
}

func writeHistoricalData(t *testing.T, count int, startTime time.Time, cycleDuration, slackDuration time.Duration, traceStart, traceEnd time.Time) *backend.BlockMeta {
	var (
		ctx   = t.Context()
		log   = log.NewNopLogger()
		store = newStoreWithLogger(ctx, t, log)
	)

	ts, err := getTenantStore(t, startTime, cycleDuration, slackDuration)
	require.NoError(t, err)

	for i := 0; i < count; i++ {
		req := test.MakePushBytesRequest(t, 3, nil, uint64(traceStart.UnixNano()), uint64(traceEnd.UnixNano()))
		for j := range req.Traces {
			err = ts.AppendTrace(req.Ids[j], req.Traces[j].Slice, startTime)
			require.NoError(t, err)
		}
	}

	err = ts.Flush(ctx, store, store, store)
	require.NoError(t, err)
	err = ts.AllowCompaction(ctx, store)
	require.NoError(t, err)

	store.PollNow(ctx)
	metas := store.BlockMetas(ts.tenantID)
	require.Equal(t, 1, len(metas))

	return metas[0]
}

func TestTenantStoreNoCompactFlag(t *testing.T) {
	var (
		ctx           = t.Context()
		count         = 3
		startTime     = time.Now().Add(-24 * time.Hour)
		cycleDuration = 5 * time.Minute
		slackDuration = 5 * time.Minute
		traceStart    = startTime
		traceEnd      = startTime.Add(time.Minute)

		log   = log.NewNopLogger()
		store = newStoreWithLogger(ctx, t, log)
	)

	ts, err := getTenantStore(t, startTime, cycleDuration, slackDuration)
	require.NoError(t, err)

	for range count {
		req := test.MakePushBytesRequest(t, 3, nil, uint64(traceStart.UnixNano()), uint64(traceEnd.UnixNano()))
		for j := range req.Traces {
			err = ts.AppendTrace(req.Ids[j], req.Traces[j].Slice, startTime)
			require.NoError(t, err)
		}
	}

	err = ts.Flush(ctx, store, store, store)
	require.NoError(t, err)

	store.PollNow(ctx)
	metas := store.BlockMetas(ts.tenantID)
	require.Equal(t, 1, len(metas))
	require.Equal(t, []backend.UUID{metas[0].BlockID}, store.NoCompactBlocks(ts.tenantID))

	// block should be compactable after compaction is allowed
	err = ts.AllowCompaction(ctx, store)
	require.NoError(t, err)

	store.PollNow(ctx)
	metas = store.BlockMetas(ts.tenantID)
	require.Equal(t, 1, len(metas))
	require.Empty(t, store.NoCompactBlocks(ts.tenantID))

	actualMeta := metas[0]

	// Verify other properties of the block
	require.EqualValues(t, count, actualMeta.TotalObjects)
	require.EqualValues(t, 1, actualMeta.TotalRecords)
	require.Greater(t, actualMeta.Size_, uint64(0))
}

// cancelAfterBlockMeta cancels a context once determineBlockIDs has read the
// block meta, so Flush enters CreateBlock with a cancelled context. This
// mimics a sibling tenant's upload failing and cancelling the errgroup.
type cancelAfterBlockMeta struct {
	tempodb.Reader
	cancel context.CancelFunc
}

func (c cancelAfterBlockMeta) BlockMeta(ctx context.Context, tenantID string, blockID backend.UUID) (*backend.BlockMeta, *backend.CompactedBlockMeta, error) {
	m, cm, err := c.Reader.BlockMeta(ctx, tenantID, blockID)
	c.cancel()
	return m, cm, err
}

// A Flush abandoned by context cancellation must not leave the live traces
// iterator goroutine running, because it pins the tenant's whole live traces map.
func TestTenantStoreFlushCancelledDoesNotLeakIterator(t *testing.T) {
	var (
		startTime = time.Now().Add(-time.Hour)
		store     = newStoreWithLogger(t.Context(), t, log.NewNopLogger())
	)

	ts, err := getTenantStore(t, startTime, 5*time.Minute, 5*time.Minute)
	require.NoError(t, err)

	// Many traces so the iterator has several chunks left to send after the consumer stops.
	for i := 0; i < 20; i++ {
		req := test.MakePushBytesRequest(t, 10, nil, uint64(startTime.UnixNano()), uint64(startTime.Add(time.Minute).UnixNano()))
		for j := range req.Traces {
			require.NoError(t, ts.AppendTrace(req.Ids[j], req.Traces[j].Slice, startTime))
		}
	}

	before := goleak.IgnoreCurrent()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	err = ts.Flush(ctx, cancelAfterBlockMeta{Reader: store, cancel: cancel}, store, store)
	require.Error(t, err)

	goleak.VerifyNone(t, before, goleak.IgnoreTopFunction("testing.(*T).Run"))
}

// getTenantStoreWithEncodings is getTenantStore writing every flush once per encoding.
func getTenantStoreWithEncodings(t *testing.T, startTime time.Time, encs []encoding.VersionedEncoding) *tenantStore {
	blockCfg := BlockConfig{}
	blockCfg.RegisterFlagsAndApplyDefaults("", &flag.FlagSet{})
	blockCfg.BlockConfig.RegisterFlagsAndApplyDefaults("", &flag.FlagSet{})
	blockCfg.Version = encs[0].Version()

	w, err := wal.New(&wal.Config{Filepath: t.TempDir(), IngestionSlack: 3 * time.Minute, Version: encoding.DefaultEncoding().Version()})
	require.NoError(t, err)
	ts, err := newTenantStore("test-tenant", 1, 1, startTime, 5*time.Minute, 5*time.Minute, blockCfg, log.NewNopLogger(), w, encs, &mockOverrides{})
	require.NoError(t, err)
	return ts
}

func dualEncodings(t *testing.T) []encoding.VersionedEncoding {
	var encs []encoding.VersionedEncoding
	for _, v := range []string{vcg1.VersionString, vparquet5.VersionString} {
		enc, err := encoding.FromVersionForWrites(v)
		require.NoError(t, err)
		encs = append(encs, enc)
	}
	return encs
}

// appendTraces pushes count requests of 3 traces each and returns their ids.
func appendTraces(t *testing.T, ts *tenantStore, startTime time.Time, count int) [][]byte {
	var ids [][]byte
	for range count {
		req := test.MakePushBytesRequest(t, 3, nil, uint64(startTime.UnixNano()), uint64(startTime.Add(time.Minute).UnixNano()))
		for j := range req.Traces {
			require.NoError(t, ts.AppendTrace(req.Ids[j], req.Traces[j].Slice, startTime))
			ids = append(ids, req.Ids[j])
		}
	}
	return ids
}

func TestTenantStoreFlushSecondaryVersion(t *testing.T) {
	ctx := t.Context()
	store := newStoreWithLogger(ctx, t, log.NewNopLogger())
	startTime := time.Now().Add(-24 * time.Hour)

	ts := getTenantStoreWithEncodings(t, startTime, dualEncodings(t))
	ids := appendTraces(t, ts, startTime, 3)
	require.NoError(t, ts.Flush(ctx, store, store, store))

	store.PollNow(ctx)
	metas := store.BlockMetas(ts.tenantID)
	require.Len(t, metas, 2)
	versions := map[string]*backend.BlockMeta{}
	for _, m := range metas {
		versions[m.Version] = m
	}
	require.Contains(t, versions, vcg1.VersionString)
	require.Contains(t, versions, vparquet5.VersionString)
	require.NotEqual(t, metas[0].BlockID, metas[1].BlockID)
	require.Equal(t, metas[0].TotalObjects, metas[1].TotalObjects)
	require.ElementsMatch(t, []backend.UUID{metas[0].BlockID, metas[1].BlockID}, store.NoCompactBlocks(ts.tenantID))

	for _, m := range metas {
		resp, _, err := store.Find(ctx, ts.tenantID, &tempopb.TraceByIDRequest{TraceID: ids[0], QueryMode: "blocks", BlockStart: "00000000000000000000000000000000", BlockEnd: "ffffffffffffffffffffffffffffffff", Blocks: backend.TraceByIDBlocksFromMetas([]*backend.BlockMeta{m})}, common.DefaultSearchOptions())
		require.NoError(t, err)
		found := false
		for _, r := range resp {
			found = found || r.GetTrace() != nil
		}
		require.True(t, found, "trace in the %s block", m.Version)
	}

	require.NoError(t, ts.AllowCompaction(ctx, store))
	store.PollNow(ctx)
	require.Empty(t, store.NoCompactBlocks(ts.tenantID))
}

func TestTenantStoreFlushSecondaryVersionReplay(t *testing.T) {
	ctx := t.Context()
	store := newStoreWithLogger(ctx, t, log.NewNopLogger())
	startTime := time.Now().Add(-24 * time.Hour)

	first := getTenantStoreWithEncodings(t, startTime, dualEncodings(t))
	appendTraces(t, first, startTime, 2)
	require.NoError(t, first.Flush(ctx, store, store, store))
	store.PollNow(ctx)
	before := store.BlockMetas(first.tenantID)
	require.Len(t, before, 2)

	// the same partition, offset and start: the same id sequence, as a replayed cycle
	replay := getTenantStoreWithEncodings(t, startTime, dualEncodings(t))
	appendTraces(t, replay, startTime, 2)
	require.NoError(t, replay.Flush(ctx, store, store, store))
	store.PollNow(ctx)

	after := store.BlockMetas(replay.tenantID)
	require.Len(t, after, 2)
	got := map[string]bool{}
	for _, m := range after {
		got[m.Version] = true
		for _, b := range before {
			require.NotEqual(t, b.BlockID, m.BlockID)
		}
	}
	require.Equal(t, map[string]bool{vcg1.VersionString: true, vparquet5.VersionString: true}, got)
	for _, b := range before {
		_, compacted, err := store.BlockMeta(ctx, replay.tenantID, b.BlockID)
		require.NoError(t, err)
		require.NotNil(t, compacted, "block %s of the first flush is compacted", b.Version)
	}
}

// failingEncoding fails every CreateBlock.
type failingEncoding struct{ encoding.VersionedEncoding }

func (failingEncoding) CreateBlock(context.Context, *common.BlockConfig, *backend.BlockMeta, common.Iterator, backend.Reader, backend.Writer) (*backend.BlockMeta, error) {
	return nil, errors.New("secondary write failed")
}

func TestTenantStoreFlushSecondaryFails(t *testing.T) {
	ctx := t.Context()
	store := newStoreWithLogger(ctx, t, log.NewNopLogger())
	startTime := time.Now().Add(-24 * time.Hour)

	encs := dualEncodings(t)
	encs[1] = failingEncoding{encs[1]}
	ts := getTenantStoreWithEncodings(t, startTime, encs)
	appendTraces(t, ts, startTime, 1)
	require.ErrorContains(t, ts.Flush(ctx, store, store, store), "secondary write failed")
}

func TestTenantStoreFlushPrimaryOnly(t *testing.T) {
	ctx := t.Context()
	store := newStoreWithLogger(ctx, t, log.NewNopLogger())
	startTime := time.Now().Add(-24 * time.Hour)

	ts := getTenantStoreWithEncodings(t, startTime, []encoding.VersionedEncoding{encoding.DefaultEncoding()})
	appendTraces(t, ts, startTime, 2)
	require.NoError(t, ts.Flush(ctx, store, store, store))
	store.PollNow(ctx)
	metas := store.BlockMetas(ts.tenantID)
	require.Len(t, metas, 1)
	require.Equal(t, encoding.DefaultEncoding().Version(), metas[0].Version)
	require.Equal(t, []backend.UUID{metas[0].BlockID}, store.NoCompactBlocks(ts.tenantID))
}

func TestTenantStoreFlushReplayAfterSecondaryFails(t *testing.T) {
	ctx := t.Context()
	store := newStoreWithLogger(ctx, t, log.NewNopLogger())
	startTime := time.Now().Add(-24 * time.Hour)

	encs := dualEncodings(t)
	encs[1] = failingEncoding{encs[1]}
	failed := getTenantStoreWithEncodings(t, startTime, encs)
	appendTraces(t, failed, startTime, 2)
	require.Error(t, failed.Flush(ctx, store, store, store))
	store.PollNow(ctx)
	orphans := store.BlockMetas(failed.tenantID)
	require.Len(t, orphans, 1, "the primary was written before the secondary failed")

	// the retried cycle: same id sequence, both formats now succeed
	replay := getTenantStoreWithEncodings(t, startTime, dualEncodings(t))
	appendTraces(t, replay, startTime, 2)
	require.NoError(t, replay.Flush(ctx, store, store, store))
	store.PollNow(ctx)

	after := store.BlockMetas(replay.tenantID)
	got := map[string]bool{}
	for _, m := range after {
		require.NotEqual(t, orphans[0].BlockID, m.BlockID)
		got[m.Version] = true
	}
	require.Equal(t, map[string]bool{vcg1.VersionString: true, vparquet5.VersionString: true}, got)
	_, compacted, err := store.BlockMeta(ctx, replay.tenantID, orphans[0].BlockID)
	require.NoError(t, err)
	require.NotNil(t, compacted, "the orphaned primary is compacted")
}
