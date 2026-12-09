package usageaggregate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/model"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/modelprice"
	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usageevent"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usagepricing"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usageprojection"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usage"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usageidentity"
)

func openRepairTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sqliterepo.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatalf("open repair test sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func catchUpCoreAndPricing(t *testing.T, ctx context.Context, db *sql.DB, nowMS int64) {
	t.Helper()
	aggRepo := New(db)
	pricingRepo := usagepricing.New(db)
	for {
		res, err := aggRepo.CatchUp(ctx, 200, nowMS)
		if err != nil {
			t.Fatalf("catch up hourly aggregate: %v", err)
		}
		if !res.Pending {
			break
		}
	}
	for {
		res, err := pricingRepo.CatchUp(ctx, 200, nowMS)
		if err != nil {
			t.Fatalf("catch up pricing rollup: %v", err)
		}
		if !res.Pending {
			break
		}
	}
}

func repairTestEvent(hash string, timestampMS int64, modelName string, inputTokens, outputTokens int64, failed bool) usage.Event {
	latency := int64(250)
	return usage.Event{
		EventHash:                  canonicalAggregateHash(hash),
		TimestampMS:                timestampMS,
		Timestamp:                  time.UnixMilli(timestampMS).UTC().Format(time.RFC3339Nano),
		Provider:                   "openai",
		Model:                      modelName,
		RequestedModel:             modelName,
		ResolvedModel:              modelName,
		ServiceTier:                "default",
		InputTokens:                inputTokens,
		OutputTokens:               outputTokens,
		NormalizedTotalInputTokens: inputTokens,
		TotalTokens:                inputTokens + outputTokens,
		LatencyMS:                  &latency,
		Failed:                     failed,
		CreatedAtMS:                timestampMS + 1,
	}
}

func TestRepairHourlyIdentityRepairsStaleModelDriftIdempotentlyAndPreservesCatchUp(t *testing.T) {
	ctx := context.Background()
	db := openRepairTestDB(t)
	events := usageevent.New(db)
	repo := New(db)
	prices := modelprice.New(db)

	if err := prices.ReplaceAll(ctx, map[string]model.ModelPrice{
		"gpt-5.6-sol": {
			Prompt:              2.5,
			Completion:          10.0,
			PromptConfigured:    true,
			CompletionConfigured: true,
		},
		"gemini-3.7-flash": {
			Prompt:              0.5,
			Completion:          2.0,
			PromptConfigured:    true,
			CompletionConfigured: true,
		},
	}); err != nil {
		t.Fatalf("seed model prices: %v", err)
	}

	hourPure := time.Date(2026, 9, 2, 17, 0, 0, 0, time.UTC).UnixMilli()
	hourMixed := hourPure + hourMS
	hourClean := hourMixed + hourMS

	batch := make([]usage.Event, 0, 110)
	// Pure drifted hour: 10 gpt-5.6-sol calls + 2 gemini-3.7-flash calls.
	for i := range 10 {
		batch = append(batch, repairTestEvent(fmt.Sprintf("pure-sol-%d", i), hourPure+int64(i+1)*1000, "gpt-5.6-sol", 1000, 500, false))
	}
	for i := range 2 {
		batch = append(batch, repairTestEvent(fmt.Sprintf("pure-gem-%d", i), hourPure+int64(20+i)*1000, "gemini-3.7-flash", 600, 200, false))
	}
	// Mixed drifted hour: 33 normal + 56 drifted gpt-5.6-sol calls (89 total).
	for i := range 89 {
		batch = append(batch, repairTestEvent(fmt.Sprintf("mixed-sol-%d", i), hourMixed+int64(i+1)*1000, "gpt-5.6-sol", 100, 50, false))
	}
	// Clean untouched hour: 5 gemini-3.7-flash calls.
	for i := range 5 {
		batch = append(batch, repairTestEvent(fmt.Sprintf("clean-gem-%d", i), hourClean+int64(i+1)*1000, "gemini-3.7-flash", 400, 100, false))
	}

	if _, err := events.InsertBatch(ctx, batch); err != nil {
		t.Fatalf("insert events: %v", err)
	}
	catchUpCoreAndPricing(t, ctx, db, hourClean+hourMS)

	// Record immutable metadata that repair must never mutate.
	stateBefore, err := repo.State(ctx)
	if err != nil {
		t.Fatalf("read aggregate state before: %v", err)
	}
	var ledgerCountBefore int64
	if err := db.QueryRowContext(ctx, `select count(*) from usage_event_identity_ledger`).Scan(&ledgerCountBefore); err != nil {
		t.Fatalf("count ledger before: %v", err)
	}

	// Seed stale -tw rows in usage_hourly_aggregate_v1 while preserving per-hour call/token totals.
	if _, err := db.ExecContext(ctx, `update usage_hourly_aggregate_v1
		set model = 'gpt-5.6-sol-tw'
		where bucket_ms = ? and model = 'gpt-5.6-sol'`, hourPure); err != nil {
		t.Fatalf("seed pure stale model row: %v", err)
	}
	if _, err := db.ExecContext(ctx, `update usage_hourly_aggregate_v1
		set calls = 33, input_tokens = 3300, output_tokens = 1650, total_tokens = 4950,
			latency_sum_ms = 33 * 250, latency_samples = 33
		where bucket_ms = ? and model = 'gpt-5.6-sol'`, hourMixed); err != nil {
		t.Fatalf("split mixed normal row: %v", err)
	}
	if _, err := db.ExecContext(ctx, `insert into usage_hourly_aggregate_v1 (
		bucket_ms, model, billing_model, service_tier, failed,
		calls, input_tokens, output_tokens, reasoning_tokens,
		cached_tokens, cache_read_tokens, cache_creation_tokens,
		long_input_tokens, long_output_tokens, long_cached_tokens,
		long_cache_read_tokens, long_cache_creation_tokens,
		total_tokens, latency_sum_ms, latency_samples, zero_token_calls, updated_at_ms
	) values (?, 'gpt-5.6-sol-tw', 'gpt-5.6-sol', 'default', 0,
		56, 5600, 2800, 0, 0, 0, 0, 0, 0, 0, 0, 0, 8400, 56 * 250, 56, 0, ?)`,
		hourMixed, hourClean+hourMS,
	); err != nil {
		t.Fatalf("seed mixed stale -tw row: %v", err)
	}

	// Dry-run must detect exact drifted buckets and leave database untouched.
	dryResult, err := repo.RepairHourlyIdentity(ctx, HourlyIdentityRepairOptions{
		DryRun: true,
		NowMS:  hourClean + 2*hourMS,
	})
	if err != nil {
		t.Fatalf("dry-run repair: %v", err)
	}
	if dryResult.SourceMode != RepairSourceModeRaw || !dryResult.DryRun {
		t.Fatalf("dry-run header = %+v", dryResult)
	}
	if dryResult.InspectedBuckets != 3 || dryResult.DriftedBuckets != 2 || dryResult.RepairedBuckets != 0 || dryResult.UnrepairableBuckets != 0 {
		t.Fatalf("dry-run counts = %+v", dryResult)
	}
	if len(dryResult.Buckets) != 2 {
		t.Fatalf("dry-run buckets len = %d, want 2: %+v", len(dryResult.Buckets), dryResult.Buckets)
	}
	if dryResult.Buckets[0].BucketMS != hourPure || dryResult.Buckets[0].Status != RepairBucketStatusWouldRepair ||
		dryResult.Buckets[0].CallsBefore != 12 || dryResult.Buckets[0].CallsAfter != 12 ||
		dryResult.Buckets[0].TokensBefore != 16600 || dryResult.Buckets[0].TokensAfter != 16600 {
		t.Fatalf("dry-run bucket[0] = %+v", dryResult.Buckets[0])
	}
	if dryResult.Buckets[1].BucketMS != hourMixed || dryResult.Buckets[1].Status != RepairBucketStatusWouldRepair ||
		dryResult.Buckets[1].CallsBefore != 89 || dryResult.Buckets[1].CallsAfter != 89 ||
		dryResult.Buckets[1].TokensBefore != 13350 || dryResult.Buckets[1].TokensAfter != 13350 {
		t.Fatalf("dry-run bucket[1] = %+v", dryResult.Buckets[1])
	}
	var staleAfterDryRun int
	if err := db.QueryRowContext(ctx, `select count(*) from usage_hourly_aggregate_v1 where model = 'gpt-5.6-sol-tw'`).Scan(&staleAfterDryRun); err != nil {
		t.Fatalf("count stale rows after dry-run: %v", err)
	}
	if staleAfterDryRun != 2 {
		t.Fatalf("dry-run mutated rows: stale count = %d, want 2", staleAfterDryRun)
	}

	// Apply repairs exact drifted buckets.
	applyResult, err := repo.RepairHourlyIdentity(ctx, HourlyIdentityRepairOptions{
		DryRun: false,
		NowMS:  hourClean + 3*hourMS,
	})
	if err != nil {
		t.Fatalf("apply repair: %v", err)
	}
	if applyResult.SourceMode != RepairSourceModeRaw || applyResult.DryRun ||
		applyResult.InspectedBuckets != 3 || applyResult.DriftedBuckets != 2 ||
		applyResult.RepairedBuckets != 2 || applyResult.UnrepairableBuckets != 0 {
		t.Fatalf("apply result = %+v", applyResult)
	}
	for i, b := range applyResult.Buckets {
		if b.Status != RepairBucketStatusRepaired || b.Reason != "" {
			t.Fatalf("apply bucket[%d] = %+v", i, b)
		}
	}

	// Verify state and ledger invariants were untouched.
	stateAfter, err := repo.State(ctx)
	if err != nil {
		t.Fatalf("read aggregate state after: %v", err)
	}
	if stateAfter.CoverageEventID != stateBefore.CoverageEventID ||
		stateAfter.StructureRevision != stateBefore.StructureRevision {
		t.Fatalf("state changed: before=%+v after=%+v", stateBefore, stateAfter)
	}
	var ledgerCountAfter int64
	if err := db.QueryRowContext(ctx, `select count(*) from usage_event_identity_ledger`).Scan(&ledgerCountAfter); err != nil {
		t.Fatalf("count ledger after: %v", err)
	}
	if ledgerCountAfter != ledgerCountBefore {
		t.Fatalf("ledger count changed: before=%d after=%d", ledgerCountBefore, ledgerCountAfter)
	}

	var staleAfterApply int
	if err := db.QueryRowContext(ctx, `select count(*) from usage_hourly_aggregate_v1 where model = 'gpt-5.6-sol-tw'`).Scan(&staleAfterApply); err != nil {
		t.Fatalf("count stale rows after apply: %v", err)
	}
	if staleAfterApply != 0 {
		t.Fatalf("stale rows remaining after apply = %d, want 0", staleAfterApply)
	}

	// Second apply must be a clean no-op (idempotent).
	secondResult, err := repo.RepairHourlyIdentity(ctx, HourlyIdentityRepairOptions{
		DryRun: false,
		NowMS:  hourClean + 4*hourMS,
	})
	if err != nil {
		t.Fatalf("idempotent re-run: %v", err)
	}
	if secondResult.DriftedBuckets != 0 || secondResult.RepairedBuckets != 0 || secondResult.UnrepairableBuckets != 0 || len(secondResult.Buckets) != 0 {
		t.Fatalf("idempotent re-run result = %+v", secondResult)
	}

	// Insert new events after coverage_event_id (including in a repaired hour) and CatchUp: zero double-counting.
	followUp := []usage.Event{
		repairTestEvent("post-repair-mixed-1", hourMixed+95*1000, "gpt-5.6-sol", 200, 100, false),
		repairTestEvent("post-repair-new-hour-1", hourClean+hourMS+1000, "gpt-5.6-sol", 300, 150, false),
	}
	if _, err := events.InsertBatch(ctx, followUp); err != nil {
		t.Fatalf("insert post-repair events: %v", err)
	}
	catchUpCoreAndPricing(t, ctx, db, hourClean+5*hourMS)

	rows, _, available, err := repo.LoadRows(ctx, Filter{
		FromMS:        hourPure,
		ToMS:          hourClean + 2*hourMS,
		IncludeFailed: true,
	})
	if err != nil || !available {
		t.Fatalf("load rows after post-repair catch-up: available=%v err=%v", available, err)
	}
	if got := callsFor(rows, hourPure, "gpt-5.6-sol", false); got != 10 {
		t.Fatalf("hourPure gpt-5.6-sol calls = %d, want 10", got)
	}
	if got := callsFor(rows, hourMixed, "gpt-5.6-sol", false); got != 90 {
		t.Fatalf("hourMixed gpt-5.6-sol calls = %d, want 90 (89 + 1)", got)
	}
	if got := callsFor(rows, hourClean+hourMS, "gpt-5.6-sol", false); got != 1 {
		t.Fatalf("new hour gpt-5.6-sol calls = %d, want 1", got)
	}
}

func TestRepairHourlyIdentityRespectsFrontierCoverageBoundAndSkew(t *testing.T) {
	ctx := context.Background()
	db := openRepairTestDB(t)
	events := usageevent.New(db)
	repo := New(db)
	pricingRepo := usagepricing.New(db)

	hourBase := time.Date(2026, 9, 3, 10, 0, 0, 0, time.UTC).UnixMilli()
	hourFrontier := hourBase + hourMS

	// Seed 2 events in hourBase and 3 events in hourFrontier, then catch up both rollups.
	initial := []usage.Event{
		repairTestEvent("f-base-1", hourBase+1000, "gpt-5.6-sol", 100, 50, false),
		repairTestEvent("f-base-2", hourBase+2000, "gpt-5.6-sol", 100, 50, false),
		repairTestEvent("f-curr-1", hourFrontier+1000, "gpt-5.6-sol", 200, 100, false),
		repairTestEvent("f-curr-2", hourFrontier+2000, "gpt-5.6-sol", 200, 100, false),
		repairTestEvent("f-curr-3", hourFrontier+3000, "gpt-5.6-sol", 200, 100, false),
	}
	if _, err := events.InsertBatch(ctx, initial); err != nil {
		t.Fatalf("insert initial events: %v", err)
	}
	catchUpCoreAndPricing(t, ctx, db, hourFrontier+hourMS)

	covBefore, err := repo.State(ctx)
	if err != nil {
		t.Fatalf("read initial coverage: %v", err)
	}

	// Case A: Insert newer unaggregated events (id > core.coverage_event_id) in the SAME hour as a drifted bucket.
	// Neither core nor pricing has caught up to these 2 new events yet.
	unaggregated := []usage.Event{
		repairTestEvent("f-unagg-1", hourFrontier+4000, "gpt-5.6-sol", 500, 250, false),
		repairTestEvent("f-unagg-2", hourFrontier+5000, "gpt-5.6-sol", 500, 250, false),
	}
	if _, err := events.InsertBatch(ctx, unaggregated); err != nil {
		t.Fatalf("insert unaggregated frontier events: %v", err)
	}

	// Introduce stale -tw model in hourFrontier (covering only the 3 aggregated events).
	if _, err := db.ExecContext(ctx, `update usage_hourly_aggregate_v1
		set model = 'gpt-5.6-sol-tw'
		where bucket_ms = ? and model = 'gpt-5.6-sol'`, hourFrontier); err != nil {
		t.Fatalf("seed stale frontier row: %v", err)
	}

	resA, err := repo.RepairHourlyIdentity(ctx, HourlyIdentityRepairOptions{
		DryRun: false,
		NowMS:  hourFrontier + 2*hourMS,
	})
	if err != nil {
		t.Fatalf("repair frontier bucket with unaggregated tail: %v", err)
	}
	if resA.DriftedBuckets != 1 || resA.RepairedBuckets != 1 || resA.UnrepairableBuckets != 0 {
		t.Fatalf("case A result = %+v", resA)
	}
	if resA.Buckets[0].CallsBefore != 3 || resA.Buckets[0].CallsAfter != 3 ||
		resA.Buckets[0].TokensBefore != 900 || resA.Buckets[0].TokensAfter != 900 {
		t.Fatalf("case A must recompute strictly id <= coverage_event_id: %+v", resA.Buckets[0])
	}

	covAfterA, err := repo.State(ctx)
	if err != nil {
		t.Fatalf("read coverage after case A: %v", err)
	}
	if covAfterA.CoverageEventID != covBefore.CoverageEventID {
		t.Fatalf("coverage_event_id changed: got %d want %d", covAfterA.CoverageEventID, covBefore.CoverageEventID)
	}

	// Subsequent CatchUp must add the 2 newer events exactly once (3 + 2 = 5 calls, 900 + 1500 = 2400 tokens).
	catchUpCoreAndPricing(t, ctx, db, hourFrontier+3*hourMS)
	var finalCalls, finalTokens int64
	if err := db.QueryRowContext(ctx, `select calls, total_tokens
		from usage_hourly_aggregate_v1
		where bucket_ms = ? and model = 'gpt-5.6-sol'`, hourFrontier).Scan(&finalCalls, &finalTokens); err != nil {
		t.Fatalf("query final frontier row: %v", err)
	}
	if finalCalls != 5 || finalTokens != 2400 {
		t.Fatalf("final frontier totals = calls:%d tokens:%d, want calls:5 tokens:2400", finalCalls, finalTokens)
	}

	// Case B: Pricing coverage ahead of core coverage on hourFrontier, while hourBase has stale -tw drift.
	if _, err := events.InsertBatch(ctx, []usage.Event{
		repairTestEvent("f-skew-1", hourFrontier+6000, "gpt-5.6-sol", 100, 100, false),
	}); err != nil {
		t.Fatalf("insert skew event: %v", err)
	}
	// Advance ONLY pricing rollup so pricing.coverage_event_id > core.coverage_event_id while both are ready.
	for {
		pRes, err := pricingRepo.CatchUp(ctx, 100, hourFrontier+4*hourMS)
		if err != nil {
			t.Fatalf("advance pricing rollup: %v", err)
		}
		if !pRes.Pending {
			break
		}
	}
	if _, err := db.ExecContext(ctx, `update usage_hourly_aggregate_v1
		set model = 'gpt-5.6-sol-tw'
		where bucket_ms = ? and model = 'gpt-5.6-sol'`, hourBase); err != nil {
		t.Fatalf("seed stale base row: %v", err)
	}

	resB, err := repo.RepairHourlyIdentity(ctx, HourlyIdentityRepairOptions{
		DryRun: false,
		NowMS:  hourFrontier + 5*hourMS,
	})
	if err != nil {
		t.Fatalf("repair under frontier skew: %v", err)
	}
	if resB.DriftedBuckets != 2 || resB.RepairedBuckets != 1 || resB.UnrepairableBuckets != 1 || len(resB.Buckets) != 2 {
		t.Fatalf("case B result = %+v", resB)
	}
	if resB.Buckets[0].BucketMS != hourBase || resB.Buckets[0].Status != RepairBucketStatusRepaired {
		t.Fatalf("case B historical bucket = %+v, want repaired", resB.Buckets[0])
	}
	if resB.Buckets[1].BucketMS != hourFrontier ||
		resB.Buckets[1].Status != RepairBucketStatusUnrepairable ||
		resB.Buckets[1].Reason != RepairReasonFrontierCoverageMismatch {
		t.Fatalf("case B frontier bucket = %+v, want unrepairable frontier_coverage_mismatch", resB.Buckets[1])
	}
	// Confirm hourFrontier remained untouched at 5 calls.
	if err := db.QueryRowContext(ctx, `select calls from usage_hourly_aggregate_v1 where bucket_ms = ? and model = 'gpt-5.6-sol'`, hourFrontier).Scan(&finalCalls); err != nil {
		t.Fatalf("read untouched frontier calls: %v", err)
	}
	if finalCalls != 5 {
		t.Fatalf("frontier bucket modified during skew: calls=%d want 5", finalCalls)
	}
}

func seedArchiveDeletionFixture(
	t *testing.T,
	ctx context.Context,
	db *sql.DB,
	runID string,
	eventIDs []int64,
	populateProjection bool,
) {
	t.Helper()
	nowMS := time.Date(2026, 9, 5, 0, 0, 0, 0, time.UTC).UnixMilli()
	var maxEventID int64
	var minTS, maxTS int64
	for _, id := range eventIDs {
		if id > maxEventID {
			maxEventID = id
		}
		var ts int64
		if err := db.QueryRowContext(ctx, `select timestamp_ms from usage_events where id = ?`, id).Scan(&ts); err != nil {
			t.Fatalf("lookup event %d timestamp: %v", id, err)
		}
		if minTS == 0 || ts < minTS {
			minTS = ts
		}
		if ts > maxTS {
			maxTS = ts
		}
	}

	if populateProjection {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin projection seed tx: %v", err)
		}
		var latestID int64
		if err := tx.QueryRowContext(ctx, `select coalesce(max(id), 0) from usage_events`).Scan(&latestID); err != nil {
			_ = tx.Rollback()
			t.Fatalf("latest event id: %v", err)
		}
		if err := usageprojection.UpsertEventRange(ctx, tx, 0, latestID, nowMS); err != nil {
			_ = tx.Rollback()
			t.Fatalf("upsert projection range: %v", err)
		}
		if _, err := tx.ExecContext(ctx, `update usage_monitoring_rollup_state set
			schema_version = 1,
			structure_revision = ?,
			status = 'ready',
			backfill_last_event_id = ?,
			coverage_event_id = ?,
			target_event_id = ?,
			updated_at_ms = ?
			where rollup_name = 'projection_v1'`,
			usageidentity.MonitoringProjectionStructureRevision(),
			latestID, latestID, latestID, nowMS,
		); err != nil {
			_ = tx.Rollback()
			t.Fatalf("update projection state: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit projection seed: %v", err)
		}
	}

	if _, err := db.ExecContext(ctx, `insert into usage_archive_runs (
		id, mode, schema_version, format, status, cutoff_timestamp_ms, target_event_id,
		event_count, archived_event_count, deleted_event_count, created_at_ms, updated_at_ms
	) values (?, 'manual', 1, 'gzip-jsonl-v1', 'completed', ?, ?, ?, ?, ?, ?, ?)`,
		runID, maxTS+1, maxEventID, len(eventIDs), len(eventIDs), len(eventIDs), nowMS, nowMS,
	); err != nil {
		t.Fatalf("insert archive run: %v", err)
	}
	if _, err := db.ExecContext(ctx, `insert into usage_archive_segments (
		run_id, sequence, status, file_name, first_event_id, last_event_id,
		min_timestamp_ms, max_timestamp_ms, event_count, uncompressed_bytes, compressed_bytes,
		content_sha256, event_hash_digest, created_at_ms, verified_at_ms
	) values (?, 1, 'verified', ?, ?, ?, ?, ?, ?, 100, 50, 'sha', 'digest', ?, ?)`,
		runID, runID+"-0001.jsonl.gz", eventIDs[0], maxEventID, minTS, maxTS, len(eventIDs), nowMS, nowMS,
	); err != nil {
		t.Fatalf("insert archive segment: %v", err)
	}

	for _, id := range eventIDs {
		var eventHash string
		var ts int64
		if err := db.QueryRowContext(ctx, `select event_hash, timestamp_ms from usage_events where id = ?`, id).Scan(&eventHash, &ts); err != nil {
			t.Fatalf("read event %d for archive ref: %v", id, err)
		}
		if _, err := db.ExecContext(ctx, `insert into usage_archive_event_refs (
			event_hash, run_id, segment_sequence, raw_event_id, timestamp_ms, archived_at_ms, raw_deleted_at_ms
		) values (?, ?, 1, ?, ?, ?, ?)`, eventHash, runID, id, ts, nowMS, nowMS); err != nil {
			t.Fatalf("insert archive ref for %d: %v", id, err)
		}
		if _, err := db.ExecContext(ctx, `update usage_event_identity_ledger set raw_event_id = null where event_hash = ?`, eventHash); err != nil {
			t.Fatalf("clear ledger raw_event_id for %d: %v", id, err)
		}
		if _, err := db.ExecContext(ctx, `delete from usage_events where id = ?`, id); err != nil {
			t.Fatalf("delete raw event %d: %v", id, err)
		}
	}
}

func TestRepairHourlyIdentityRetainedProjectionModeSucceedsAndDeduplicates(t *testing.T) {
	ctx := context.Background()
	db := openRepairTestDB(t)
	events := usageevent.New(db)
	repo := New(db)

	hourDeleted := time.Date(2026, 9, 4, 8, 0, 0, 0, time.UTC).UnixMilli()
	hourMixed := hourDeleted + hourMS

	ev1 := repairTestEvent("ret-del-1", hourDeleted+1000, "gpt-5.6-sol", 1000, 400, false)
	ev2 := repairTestEvent("ret-del-2", hourDeleted+2000, "gpt-5.6-sol", 500, 200, false)
	ev3 := repairTestEvent("ret-mix-del", hourMixed+1000, "gpt-5.6-sol", 300, 100, false)
	ev4 := repairTestEvent("ret-mix-live", hourMixed+2000, "gpt-5.6-sol", 700, 300, false)
	if _, err := events.InsertBatch(ctx, []usage.Event{ev1, ev2, ev3, ev4}); err != nil {
		t.Fatalf("insert events: %v", err)
	}
	catchUpCoreAndPricing(t, ctx, db, hourMixed+hourMS)

	// Archive-delete ev1, ev2, ev3 while keeping valid projection; ev4 stays live.
	seedArchiveDeletionFixture(t, ctx, db, strings.Repeat("b", 32), []int64{1, 2, 3}, true)

	// Re-import ev2 into usage_events (live copy coexisting with archived ref) and advance catch-up
	// to verify deduplication in retained_projection mode.
	if _, err := events.InsertBatch(ctx, []usage.Event{ev2}); err != nil {
		t.Fatalf("re-import archived event: %v", err)
	}
	catchUpCoreAndPricing(t, ctx, db, hourMixed+2*hourMS)

	// Introduce stale -tw rows in both hours.
	if _, err := db.ExecContext(ctx, `update usage_hourly_aggregate_v1
		set model = 'gpt-5.6-sol-tw'
		where bucket_ms in (?, ?) and model = 'gpt-5.6-sol'`, hourDeleted, hourMixed); err != nil {
		t.Fatalf("seed stale rows: %v", err)
	}

	result, err := repo.RepairHourlyIdentity(ctx, HourlyIdentityRepairOptions{
		DryRun: false,
		NowMS:  hourMixed + 3*hourMS,
	})
	if err != nil {
		t.Fatalf("retained projection repair: %v", err)
	}
	if result.SourceMode != RepairSourceModeRetainedProjection ||
		result.DriftedBuckets != 2 || result.RepairedBuckets != 2 || result.UnrepairableBuckets != 0 {
		t.Fatalf("retained projection result = %+v", result)
	}
	if result.Buckets[0].BucketMS != hourDeleted || result.Buckets[0].CallsAfter != 2 || result.Buckets[0].TokensAfter != 2100 {
		t.Fatalf("deleted+reimported hour must not double-count: %+v", result.Buckets[0])
	}
	if result.Buckets[1].BucketMS != hourMixed || result.Buckets[1].CallsAfter != 2 || result.Buckets[1].TokensAfter != 1400 {
		t.Fatalf("mixed live+deleted hour = %+v", result.Buckets[1])
	}
}

func TestRepairHourlyIdentityFailsClosedWhenRetainedProjectionIncomplete(t *testing.T) {
	ctx := context.Background()
	db := openRepairTestDB(t)
	events := usageevent.New(db)
	repo := New(db)

	hourDeleted := time.Date(2026, 9, 4, 12, 0, 0, 0, time.UTC).UnixMilli()
	if _, err := events.InsertBatch(ctx, []usage.Event{
		repairTestEvent("fc-1", hourDeleted+1000, "gpt-5.6-sol", 1000, 500, false),
	}); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	catchUpCoreAndPricing(t, ctx, db, hourDeleted+hourMS)

	// Delete raw event WITHOUT populating usage_monitoring_event_projection_v1.
	seedArchiveDeletionFixture(t, ctx, db, strings.Repeat("c", 32), []int64{1}, false)

	if _, err := db.ExecContext(ctx, `update usage_hourly_aggregate_v1
		set model = 'gpt-5.6-sol-tw'
		where bucket_ms = ?`, hourDeleted); err != nil {
		t.Fatalf("seed stale row: %v", err)
	}

	for _, dryRun := range []bool{true, false} {
		_, err := repo.RepairHourlyIdentity(ctx, HourlyIdentityRepairOptions{
			DryRun: dryRun,
			NowMS:  hourDeleted + 2*hourMS,
		})
		if !errors.Is(err, ErrHourlyIdentityRepairSourceIncomplete) {
			t.Fatalf("dryRun=%t error = %v, want ErrHourlyIdentityRepairSourceIncomplete", dryRun, err)
		}
	}

	// Confirm 0 rows were modified.
	var modelAfter string
	if err := db.QueryRowContext(ctx, `select model from usage_hourly_aggregate_v1 where bucket_ms = ?`, hourDeleted).Scan(&modelAfter); err != nil {
		t.Fatalf("read untouched model: %v", err)
	}
	if modelAfter != "gpt-5.6-sol-tw" {
		t.Fatalf("fail-closed repair modified row: model = %q", modelAfter)
	}
}

func TestRepairHourlyIdentityMarksNonConservedAndPricingDriftBucketsUnrepairable(t *testing.T) {
	ctx := context.Background()
	db := openRepairTestDB(t)
	events := usageevent.New(db)
	repo := New(db)

	hourConservation := time.Date(2026, 9, 5, 1, 0, 0, 0, time.UTC).UnixMilli()
	hourPricingDrift := hourConservation + hourMS

	if _, err := events.InsertBatch(ctx, []usage.Event{
		repairTestEvent("nc-1", hourConservation+1000, "gpt-5.6-sol", 100, 50, false),
		repairTestEvent("nc-2", hourConservation+2000, "gpt-5.6-sol", 100, 50, false),
		repairTestEvent("pd-1", hourPricingDrift+1000, "gpt-5.6-sol", 200, 100, false),
	}); err != nil {
		t.Fatalf("insert events: %v", err)
	}
	catchUpCoreAndPricing(t, ctx, db, hourPricingDrift+hourMS)

	// Hour 1: core has wrong total calls (1 instead of 2) -> total_conservation_mismatch.
	if _, err := db.ExecContext(ctx, `update usage_hourly_aggregate_v1
		set model = 'gpt-5.6-sol-tw', calls = 1, total_tokens = 150
		where bucket_ms = ?`, hourConservation); err != nil {
		t.Fatalf("corrupt conservation bucket: %v", err)
	}
	// Hour 2: pricing rollup itself is drifted (wrong model name) while core matches raw -> pricing_rollup_mismatch.
	if _, err := db.ExecContext(ctx, `update usage_pricing_hourly_rollups_v1
		set model = 'gpt-5.6-sol-drifted-pricing'
		where bucket_ms = ?`, hourPricingDrift); err != nil {
		t.Fatalf("corrupt pricing bucket: %v", err)
	}

	result, err := repo.RepairHourlyIdentity(ctx, HourlyIdentityRepairOptions{
		DryRun: false,
		NowMS:  hourPricingDrift + 2*hourMS,
	})
	if err != nil {
		t.Fatalf("repair with unrepairable buckets: %v", err)
	}
	if result.DriftedBuckets != 2 || result.RepairedBuckets != 0 || result.UnrepairableBuckets != 2 || len(result.Buckets) != 2 {
		t.Fatalf("result = %+v", result)
	}
	if result.Buckets[0].BucketMS != hourConservation ||
		result.Buckets[0].Status != RepairBucketStatusUnrepairable ||
		result.Buckets[0].Reason != RepairReasonTotalConservationMismatch {
		t.Fatalf("bucket[0] = %+v, want total_conservation_mismatch", result.Buckets[0])
	}
	if result.Buckets[1].BucketMS != hourPricingDrift ||
		result.Buckets[1].Status != RepairBucketStatusUnrepairable ||
		result.Buckets[1].Reason != RepairReasonPricingRollupMismatch {
		t.Fatalf("bucket[1] = %+v, want pricing_rollup_mismatch", result.Buckets[1])
	}

	// Confirm neither bucket was modified.
	var model1 string
	if err := db.QueryRowContext(ctx, `select model from usage_hourly_aggregate_v1 where bucket_ms = ?`, hourConservation).Scan(&model1); err != nil {
		t.Fatalf("read bucket 1: %v", err)
	}
	if model1 != "gpt-5.6-sol-tw" {
		t.Fatalf("unrepairable conservation bucket was modified: model = %q", model1)
	}
}

func TestRepairHourlyIdentityEnforcesLocksPreconditionsBoundsAndMultiBandPricing(t *testing.T) {
	ctx := context.Background()
	db := openRepairTestDB(t)
	events := usageevent.New(db)
	repo := New(db)
	prices := modelprice.New(db)

	// Configure multi-band context tier pricing so one core row maps to two pricing band rows.
	if err := prices.ReplaceAll(ctx, map[string]model.ModelPrice{
		"gpt-5.6-sol": {
			Prompt:           1.0,
			PromptConfigured: true,
			ContextTiers: []model.ModelPriceContextTier{{
				ThresholdTokens:  200_000,
				Prompt:           2.0,
				PromptConfigured: true,
			}},
		},
	}); err != nil {
		t.Fatalf("save tiered prices: %v", err)
	}

	hour1 := time.Date(2026, 9, 6, 1, 0, 0, 0, time.UTC).UnixMilli()
	hour2 := hour1 + hourMS
	hourMultiBand := hour2 + hourMS

	if _, err := events.InsertBatch(ctx, []usage.Event{
		repairTestEvent("b-1", hour1+1000, "gpt-5.6-sol", 1_000, 500, false),
		repairTestEvent("b-2", hour2+1000, "gpt-5.6-sol", 2_000, 500, false),
		repairTestEvent("mb-short", hourMultiBand+1000, "gpt-5.6-sol", 50_000, 500, false),
		repairTestEvent("mb-long", hourMultiBand+2000, "gpt-5.6-sol", 250_000, 1000, false),
	}); err != nil {
		t.Fatalf("insert events: %v", err)
	}

	// Before catch-up, pricing rollup is pending -> ErrHourlyIdentityRepairNotReady.
	if _, err := repo.RepairHourlyIdentity(ctx, HourlyIdentityRepairOptions{DryRun: true}); !errors.Is(err, ErrHourlyIdentityRepairNotReady) {
		t.Fatalf("pending pricing error = %v, want ErrHourlyIdentityRepairNotReady", err)
	}

	catchUpCoreAndPricing(t, ctx, db, hourMultiBand+hourMS)

	// Confirm multi-band pricing hour has 2 pricing rows and is NOT flagged as drifted.
	var pricingBandRows int
	if err := db.QueryRowContext(ctx, `select count(*) from usage_pricing_hourly_rollups_v1 where bucket_ms = ?`, hourMultiBand).Scan(&pricingBandRows); err != nil {
		t.Fatalf("count pricing band rows: %v", err)
	}
	if pricingBandRows != 2 {
		t.Fatalf("multi-band pricing rows = %d, want 2", pricingBandRows)
	}

	// Seed stale rows in hour1 and hour2.
	if _, err := db.ExecContext(ctx, `update usage_hourly_aggregate_v1
		set model = 'gpt-5.6-sol-tw'
		where bucket_ms in (?, ?)`, hour1, hour2); err != nil {
		t.Fatalf("seed stale rows: %v", err)
	}

	// Validate invalid options are rejected.
	for _, invalid := range []HourlyIdentityRepairOptions{
		{FromMS: -1},
		{ToMS: -1},
		{FromMS: hour2, ToMS: hour2},
		{FromMS: hour2, ToMS: hour1},
		{MaxBuckets: -1},
	} {
		if _, err := repo.RepairHourlyIdentity(ctx, invalid); !errors.Is(err, ErrHourlyIdentityRepairInvalidRequest) {
			t.Fatalf("invalid opts %+v error = %v, want ErrHourlyIdentityRepairInvalidRequest", invalid, err)
		}
	}

	// Validate cache-accounting-v2 persisted revision is accepted.
	persistedRev := StructureRevision + CacheAccountingV2RevisionMarker(hour1, 4)
	if _, err := db.ExecContext(ctx, `update usage_hourly_aggregate_state set structure_revision = ? where aggregate_name = ?`, persistedRev, AggregateName); err != nil {
		t.Fatalf("set cache-accounting-v2 revision: %v", err)
	}
	if _, err := db.ExecContext(ctx, `insert or replace into settings (key, value, updated_at_ms) values (?, ?, ?)`,
		usageCacheAccountingAggregateRevisionKey, persistedRev, hourMultiBand+hourMS); err != nil {
		t.Fatalf("persist aggregate revision setting: %v", err)
	}

	// Active maintenance lock must block apply (dry_run: false).
	lockRunID := strings.Repeat("d", 32)
	if _, err := db.ExecContext(ctx, `insert into usage_archive_runs (
		id, mode, schema_version, format, status, cutoff_timestamp_ms, target_event_id,
		event_count, created_at_ms, updated_at_ms
	) values (?, 'manual', 1, 'gzip-jsonl-v1', 'archiving', ?, 1, 1, 1, 1)`, lockRunID, hour1); err != nil {
		t.Fatalf("insert lock archive run: %v", err)
	}
	if _, err := db.ExecContext(ctx, `insert into usage_maintenance_locks (
		name, run_id, operation, acquired_at_ms, updated_at_ms
	) values ('usage_archive', ?, 'archive', 1, 1)`, lockRunID); err != nil {
		t.Fatalf("insert maintenance lock: %v", err)
	}
	if _, err := repo.RepairHourlyIdentity(ctx, HourlyIdentityRepairOptions{DryRun: false}); !errors.Is(err, ErrHourlyIdentityRepairMaintenanceLocked) {
		t.Fatalf("locked apply error = %v, want ErrHourlyIdentityRepairMaintenanceLocked", err)
	}
	if _, err := db.ExecContext(ctx, `delete from usage_maintenance_locks`); err != nil {
		t.Fatalf("clear lock: %v", err)
	}
	// Active archive run status ('archiving') without lock row must still block apply.
	if _, err := repo.RepairHourlyIdentity(ctx, HourlyIdentityRepairOptions{DryRun: false}); !errors.Is(err, ErrHourlyIdentityRepairMaintenanceLocked) {
		t.Fatalf("active archive run apply error = %v, want ErrHourlyIdentityRepairMaintenanceLocked", err)
	}
	if _, err := db.ExecContext(ctx, `delete from usage_archive_runs where id = ?`, lockRunID); err != nil {
		t.Fatalf("delete lock archive run: %v", err)
	}

	// Range filter + max_buckets bound: repair only hour1 via max_buckets=1, verify multi-band hour is untouched/clean.
	bounded, err := repo.RepairHourlyIdentity(ctx, HourlyIdentityRepairOptions{
		DryRun:     false,
		FromMS:     hour1,
		ToMS:       hourMultiBand + hourMS,
		MaxBuckets: 1,
		NowMS:      hourMultiBand + 2*hourMS,
	})
	if err != nil {
		t.Fatalf("bounded apply: %v", err)
	}
	if bounded.InspectedBuckets != 3 || bounded.DriftedBuckets != 2 || bounded.RepairedBuckets != 1 || len(bounded.Buckets) != 1 {
		t.Fatalf("bounded result = %+v", bounded)
	}
	if bounded.Buckets[0].BucketMS != hour1 || !reflect.DeepEqual(bounded.Buckets[0].BeforeModels, []string{"gpt-5.6-sol-tw (billing=gpt-5.6-sol)"}) ||
		!reflect.DeepEqual(bounded.Buckets[0].AfterModels, []string{"gpt-5.6-sol"}) {
		t.Fatalf("bounded bucket[0] = %+v", bounded.Buckets[0])
	}

	// Second call scoped to [hour2, hourMultiBand) repairs hour2 cleanly.
	second, err := repo.RepairHourlyIdentity(ctx, HourlyIdentityRepairOptions{
		DryRun: false,
		FromMS: hour2,
		ToMS:   hourMultiBand,
		NowMS:  hourMultiBand + 3*hourMS,
	})
	if err != nil {
		t.Fatalf("second range apply: %v", err)
	}
	if second.InspectedBuckets != 1 || second.DriftedBuckets != 1 || second.RepairedBuckets != 1 || second.Buckets[0].BucketMS != hour2 {
		t.Fatalf("second range result = %+v", second)
	}
}

func TestRepairHourlyIdentityPreservesAllSixteenConservedMetrics(t *testing.T) {
	ctx := context.Background()
	db := openRepairTestDB(t)
	events := usageevent.New(db)
	repo := New(db)

	bucketMS := time.Date(2026, 9, 7, 14, 0, 0, 0, time.UTC).UnixMilli()
	longInput := int64(250_000)
	zeroLatency := int64(0)
	posLatency := int64(420)
	shortInput := int64(1_000)
	zeroInput := int64(0)

	batch := []usage.Event{
		{
			EventHash:                  canonicalAggregateHash("metrics-long-ok"),
			TimestampMS:                bucketMS + 1000,
			Timestamp:                  time.UnixMilli(bucketMS + 1000).UTC().Format(time.RFC3339Nano),
			Provider:                   "anthropic",
			Model:                      "gpt-5.6-sol",
			RequestedModel:             "gpt-5.6-sol",
			ResolvedModel:              "gpt-5.6-sol",
			ServiceTier:                "priority",
			InputTokens:                longInput,
			OutputTokens:               4_000,
			ReasoningTokens:            1_200,
			CachedTokens:               30_000,
			CacheReadTokens:            12_000,
			CacheCreationTokens:        5_000,
			NormalizedTotalInputTokens: longInput,
			TotalTokens:                254_000,
			LatencyMS:                  &posLatency,
			Failed:                     false,
			CreatedAtMS:                bucketMS + 1001,
		},
		{
			EventHash:                  canonicalAggregateHash("metrics-zero-token"),
			TimestampMS:                bucketMS + 2000,
			Timestamp:                  time.UnixMilli(bucketMS + 2000).UTC().Format(time.RFC3339Nano),
			Provider:                   "anthropic",
			Model:                      "gpt-5.6-sol",
			RequestedModel:             "gpt-5.6-sol",
			ResolvedModel:              "gpt-5.6-sol",
			ServiceTier:                "priority",
			InputTokens:                zeroInput,
			OutputTokens:               0,
			NormalizedTotalInputTokens: zeroInput,
			TotalTokens:                0,
			LatencyMS:                  &zeroLatency,
			Failed:                     false,
			CreatedAtMS:                bucketMS + 2001,
		},
		{
			EventHash:                  canonicalAggregateHash("metrics-failed"),
			TimestampMS:                bucketMS + 3000,
			Timestamp:                  time.UnixMilli(bucketMS + 3000).UTC().Format(time.RFC3339Nano),
			Provider:                   "anthropic",
			Model:                      "gpt-5.6-sol",
			RequestedModel:             "gpt-5.6-sol",
			ResolvedModel:              "gpt-5.6-sol",
			ServiceTier:                "priority",
			InputTokens:                shortInput,
			OutputTokens:               0,
			NormalizedTotalInputTokens: shortInput,
			TotalTokens:                shortInput,
			LatencyMS:                  nil,
			Failed:                     true,
			CreatedAtMS:                bucketMS + 3001,
		},
	}
	if _, err := events.InsertBatch(ctx, batch); err != nil {
		t.Fatalf("insert rich metric events: %v", err)
	}
	catchUpCoreAndPricing(t, ctx, db, bucketMS+hourMS)

	txRead, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin baseline read tx: %v", err)
	}
	wantRows, err := loadCoreBucketRowsTx(ctx, txRead, bucketMS)
	_ = txRead.Rollback()
	if err != nil || len(wantRows) != 2 {
		t.Fatalf("baseline rows = %#v err=%v", wantRows, err)
	}

	if _, err := db.ExecContext(ctx, `update usage_hourly_aggregate_v1
		set model = 'gpt-5.6-sol-tw'
		where bucket_ms = ?`, bucketMS); err != nil {
		t.Fatalf("seed stale rich metric rows: %v", err)
	}

	res, err := repo.RepairHourlyIdentity(ctx, HourlyIdentityRepairOptions{
		DryRun: false,
		NowMS:  bucketMS + 2*hourMS,
	})
	if err != nil {
		t.Fatalf("repair rich metric rows: %v", err)
	}
	if res.RepairedBuckets != 1 || res.UnrepairableBuckets != 0 {
		t.Fatalf("rich metric repair result = %+v", res)
	}

	txAfter, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin post-repair read tx: %v", err)
	}
	gotRows, err := loadCoreBucketRowsTx(ctx, txAfter, bucketMS)
	_ = txAfter.Rollback()
	if err != nil {
		t.Fatalf("load post-repair rows: %v", err)
	}
	if !reflect.DeepEqual(gotRows, wantRows) {
		t.Fatalf("repaired rows mismatch:\ngot:  %#v\nwant: %#v", gotRows, wantRows)
	}
}
