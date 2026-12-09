package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usageaggregate"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usage"
)

type blockingUsageAggregateRepository struct {
	usageaggregate.Repository
	afterRead chan struct{}
	resume    <-chan struct{}
}

func (r *blockingUsageAggregateRepository) LoadRowsTx(ctx context.Context, tx *sql.Tx, filter usageaggregate.Filter) ([]usageaggregate.Row, usageaggregate.State, bool, error) {
	rows, state, available, err := r.Repository.LoadRowsTx(ctx, tx, filter)
	close(r.afterRead)
	select {
	case <-r.resume:
	case <-ctx.Done():
		return nil, usageaggregate.State{}, false, ctx.Err()
	}
	return rows, state, available, err
}

func TestLoadUsageHourlyPricingSnapshotIsConsistentDuringConcurrentWrites(t *testing.T) {
	ctx := context.Background()
	db, err := Open(t.TempDir() + "/usage.sqlite")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	fromMS := int64(1_800_000_000_000)
	toMS := fromMS + 2*int64(time.Hour/time.Millisecond)
	if err := db.SaveModelPrices(ctx, map[string]ModelPrice{
		"model-a": {Prompt: 1, PromptConfigured: true},
	}); err != nil {
		t.Fatalf("save initial prices: %v", err)
	}
	if _, err := db.InsertEvents(ctx, []usage.Event{snapshotTestEvent("snapshot-first", fromMS+1_000, 100_000)}); err != nil {
		t.Fatalf("insert initial event: %v", err)
	}
	catchUpUsagePricingSnapshot(t, ctx, db)

	aggregateFilter := UsageHourlyAggregateFilter{FromMS: fromMS, ToMS: toMS, IncludeFailed: true}
	pricingFilter := UsagePricingHourlyFilter{FromMS: fromMS, ToMS: toMS, IncludeFailed: true}
	originalAggregateRepository := db.UsageAggregates
	afterAggregateRead := make(chan struct{})
	resumeSnapshot := make(chan struct{})
	db.UsageAggregates = &blockingUsageAggregateRepository{
		Repository: originalAggregateRepository,
		afterRead:  afterAggregateRead,
		resume:     resumeSnapshot,
	}

	type snapshotResult struct {
		snapshot UsageHourlyPricingSnapshot
		err      error
	}
	snapshotDone := make(chan snapshotResult, 1)
	go func() {
		snapshot, snapshotErr := db.LoadUsageHourlyPricingSnapshot(ctx, aggregateFilter, pricingFilter)
		snapshotDone <- snapshotResult{snapshot: snapshot, err: snapshotErr}
	}()
	<-afterAggregateRead

	writerDone := make(chan error, 1)
	go func() {
		if saveErr := db.SaveModelPrices(ctx, map[string]ModelPrice{
			"model-a": {
				Prompt: 2, PromptConfigured: true,
				ContextTiers: []ModelPriceContextTier{{
					ThresholdTokens:  200_000,
					Prompt:           4,
					PromptConfigured: true,
				}},
			},
		}); saveErr != nil {
			writerDone <- saveErr
			return
		}
		_, insertErr := db.InsertEvents(ctx, []usage.Event{snapshotTestEvent("snapshot-second", fromMS+2_000, 300_000)})
		writerDone <- insertErr
	}()

	var writerErr error
	writerCompleted := false
	select {
	case writerErr = <-writerDone:
		writerCompleted = true
	case <-time.After(250 * time.Millisecond):
	}
	close(resumeSnapshot)
	result := <-snapshotDone
	if result.err != nil {
		t.Fatalf("load concurrent snapshot: %v", result.err)
	}
	if !writerCompleted {
		writerErr = <-writerDone
	}
	if writerErr != nil {
		t.Fatalf("concurrent writer: %v", writerErr)
	}
	db.UsageAggregates = originalAggregateRepository

	if calls := aggregateSnapshotCalls(result.snapshot.AggregateRows); calls != 1 {
		t.Fatalf("aggregate snapshot calls = %d, want 1", calls)
	}
	if calls := pricingSnapshotCalls(result.snapshot.PricingRows); calls != 1 {
		t.Fatalf("pricing snapshot calls = %d, want 1", calls)
	}
	price := result.snapshot.Prices["model-a"]
	if price.Prompt != 1 || len(price.ContextTiers) != 0 {
		t.Fatalf("snapshot price = %#v, want initial price", price)
	}

	latest, err := db.LoadUsageHourlyPricingSnapshot(ctx, aggregateFilter, pricingFilter)
	if err != nil {
		t.Fatalf("load latest snapshot: %v", err)
	}
	if calls := aggregateSnapshotCalls(latest.AggregateRows); calls != 2 {
		t.Fatalf("latest aggregate calls = %d, want 2", calls)
	}
	if calls := pricingSnapshotCalls(latest.PricingRows); calls != 2 {
		t.Fatalf("latest pricing calls = %d, want 2", calls)
	}
	latestPrice := latest.Prices["model-a"]
	if latestPrice.Prompt != 2 || len(latestPrice.ContextTiers) != 1 || latestPrice.ContextTiers[0].ThresholdTokens != 200_000 {
		t.Fatalf("latest price = %#v, want structural update", latestPrice)
	}
	foundLongBand := false
	for _, row := range latest.PricingRows {
		if row.ContextThresholdTokens == 200_000 {
			foundLongBand = true
		}
	}
	if !foundLongBand {
		t.Fatalf("latest pricing rows did not use updated structure: %#v", latest.PricingRows)
	}
}

func TestWithModelPriceSnapshotBlocksMutationsUntilReadCompletes(t *testing.T) {
	ctx := context.Background()
	db, err := Open(t.TempDir() + "/usage.sqlite")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.SaveModelPrices(ctx, map[string]ModelPrice{"model-a": {Prompt: 1}}); err != nil {
		t.Fatalf("save initial price: %v", err)
	}

	readStarted := make(chan struct{})
	releaseRead := make(chan struct{})
	readDone := make(chan error, 1)
	go func() {
		readDone <- db.WithModelPriceSnapshot(func() error {
			close(readStarted)
			<-releaseRead
			return nil
		})
	}()
	<-readStarted

	writerStarted := make(chan struct{})
	writerDone := make(chan error, 1)
	go func() {
		close(writerStarted)
		writerDone <- db.SaveModelPrices(ctx, map[string]ModelPrice{"model-a": {Prompt: 2}})
	}()
	<-writerStarted
	select {
	case err := <-writerDone:
		t.Fatalf("price mutation completed during read snapshot: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseRead)
	if err := <-readDone; err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	if err := <-writerDone; err != nil {
		t.Fatalf("price mutation after read snapshot: %v", err)
	}
	prices, err := db.LoadModelPrices(ctx)
	if err != nil {
		t.Fatalf("load updated price: %v", err)
	}
	if prices["model-a"].Prompt != 2 {
		t.Fatalf("updated price = %#v", prices["model-a"])
	}
}

func catchUpUsagePricingSnapshot(t *testing.T, ctx context.Context, db *Store) {
	t.Helper()
	for {
		result, err := db.CatchUpUsageHourlyAggregate(ctx, 100, time.Now().UnixMilli())
		if err != nil {
			t.Fatalf("catch up hourly aggregate: %v", err)
		}
		if !result.Pending {
			break
		}
	}
	for {
		result, err := db.CatchUpUsagePricing(ctx, 100, time.Now().UnixMilli())
		if err != nil {
			t.Fatalf("catch up pricing aggregate: %v", err)
		}
		if !result.Pending {
			break
		}
	}
}

func snapshotTestEvent(hash string, timestampMS, inputTokens int64) usage.Event {
	sum := sha256.Sum256([]byte(hash))
	return usage.Event{
		EventHash:     hex.EncodeToString(sum[:]),
		TimestampMS:   timestampMS,
		Timestamp:     time.UnixMilli(timestampMS).UTC().Format(time.RFC3339Nano),
		Model:         "model-a",
		Endpoint:      "POST /v1/chat/completions",
		Method:        "POST",
		Path:          "/v1/chat/completions",
		InputTokens:   inputTokens,
		TotalTokens:   inputTokens,
		ResolvedModel: "model-a",
	}
}

func aggregateSnapshotCalls(rows []UsageHourlyAggregateRow) int64 {
	var calls int64
	for _, row := range rows {
		calls += row.Calls
	}
	return calls
}

func pricingSnapshotCalls(rows []UsagePricingHourlyRow) int64 {
	var calls int64
	for _, row := range rows {
		calls += row.Calls
	}
	return calls
}

func TestLoadUsageHourlyPricingSnapshotEdgeErrorClassification(t *testing.T) {
	ctx := context.Background()
	db, err := Open(t.TempDir() + "/usage.sqlite")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	fromMS := int64(1_800_000_000_000)
	toMS := fromMS + 2*int64(time.Hour/time.Millisecond)

	aggregateFilter := UsageHourlyAggregateFilter{FromMS: fromMS, ToMS: toMS, LeftEdgeDeleted: true}
	pricingFilter := UsagePricingHourlyFilter{FromMS: fromMS, ToMS: toMS}

	// 1. Missing projection state: delete rollup_state row, should return ErrUsagePricingCoverageIncomplete
	if _, err := db.db.Exec(`delete from usage_monitoring_rollup_state where rollup_name = 'projection_v1'`); err != nil {
		t.Fatal(err)
	}
	_, err = db.LoadUsageHourlyPricingSnapshot(ctx, aggregateFilter, pricingFilter)
	if !errors.Is(err, ErrUsagePricingCoverageIncomplete) {
		t.Fatalf("expected ErrUsagePricingCoverageIncomplete on missing projection state, got: %v", err)
	}

	// 2. Query failure on usage_monitoring_rollup_state: should return real SQL error, NOT ErrUsagePricingCoverageIncomplete
	if _, err := db.db.Exec(`drop table usage_monitoring_rollup_state`); err != nil {
		t.Fatal(err)
	}
	_, err = db.LoadUsageHourlyPricingSnapshot(ctx, aggregateFilter, pricingFilter)
	if err == nil || errors.Is(err, ErrUsagePricingCoverageIncomplete) {
		t.Fatalf("expected real query error, not ErrUsagePricingCoverageIncomplete: %v", err)
	}
}

func TestRepairUsageHourlyAggregateIdentityRestoresPricingSnapshotCoverage(t *testing.T) {
	ctx := context.Background()
	db, err := Open(t.TempDir() + "/usage.sqlite")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := db.SaveModelPrices(ctx, map[string]ModelPrice{
		"gpt-5.6-sol": {
			Prompt:               2.5,
			Completion:           10.0,
			PromptConfigured:     true,
			CompletionConfigured: true,
		},
		"gemini-3.7-flash": {
			Prompt:               0.5,
			Completion:           2.0,
			PromptConfigured:     true,
			CompletionConfigured: true,
		},
	}); err != nil {
		t.Fatalf("save prices: %v", err)
	}

	const hourMS = int64(time.Hour / time.Millisecond)
	hourPure := time.Date(2026, 9, 2, 17, 0, 0, 0, time.UTC).UnixMilli()
	hourMixed := hourPure + hourMS
	windowEnd := hourMixed + hourMS

	makeEvent := func(tag string, ts int64, modelName string, inputTokens, outputTokens int64) usage.Event {
		sum := sha256.Sum256([]byte(tag))
		return usage.Event{
			EventHash:                  hex.EncodeToString(sum[:]),
			TimestampMS:                ts,
			Timestamp:                  time.UnixMilli(ts).UTC().Format(time.RFC3339Nano),
			Provider:                   "openai",
			Model:                      modelName,
			RequestedModel:             modelName,
			ResolvedModel:              modelName,
			ServiceTier:                "default",
			InputTokens:                inputTokens,
			OutputTokens:               outputTokens,
			NormalizedTotalInputTokens: inputTokens,
			TotalTokens:                inputTokens + outputTokens,
			CreatedAtMS:                ts + 1,
		}
	}

	batch := make([]usage.Event, 0, 100)
	for i := range 8 {
		batch = append(batch, makeEvent(fmt.Sprintf("snap-pure-sol-%d", i), hourPure+int64(i+1)*1000, "gpt-5.6-sol", 1000, 500))
	}
	for i := range 3 {
		batch = append(batch, makeEvent(fmt.Sprintf("snap-pure-gem-%d", i), hourPure+int64(20+i)*1000, "gemini-3.7-flash", 400, 200))
	}
	for i := range 89 {
		batch = append(batch, makeEvent(fmt.Sprintf("snap-mixed-sol-%d", i), hourMixed+int64(i+1)*1000, "gpt-5.6-sol", 100, 50))
	}
	if _, err := db.InsertEvents(ctx, batch); err != nil {
		t.Fatalf("insert events: %v", err)
	}
	catchUpUsagePricingSnapshot(t, ctx, db)

	// Seed stale -tw rows in usage_hourly_aggregate_v1: pure hour + mixed 33 normal / 56 -tw hour.
	if _, err := db.db.ExecContext(ctx, `update usage_hourly_aggregate_v1
		set model = 'gpt-5.6-sol-tw'
		where bucket_ms = ? and model = 'gpt-5.6-sol'`, hourPure); err != nil {
		t.Fatalf("seed stale pure hour: %v", err)
	}
	if _, err := db.db.ExecContext(ctx, `update usage_hourly_aggregate_v1
		set calls = 33, input_tokens = 3300, output_tokens = 1650, total_tokens = 4950
		where bucket_ms = ? and model = 'gpt-5.6-sol'`, hourMixed); err != nil {
		t.Fatalf("split mixed hour normal row: %v", err)
	}
	if _, err := db.db.ExecContext(ctx, `insert into usage_hourly_aggregate_v1 (
		bucket_ms, model, billing_model, service_tier, failed,
		calls, input_tokens, output_tokens, reasoning_tokens,
		cached_tokens, cache_read_tokens, cache_creation_tokens,
		long_input_tokens, long_output_tokens, long_cached_tokens,
		long_cache_read_tokens, long_cache_creation_tokens,
		total_tokens, latency_sum_ms, latency_samples, zero_token_calls, updated_at_ms
	) values (?, 'gpt-5.6-sol-tw', 'gpt-5.6-sol', 'default', 0,
		56, 5600, 2800, 0, 0, 0, 0, 0, 0, 0, 0, 0, 8400, 0, 0, 0, ?)`,
		hourMixed, windowEnd,
	); err != nil {
		t.Fatalf("seed mixed stale -tw row: %v", err)
	}

	aggFilter := UsageHourlyAggregateFilter{FromMS: hourPure, ToMS: windowEnd, IncludeFailed: true}
	pricingFilter := UsagePricingHourlyFilter{FromMS: hourPure, ToMS: windowEnd, IncludeFailed: true}

	// Before repair: snapshot must degrade with ErrUsagePricingCoverageIncomplete.
	degraded, err := db.LoadUsageHourlyPricingSnapshot(ctx, aggFilter, pricingFilter)
	if !errors.Is(err, ErrUsagePricingCoverageIncomplete) {
		t.Fatalf("before repair snapshot err = %v, want ErrUsagePricingCoverageIncomplete", err)
	}
	if degraded.CoverageDiagnostic.Reason != "model_identity_mismatch" {
		t.Fatalf("before repair diagnostic = %+v, want model_identity_mismatch", degraded.CoverageDiagnostic)
	}

	// Dry-run: reports both drifted buckets as would_repair, changes 0 rows, snapshot stays degraded.
	dryRes, err := db.RepairUsageHourlyAggregateIdentity(ctx, UsageHourlyIdentityRepairOptions{
		DryRun: true,
		NowMS:  windowEnd + hourMS,
	})
	if err != nil {
		t.Fatalf("dry-run repair: %v", err)
	}
	if dryRes.DriftedBuckets != 2 || dryRes.RepairedBuckets != 0 || len(dryRes.Buckets) != 2 ||
		dryRes.Buckets[0].Status != usageaggregate.RepairBucketStatusWouldRepair ||
		dryRes.Buckets[1].Status != usageaggregate.RepairBucketStatusWouldRepair {
		t.Fatalf("dry-run result = %+v", dryRes)
	}
	if _, err := db.LoadUsageHourlyPricingSnapshot(ctx, aggFilter, pricingFilter); !errors.Is(err, ErrUsagePricingCoverageIncomplete) {
		t.Fatalf("snapshot after dry-run err = %v, want ErrUsagePricingCoverageIncomplete", err)
	}

	// Apply: repairs exact drifted buckets and restores complete snapshot coverage.
	applyRes, err := db.RepairUsageHourlyAggregateIdentity(ctx, UsageHourlyIdentityRepairOptions{
		DryRun: false,
		NowMS:  windowEnd + 2*hourMS,
	})
	if err != nil {
		t.Fatalf("apply repair: %v", err)
	}
	if applyRes.DriftedBuckets != 2 || applyRes.RepairedBuckets != 2 || applyRes.UnrepairableBuckets != 0 {
		t.Fatalf("apply result = %+v", applyRes)
	}

	restored, err := db.LoadUsageHourlyPricingSnapshot(ctx, aggFilter, pricingFilter)
	if err != nil {
		t.Fatalf("snapshot after repair: %v", err)
	}
	if !restored.AggregateAvailable || !restored.PricingAvailable {
		t.Fatalf("restored availability: agg=%t pricing=%t", restored.AggregateAvailable, restored.PricingAvailable)
	}
	if got := aggregateSnapshotCalls(restored.AggregateRows); got != 100 {
		t.Fatalf("restored aggregate calls = %d, want 100", got)
	}
	if got := pricingSnapshotCalls(restored.PricingRows); got != 100 {
		t.Fatalf("restored pricing calls = %d, want 100", got)
	}

	// Re-run is idempotent: 0 drifted, 0 repaired.
	rerun, err := db.RepairUsageHourlyAggregateIdentity(ctx, UsageHourlyIdentityRepairOptions{
		DryRun: false,
		NowMS:  windowEnd + 3*hourMS,
	})
	if err != nil {
		t.Fatalf("idempotent re-run: %v", err)
	}
	if rerun.DriftedBuckets != 0 || rerun.RepairedBuckets != 0 || len(rerun.Buckets) != 0 {
		t.Fatalf("idempotent re-run = %+v", rerun)
	}

	// Insert post-repair events and CatchUp: zero double-counting.
	if _, err := db.InsertEvents(ctx, []usage.Event{
		makeEvent("snap-post-1", hourMixed+99_000, "gpt-5.6-sol", 200, 100),
	}); err != nil {
		t.Fatalf("insert post-repair event: %v", err)
	}
	catchUpUsagePricingSnapshot(t, ctx, db)

	afterCatchUp, err := db.LoadUsageHourlyPricingSnapshot(ctx, aggFilter, pricingFilter)
	if err != nil {
		t.Fatalf("snapshot after post-repair catch-up: %v", err)
	}
	if got := aggregateSnapshotCalls(afterCatchUp.AggregateRows); got != 101 {
		t.Fatalf("aggregate calls after post-repair catch-up = %d, want 101", got)
	}
	if got := pricingSnapshotCalls(afterCatchUp.PricingRows); got != 101 {
		t.Fatalf("pricing calls after post-repair catch-up = %d, want 101", got)
	}
}
