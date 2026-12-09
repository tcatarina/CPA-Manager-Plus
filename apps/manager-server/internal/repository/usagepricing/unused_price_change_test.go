package usagepricing_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/model"
	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usageaggregate"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usagepricing"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/store"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/testutil"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usage"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usageidentity"
)

func testEventHash(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

func openUsagePricingFixture(t *testing.T) (context.Context, *store.Store, *sql.DB) {
	t.Helper()
	ctx := context.Background()
	cfg := testutil.NewConfig(t)
	st := testutil.NewStore(t, cfg)
	rawDB, err := sqliterepo.Open(cfg.DBPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	return ctx, st, rawDB
}

func catchUpAllUsageDerived(t *testing.T, ctx context.Context, st *store.Store) {
	t.Helper()
	if _, err := st.CatchUpUsageHourlyAggregate(ctx, 100, 10_000); err != nil {
		t.Fatalf("CatchUpUsageHourlyAggregate: %v", err)
	}
	if _, err := st.CatchUpUsagePricing(ctx, 100, 10_000); err != nil {
		t.Fatalf("CatchUpUsagePricing: %v", err)
	}
	if _, err := st.CatchUpUsageMonitoringStats(ctx, 100, 10_000); err != nil {
		t.Fatalf("CatchUpUsageMonitoringStats: %v", err)
	}
	if _, err := st.CatchUpUsageMonitoringProjection(ctx, 100, 10_000); err != nil {
		t.Fatalf("CatchUpUsageMonitoringProjection: %v", err)
	}
}

func runPriceChangeCheckTx(
	t *testing.T,
	ctx context.Context,
	db *sql.DB,
	beforePrices map[string]model.ModelPrice,
	afterPrices map[string]model.ModelPrice,
	nowMS int64,
) error {
	t.Helper()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	beforeRev := model.ModelPriceStructureRevision(beforePrices)
	afterRev := model.ModelPriceStructureRevision(afterPrices)
	changedKeys := model.StructurallyChangedModelPriceKeys(beforePrices, afterPrices)
	if err := usagepricing.CheckAndAdvanceUnusedPriceStructureChangeTx(
		ctx,
		tx,
		beforeRev,
		afterRev,
		changedKeys,
		nowMS,
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit tx: %v", err)
	}
	return nil
}

func TestCheckAndAdvanceUnusedPriceStructureChange_StateA_ThreeArmDetection(t *testing.T) {
	for _, tc := range []struct {
		name         string
		event        usage.Event
		changedModel string
		wantRestamp  bool
	}{
		{
			name: "zero historical usage re-stamps in place",
			event: usage.Event{
				EventHash:      testEventHash("state-a-zero"),
				TimestampMS:    3_600_001,
				Timestamp:      "2026-01-01T01:00:00Z",
				Model:          "model-a",
				RequestedModel: "model-a",
				InputTokens:    100,
				OutputTokens:   50,
				TotalTokens:    150,
				CreatedAtMS:    3_600_001,
			},
			changedModel: "unused-model",
			wantRestamp:  true,
		},
		{
			name: "R1 resolved_model hit skips re-stamp so rebuild runs",
			event: usage.Event{
				EventHash:      testEventHash("state-a-r1"),
				TimestampMS:    3_600_001,
				Timestamp:      "2026-01-01T01:00:00Z",
				Model:          "model-a",
				RequestedModel: "model-a",
				ResolvedModel:  "target-alias",
				InputTokens:    100,
				OutputTokens:   50,
				TotalTokens:    150,
				CreatedAtMS:    3_600_001,
			},
			changedModel: "target-alias",
			wantRestamp:  false,
		},
		{
			name: "R2 analytics_model hit from requested_model reasoning suffix skips re-stamp",
			event: usage.Event{
				EventHash:      testEventHash("state-a-r2"),
				TimestampMS:    3_600_001,
				Timestamp:      "2026-01-01T01:00:00Z",
				Model:          "display-model",
				RequestedModel: "gpt-5.4(high)",
				InputTokens:    100,
				OutputTokens:   50,
				TotalTokens:    150,
				CreatedAtMS:    3_600_001,
			},
			changedModel: "gpt-5.4",
			wantRestamp:  false,
		},
		{
			name: "R3 exact requested_model hit skips re-stamp",
			event: usage.Event{
				EventHash:      testEventHash("state-a-r3"),
				TimestampMS:    3_600_001,
				Timestamp:      "2026-01-01T01:00:00Z",
				Model:          "display-model",
				RequestedModel: "gpt-5.4(high)",
				InputTokens:    100,
				OutputTokens:   50,
				TotalTokens:    150,
				CreatedAtMS:    3_600_001,
			},
			changedModel: "gpt-5.4(high)",
			wantRestamp:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, st, rawDB := openUsagePricingFixture(t)
			beforePrices := map[string]model.ModelPrice{
				"model-a": {Prompt: 1, Completion: 2},
			}
			if err := st.SaveModelPrices(ctx, beforePrices); err != nil {
				t.Fatalf("SaveModelPrices: %v", err)
			}
			if _, err := st.UsageEvents.InsertBatch(ctx, []usage.Event{tc.event}); err != nil {
				t.Fatalf("InsertBatch: %v", err)
			}
			catchUpAllUsageDerived(t, ctx, st)

			afterPrices := map[string]model.ModelPrice{
				"model-a":       {Prompt: 1, Completion: 2},
				tc.changedModel: {Prompt: 3, Completion: 4},
			}
			beforeFullRev := usageidentity.PricingStructureRevision(model.ModelPriceStructureRevision(beforePrices))
			afterFullRev := usageidentity.PricingStructureRevision(model.ModelPriceStructureRevision(afterPrices))

			if err := runPriceChangeCheckTx(t, ctx, rawDB, beforePrices, afterPrices, 20_000); err != nil {
				t.Fatalf("CheckAndAdvanceUnusedPriceStructureChangeTx: %v", err)
			}

			pricingState, err := st.UsagePricingState(ctx)
			if err != nil {
				t.Fatalf("UsagePricingState: %v", err)
			}
			statsState, err := st.UsageMonitoringState(ctx, "stats_v1")
			if err != nil {
				t.Fatalf("UsageMonitoringState: %v", err)
			}
			wantRev := beforeFullRev
			if tc.wantRestamp {
				wantRev = afterFullRev
			}
			if pricingState.StructureRevision != wantRev || pricingState.Status != "ready" {
				t.Fatalf("pricingState = %#v, want revision %q status ready", pricingState, wantRev)
			}
			if statsState.StructureRevision != wantRev || statsState.Status != "ready" {
				t.Fatalf("statsState = %#v, want revision %q status ready", statsState, wantRev)
			}
		})
	}
}

func TestCheckAndAdvanceUnusedPriceStructureChange_StateB_RetainedProjection(t *testing.T) {
	for _, tc := range []struct {
		name         string
		changedModel string
		wantRestamp  bool
	}{
		{
			name:         "unused model skips rebuild across deleted projection",
			changedModel: "unused-model",
			wantRestamp:  true,
		},
		{
			name:         "R2 analytics match in deleted projection forces rebuild",
			changedModel: "gpt-5.4",
			wantRestamp:  false,
		},
		{
			name:         "R3 requested_model match in deleted projection forces rebuild",
			changedModel: "gpt-5.4(high)",
			wantRestamp:  false,
		},
		{
			name:         "R1 resolved_model match in deleted projection forces rebuild",
			changedModel: "alias-target",
			wantRestamp:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, st, rawDB := openUsagePricingFixture(t)
			beforePrices := map[string]model.ModelPrice{
				"model-a": {Prompt: 1, Completion: 2},
			}
			if err := st.SaveModelPrices(ctx, beforePrices); err != nil {
				t.Fatalf("SaveModelPrices: %v", err)
			}
			if _, err := st.UsageEvents.InsertBatch(ctx, []usage.Event{
				{
					EventHash:      testEventHash("state-b-ev-1"),
					TimestampMS:    3_600_001,
					Timestamp:      "2026-01-01T01:00:00Z",
					Model:          "display-model",
					RequestedModel: "gpt-5.4(high)",
					ResolvedModel:  "alias-target",
					InputTokens:    100,
					OutputTokens:   50,
					TotalTokens:    150,
					CreatedAtMS:    3_600_001,
				},
			}); err != nil {
				t.Fatalf("InsertBatch: %v", err)
			}
			catchUpAllUsageDerived(t, ctx, st)

			if _, err := rawDB.Exec(`pragma foreign_keys = off`); err != nil {
				t.Fatalf("disable foreign keys: %v", err)
			}
			if _, err := rawDB.Exec(`insert into usage_archive_event_refs(
				event_hash, run_id, segment_sequence, raw_event_id, timestamp_ms, archived_at_ms, raw_deleted_at_ms
			) values(?, 'run-b', 1, 1, 3600001, 11000, 12000)`, testEventHash("state-b-ev-1")); err != nil {
				t.Fatalf("insert archive ref: %v", err)
			}
			if _, err := rawDB.Exec(`delete from usage_events where id = 1`); err != nil {
				t.Fatalf("delete raw event: %v", err)
			}

			afterPrices := map[string]model.ModelPrice{
				"model-a":       {Prompt: 1, Completion: 2},
				tc.changedModel: {Prompt: 3, Completion: 4},
			}
			beforeFullRev := usageidentity.PricingStructureRevision(model.ModelPriceStructureRevision(beforePrices))
			afterFullRev := usageidentity.PricingStructureRevision(model.ModelPriceStructureRevision(afterPrices))

			if err := runPriceChangeCheckTx(t, ctx, rawDB, beforePrices, afterPrices, 20_000); err != nil {
				t.Fatalf("CheckAndAdvanceUnusedPriceStructureChangeTx: %v", err)
			}

			pricingState, _ := st.UsagePricingState(ctx)
			statsState, _ := st.UsageMonitoringState(ctx, "stats_v1")
			wantRev := beforeFullRev
			if tc.wantRestamp {
				wantRev = afterFullRev
			}
			if pricingState.StructureRevision != wantRev || statsState.StructureRevision != wantRev {
				t.Fatalf("pricing=%q stats=%q, want %q", pricingState.StructureRevision, statsState.StructureRevision, wantRev)
			}
		})
	}
}

func TestCheckAndAdvanceUnusedPriceStructureChange_StateC_FailClosedPreconditionsAndMigration(t *testing.T) {
	setupIncompleteState := func(t *testing.T, mutate func(db *sql.DB, beforeFullRev string)) (context.Context, *store.Store, *sql.DB, map[string]model.ModelPrice, map[string]model.ModelPrice) {
		t.Helper()
		ctx, st, rawDB := openUsagePricingFixture(t)
		beforePrices := map[string]model.ModelPrice{
			"model-a": {Prompt: 1, Completion: 2},
		}
		if err := st.SaveModelPrices(ctx, beforePrices); err != nil {
			t.Fatalf("SaveModelPrices: %v", err)
		}
		if _, err := st.UsageEvents.InsertBatch(ctx, []usage.Event{
			{
				EventHash:      testEventHash("state-c-ev-1"),
				TimestampMS:    3_600_001,
				Timestamp:      "2026-01-01T01:00:00Z",
				Model:          "gpt-5.4",
				RequestedModel: "gpt-5.4",
				InputTokens:    100,
				OutputTokens:   50,
				TotalTokens:    150,
				CreatedAtMS:    3_600_001,
			},
		}); err != nil {
			t.Fatalf("InsertBatch: %v", err)
		}
		catchUpAllUsageDerived(t, ctx, st)

		if _, err := rawDB.Exec(`pragma foreign_keys = off`); err != nil {
			t.Fatalf("disable foreign keys: %v", err)
		}
		if _, err := rawDB.Exec(`insert into usage_archive_event_refs(
			event_hash, run_id, segment_sequence, raw_event_id, timestamp_ms, archived_at_ms, raw_deleted_at_ms
		) values(?, 'run-c', 1, 1, 3600001, 11000, 12000)`, testEventHash("state-c-ev-1")); err != nil {
			t.Fatalf("insert archive ref: %v", err)
		}
		if _, err := rawDB.Exec(`delete from usage_events where id = 1`); err != nil {
			t.Fatalf("delete raw event: %v", err)
		}
		// Make retained projection incomplete while keeping core/pricing/stats ready at event 1.
		if _, err := rawDB.Exec(`delete from usage_monitoring_event_projection_v1 where event_id = 1`); err != nil {
			t.Fatalf("delete projection row: %v", err)
		}

		beforeFullRev := usageidentity.PricingStructureRevision(model.ModelPriceStructureRevision(beforePrices))
		if mutate != nil {
			mutate(rawDB, beforeFullRev)
		}
		afterPrices := map[string]model.ModelPrice{
			"model-a":      {Prompt: 1, Completion: 2},
			"unused-model": {Prompt: 5, Completion: 6},
		}
		return ctx, st, rawDB, beforePrices, afterPrices
	}

	t.Run("allows with completed cache accounting migration revision marker", func(t *testing.T) {
		ctx, st, rawDB, beforePrices, afterPrices := setupIncompleteState(t, func(db *sql.DB, _ string) {
			migratedRev := usageaggregate.StructureRevision + usageaggregate.CacheAccountingV2RevisionMarker(5000, 1)
			if _, err := db.Exec(`update usage_hourly_aggregate_state set structure_revision = ? where aggregate_name = 'hourly_core'`, migratedRev); err != nil {
				t.Fatalf("update hourly_core revision: %v", err)
			}
			if _, err := db.Exec(`update usage_data_migrations set status = 'completed', started_at_ms = 5000, target_event_id = 1 where name = 'usage_cache_accounting_v2'`); err != nil {
				t.Fatalf("update migration: %v", err)
			}
			if _, err := db.Exec(`insert or replace into settings(key, value, updated_at_ms) values('usage_cache_accounting_v2_aggregate_revision', ?, 5000)`, migratedRev); err != nil {
				t.Fatalf("insert migration setting: %v", err)
			}
		})
		if err := runPriceChangeCheckTx(t, ctx, rawDB, beforePrices, afterPrices, 20_000); err != nil {
			t.Fatalf("expected bypass with valid migration marker, got %v", err)
		}
		afterFullRev := usageidentity.PricingStructureRevision(model.ModelPriceStructureRevision(afterPrices))
		pricingState, _ := st.UsagePricingState(ctx)
		statsState, _ := st.UsageMonitoringState(ctx, "stats_v1")
		if pricingState.StructureRevision != afterFullRev || statsState.StructureRevision != afterFullRev {
			t.Fatalf("expected re-stamped revision %q, got pricing=%q stats=%q", afterFullRev, pricingState.StructureRevision, statsState.StructureRevision)
		}
	})

	for _, tc := range []struct {
		name   string
		mutate func(db *sql.DB, beforeFullRev string)
	}{
		{
			name: "hourly_core not ready",
			mutate: func(db *sql.DB, _ string) {
				_, _ = db.Exec(`update usage_hourly_aggregate_state set status = 'rebuilding' where aggregate_name = 'hourly_core'`)
			},
		},
		{
			name: "hourly_core coverage below deleted ref",
			mutate: func(db *sql.DB, _ string) {
				_, _ = db.Exec(`update usage_hourly_aggregate_state set coverage_event_id = 0 where aggregate_name = 'hourly_core'`)
			},
		},
		{
			name: "hourly_core incompatible revision without completed migration",
			mutate: func(db *sql.DB, _ string) {
				migratedRev := usageaggregate.StructureRevision + usageaggregate.CacheAccountingV2RevisionMarker(5000, 1)
				_, _ = db.Exec(`update usage_hourly_aggregate_state set structure_revision = ? where aggregate_name = 'hourly_core'`, migratedRev)
				_, _ = db.Exec(`update usage_data_migrations set status = 'running' where name = 'usage_cache_accounting_v2'`)
			},
		},
		{
			name: "pricing_v1 not ready",
			mutate: func(db *sql.DB, _ string) {
				_, _ = db.Exec(`update usage_pricing_rollup_state set status = 'clearing' where rollup_name = 'pricing_v1'`)
			},
		},
		{
			name: "pricing_v1 coverage below deleted ref",
			mutate: func(db *sql.DB, _ string) {
				_, _ = db.Exec(`update usage_pricing_rollup_state set coverage_event_id = 0 where rollup_name = 'pricing_v1'`)
			},
		},
		{
			name: "stats_v1 clearing fails closed",
			mutate: func(db *sql.DB, _ string) {
				_, _ = db.Exec(`update usage_monitoring_rollup_state set status = 'clearing' where rollup_name = 'stats_v1'`)
			},
		},
		{
			name: "stats_v1 different revision fails closed",
			mutate: func(db *sql.DB, _ string) {
				_, _ = db.Exec(`update usage_monitoring_rollup_state set structure_revision = 'stale-rev' where rollup_name = 'stats_v1'`)
			},
		},
		{
			name: "stats_v1 coverage below deleted ref fails closed",
			mutate: func(db *sql.DB, _ string) {
				_, _ = db.Exec(`update usage_monitoring_rollup_state set coverage_event_id = 0 where rollup_name = 'stats_v1'`)
			},
		},
		{
			name: "partial usage_monitoring_event_projection_v1 match fails closed",
			mutate: func(db *sql.DB, _ string) {
				_, _ = db.Exec(`insert into usage_monitoring_event_projection_v1(
					event_id, timestamp_ms, search_text, account_key, provider, executor_type,
					model, requested_model, analytics_model, resolved_model, auth_index, source,
					source_hash, api_key_hash, account_snapshot, auth_label_snapshot,
					auth_file_snapshot, auth_provider_snapshot, auth_account_id_snapshot,
					auth_project_id_snapshot, reasoning_effort, service_tier, failed,
					latency_ms, input_tokens, output_tokens, reasoning_tokens, cached_tokens,
					cache_tokens, cache_read_tokens, cache_creation_tokens,
					normalized_total_input_tokens, total_tokens, header_quota_plan_type,
					header_error_kind, header_error_code, header_trace_id, updated_at_ms
				) values(
					99, 3600002, '', 'acc', 'codex', '', 'display-only', 'unused-model(high)',
					'unused-model', '', '', '', '', '', '', '', '', '', '', '', '', '', 0,
					0, 1, 1, 0, 0, 0, 0, 0, 1, 2, '', '', '', '', 1000
				)`)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _, rawDB, beforePrices, afterPrices := setupIncompleteState(t, tc.mutate)
			err := runPriceChangeCheckTx(t, ctx, rawDB, beforePrices, afterPrices, 20_000)
			if !errors.Is(err, usagepricing.ErrRetainedPricingHistoryIncomplete) {
				t.Fatalf("expected ErrRetainedPricingHistoryIncomplete, got %v", err)
			}
		})
	}

	t.Run("preserves SQL system error from hourly_core", func(t *testing.T) {
		ctx, _, rawDB, beforePrices, afterPrices := setupIncompleteState(t, func(db *sql.DB, _ string) {
			if _, err := db.Exec(`drop table usage_hourly_aggregate_state`); err != nil {
				t.Fatalf("drop usage_hourly_aggregate_state: %v", err)
			}
		})
		err := runPriceChangeCheckTx(t, ctx, rawDB, beforePrices, afterPrices, 20_000)
		if err == nil {
			t.Fatal("expected error when usage_hourly_aggregate_state dropped")
		}
		if errors.Is(err, usagepricing.ErrRetainedPricingHistoryIncomplete) {
			t.Fatalf("SQL system error misclassified as ErrRetainedPricingHistoryIncomplete: %v", err)
		}
	})
}
