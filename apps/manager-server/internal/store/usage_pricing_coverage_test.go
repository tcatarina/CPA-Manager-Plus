package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usagepricing"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usage"
)

type failingUsagePricingRecoveryRepository struct {
	usagepricing.Repository
	recoverErr error
	onRecover  func()
}

func (r *failingUsagePricingRecoveryRepository) LoadHourlyRowsFromEventsTx(
	ctx context.Context,
	tx *sql.Tx,
	filter usagepricing.HourlyFilter,
) ([]usagepricing.HourlyRow, error) {
	if r.onRecover != nil {
		r.onRecover()
	}
	if r.recoverErr != nil {
		return nil, r.recoverErr
	}
	return r.Repository.LoadHourlyRowsFromEventsTx(ctx, tx, filter)
}

func TestDiagnoseHourlyPricingCoverage(t *testing.T) {
	const hourMS = int64(time.Hour / time.Millisecond)

	coreRow := func(bucketMS int64, model, billingModel, serviceTier string, calls int64) UsageHourlyAggregateRow {
		return UsageHourlyAggregateRow{
			BucketMS:     bucketMS,
			Model:        model,
			BillingModel: billingModel,
			ServiceTier:  serviceTier,
			Calls:        calls,
			InputTokens:  calls * 100,
			TotalTokens:  calls * 100,
		}
	}
	pricingRow := func(bucketMS int64, model, billingModel, serviceTier string, calls int64) UsagePricingHourlyRow {
		return UsagePricingHourlyRow{
			BucketMS:     bucketMS,
			Model:        model,
			BillingModel: billingModel,
			ServiceTier:  serviceTier,
			Calls:        calls,
			InputTokens:  calls * 100,
			TotalTokens:  calls * 100,
		}
	}

	t.Run("empty slices", func(t *testing.T) {
		diag := diagnoseHourlyPricingCoverage(nil, nil)
		if diag.Reason != "coverage_mismatch" {
			t.Fatalf("reason = %q, want coverage_mismatch", diag.Reason)
		}
		if diag.AffectedFromMS != 0 || diag.AffectedToMS != 0 {
			t.Fatalf("affected range = [%d, %d), want [0, 0)", diag.AffectedFromMS, diag.AffectedToMS)
		}
		if len(diag.AffectedModels) != 0 {
			t.Fatalf("affected models = %#v, want empty", diag.AffectedModels)
		}
		if diag.Detail != "core_rows=0 pricing_rows=0 unmatched_core=0 unmatched_pricing=0 totals_mismatch=0" {
			t.Fatalf("detail = %q", diag.Detail)
		}
	})

	t.Run("unsorted buckets resolve min and max affected window", func(t *testing.T) {
		b1 := int64(1_800_000_000_000)
		b2 := b1 + hourMS
		b3 := b1 + 3*hourMS
		core := []UsageHourlyAggregateRow{
			coreRow(b3, "model-late", "model-late", "", 1),
			coreRow(b1, "model-early", "model-early", "", 1),
			coreRow(b2, "model-ok", "model-ok", "", 1),
		}
		prices := []UsagePricingHourlyRow{
			pricingRow(b2, "model-ok", "model-ok", "", 1),
		}
		diag := diagnoseHourlyPricingCoverage(core, prices)
		if diag.Reason != "pricing_rollup_incomplete" {
			t.Fatalf("reason = %q, want pricing_rollup_incomplete", diag.Reason)
		}
		if diag.AffectedFromMS != b1 || diag.AffectedToMS != b3+hourMS {
			t.Fatalf("affected window = [%d, %d), want [%d, %d)", diag.AffectedFromMS, diag.AffectedToMS, b1, b3+hourMS)
		}
		if !reflect.DeepEqual(diag.AffectedModels, []string{"model-early", "model-late"}) {
			t.Fatalf("affected models = %#v, want [model-early model-late]", diag.AffectedModels)
		}
	})

	t.Run("caps affected models and mismatch lists at 10 sorted entries", func(t *testing.T) {
		b1 := int64(1_800_000_000_000)
		var core []UsageHourlyAggregateRow
		var prices []UsagePricingHourlyRow
		for i := 12; i >= 1; i-- {
			core = append(core, coreRow(b1, fmt.Sprintf("core-%02d", i), "", "", 1))
			prices = append(prices, pricingRow(b1, fmt.Sprintf("price-%02d", i), "", "", 1))
		}
		diag := diagnoseHourlyPricingCoverage(core, prices)
		if diag.Reason != "model_identity_mismatch" {
			t.Fatalf("reason = %q, want model_identity_mismatch", diag.Reason)
		}
		if len(diag.AffectedModels) != 10 {
			t.Fatalf("len(affected models) = %d, want 10: %#v", len(diag.AffectedModels), diag.AffectedModels)
		}
		wantModels := []string{
			"core-01", "core-02", "core-03", "core-04", "core-05",
			"core-06", "core-07", "core-08", "core-09", "core-10",
		}
		if !reflect.DeepEqual(diag.AffectedModels, wantModels) {
			t.Fatalf("affected models = %#v, want %#v", diag.AffectedModels, wantModels)
		}
		if !strings.Contains(diag.Detail, "core_models=[core-01,core-02,core-03,core-04,core-05,core-06,core-07,core-08,core-09,core-10]") {
			t.Fatalf("unexpected detail: %q", diag.Detail)
		}
		if !strings.Contains(diag.Detail, "pricing_models=[price-01,price-02,price-03,price-04,price-05,price-06,price-07,price-08,price-09,price-10]") {
			t.Fatalf("unexpected detail: %q", diag.Detail)
		}
	})

	t.Run("metric_totals_mismatch", func(t *testing.T) {
		b1 := int64(1_800_000_000_000)
		diag := diagnoseHourlyPricingCoverage(
			[]UsageHourlyAggregateRow{coreRow(b1, "gpt-5", "gpt-5", "", 3)},
			[]UsagePricingHourlyRow{pricingRow(b1, "gpt-5", "gpt-5", "", 2)},
		)
		if diag.Reason != "metric_totals_mismatch" {
			t.Fatalf("reason = %q, want metric_totals_mismatch", diag.Reason)
		}
		if !reflect.DeepEqual(diag.AffectedModels, []string{"gpt-5"}) {
			t.Fatalf("affected models = %#v, want [gpt-5]", diag.AffectedModels)
		}
		if diag.Detail != "core_rows=1 pricing_rows=1 unmatched_core=0 unmatched_pricing=0 totals_mismatch=1" {
			t.Fatalf("detail = %q", diag.Detail)
		}
	})

	t.Run("pricing_rollup_incomplete", func(t *testing.T) {
		b1 := int64(1_800_000_000_000)
		diag := diagnoseHourlyPricingCoverage(
			[]UsageHourlyAggregateRow{
				coreRow(b1, "gpt-5", "gpt-5", "", 1),
				coreRow(b1+hourMS, "claude-4", "claude-4", "", 1),
			},
			[]UsagePricingHourlyRow{
				pricingRow(b1, "gpt-5", "gpt-5", "", 1),
			},
		)
		if diag.Reason != "pricing_rollup_incomplete" {
			t.Fatalf("reason = %q, want pricing_rollup_incomplete", diag.Reason)
		}
		if !reflect.DeepEqual(diag.AffectedModels, []string{"claude-4"}) {
			t.Fatalf("affected models = %#v, want [claude-4]", diag.AffectedModels)
		}
	})

	t.Run("extra pricing-only rows", func(t *testing.T) {
		b1 := int64(1_800_000_000_000)
		diag := diagnoseHourlyPricingCoverage(
			[]UsageHourlyAggregateRow{coreRow(b1, "gpt-5", "gpt-5", "", 1)},
			[]UsagePricingHourlyRow{
				pricingRow(b1, "gpt-5", "gpt-5", "", 1),
				pricingRow(b1, "orphan-model", "orphan-model", "", 1),
			},
		)
		if diag.Reason != "coverage_mismatch" {
			t.Fatalf("reason = %q, want coverage_mismatch", diag.Reason)
		}
		if !reflect.DeepEqual(diag.AffectedModels, []string{"orphan-model"}) {
			t.Fatalf("affected models = %#v, want [orphan-model]", diag.AffectedModels)
		}
	})

	t.Run("mixed totals and identity mismatch keeps totals model out of core_models", func(t *testing.T) {
		b1 := int64(1_800_000_000_000)
		diag := diagnoseHourlyPricingCoverage(
			[]UsageHourlyAggregateRow{
				coreRow(b1, "model-totals", "model-totals", "", 3),
				coreRow(b1, "model-core-only", "model-core-only", "", 1),
			},
			[]UsagePricingHourlyRow{
				pricingRow(b1, "model-totals", "model-totals", "", 1),
				pricingRow(b1, "model-pricing-only", "model-pricing-only", "", 1),
			},
		)
		if diag.Reason != "model_identity_mismatch" {
			t.Fatalf("reason = %q, want model_identity_mismatch", diag.Reason)
		}
		if !reflect.DeepEqual(diag.AffectedModels, []string{"model-core-only", "model-pricing-only", "model-totals"}) {
			t.Fatalf("affected models = %#v", diag.AffectedModels)
		}
		wantDetail := "core_models=[model-core-only] pricing_models=[model-pricing-only] totals_mismatch=1"
		if diag.Detail != wantDetail {
			t.Fatalf("detail = %q, want %q", diag.Detail, wantDetail)
		}
	})

	t.Run("identical model sets with differing tier or bucket do not report model_identity_mismatch", func(t *testing.T) {
		b1 := int64(1_800_000_000_000)
		diag := diagnoseHourlyPricingCoverage(
			[]UsageHourlyAggregateRow{
				coreRow(b1, "model-totals", "model-totals", "", 3),
				coreRow(b1, "model-tier", "model-tier", "default", 1),
			},
			[]UsagePricingHourlyRow{
				pricingRow(b1, "model-totals", "model-totals", "", 1),
				pricingRow(b1, "model-tier", "model-tier", "priority", 1),
			},
		)
		if diag.Reason != "metric_totals_mismatch" {
			t.Fatalf("reason = %q, want metric_totals_mismatch", diag.Reason)
		}
		if !reflect.DeepEqual(diag.AffectedModels, []string{"model-tier", "model-totals"}) {
			t.Fatalf("affected models = %#v", diag.AffectedModels)
		}

		tierOnly := diagnoseHourlyPricingCoverage(
			[]UsageHourlyAggregateRow{coreRow(b1, "model-tier", "model-tier", "default", 1)},
			[]UsagePricingHourlyRow{pricingRow(b1, "model-tier", "model-tier", "priority", 1)},
		)
		if tierOnly.Reason != "coverage_mismatch" {
			t.Fatalf("tier-only reason = %q, want coverage_mismatch", tierOnly.Reason)
		}
	})

	t.Run("differing billingModel with same model preserves distinction as model_identity_mismatch", func(t *testing.T) {
		b1 := int64(1_800_000_000_000)
		diag := diagnoseHourlyPricingCoverage(
			[]UsageHourlyAggregateRow{coreRow(b1, "gpt-5", "gpt-5-east", "", 1)},
			[]UsagePricingHourlyRow{pricingRow(b1, "gpt-5", "gpt-5-west", "", 1)},
		)
		if diag.Reason != "model_identity_mismatch" {
			t.Fatalf("reason = %q, want model_identity_mismatch", diag.Reason)
		}
		wantModels := []string{"gpt-5 (billing=gpt-5-east)", "gpt-5 (billing=gpt-5-west)"}
		if !reflect.DeepEqual(diag.AffectedModels, wantModels) {
			t.Fatalf("affected models = %#v, want %#v", diag.AffectedModels, wantModels)
		}
		wantDetail := "core_models=[gpt-5 (billing=gpt-5-east)] pricing_models=[gpt-5 (billing=gpt-5-west)]"
		if diag.Detail != wantDetail {
			t.Fatalf("detail = %q, want %q", diag.Detail, wantDetail)
		}
	})
}

func TestLoadUsageHourlyPricingSnapshotRecoveryFailure(t *testing.T) {
	ctx := context.Background()
	fromMS := int64(1_800_000_000_000)
	toMS := fromMS + 2*int64(time.Hour/time.Millisecond)
	aggregateFilter := UsageHourlyAggregateFilter{FromMS: fromMS, ToMS: toMS, IncludeFailed: true}
	pricingFilter := UsagePricingHourlyFilter{FromMS: fromMS, ToMS: toMS, IncludeFailed: true}

	setupMismatchedStore := func(t *testing.T) *Store {
		t.Helper()
		db, err := Open(t.TempDir() + "/usage.sqlite")
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if err := db.SaveModelPrices(ctx, map[string]ModelPrice{
			"model-a": {Prompt: 1, Completion: 2, PromptConfigured: true, CompletionConfigured: true},
		}); err != nil {
			t.Fatalf("save prices: %v", err)
		}
		if _, err := db.InsertEvents(ctx, []usage.Event{
			snapshotTestEvent("recovery-fail-event", fromMS+1_000, 10_000),
		}); err != nil {
			t.Fatalf("insert event: %v", err)
		}
		catchUpUsagePricingSnapshot(t, ctx, db)
		if _, err := db.db.ExecContext(ctx, `delete from usage_pricing_hourly_rollups_v1`); err != nil {
			t.Fatalf("delete pricing rollups: %v", err)
		}
		return db
	}

	t.Run("canceled context during recovery returns ErrUsagePricingRecoveryFailed", func(t *testing.T) {
		db := setupMismatchedStore(t)
		reqCtx, cancel := context.WithCancel(ctx)
		db.UsagePricing = &failingUsagePricingRecoveryRepository{
			Repository: db.UsagePricing,
			onRecover:  cancel,
		}

		_, err := db.LoadUsageHourlyPricingSnapshot(reqCtx, aggregateFilter, pricingFilter)
		if !errors.Is(err, ErrUsagePricingRecoveryFailed) {
			t.Fatalf("err = %v, want ErrUsagePricingRecoveryFailed", err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want wrapped context.Canceled", err)
		}
	})

	t.Run("SQL error during recovery returns ErrUsagePricingRecoveryFailed", func(t *testing.T) {
		db := setupMismatchedStore(t)
		sqlErr := errors.New("sqlite error during retained event recovery")
		db.UsagePricing = &failingUsagePricingRecoveryRepository{
			Repository: db.UsagePricing,
			recoverErr: sqlErr,
		}

		_, err := db.LoadUsageHourlyPricingSnapshot(ctx, aggregateFilter, pricingFilter)
		if !errors.Is(err, ErrUsagePricingRecoveryFailed) {
			t.Fatalf("err = %v, want ErrUsagePricingRecoveryFailed", err)
		}
		if !errors.Is(err, sqlErr) {
			t.Fatalf("err = %v, want wrapped SQL error", err)
		}
	})
}

func TestLoadUsageHourlyPricingSnapshotPricingRollupQueryErrorFailsClosed(t *testing.T) {
	ctx := context.Background()
	hourMS := int64(time.Hour / time.Millisecond)
	fromMS := int64(1_800_000_000_000)
	toMS := fromMS + 2*hourMS
	aggregateFilter := UsageHourlyAggregateFilter{FromMS: fromMS, ToMS: toMS, IncludeFailed: true}
	pricingFilter := UsagePricingHourlyFilter{FromMS: fromMS, ToMS: toMS, IncludeFailed: true}

	setupArchivedClearingStore := func(t *testing.T) *Store {
		t.Helper()
		db, err := Open(t.TempDir() + "/usage.sqlite")
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if err := db.SaveModelPrices(ctx, map[string]ModelPrice{
			"model-a": {Prompt: 1, Completion: 2, PromptConfigured: true, CompletionConfigured: true},
		}); err != nil {
			t.Fatalf("save prices: %v", err)
		}
		if _, err := db.InsertEvents(ctx, []usage.Event{
			snapshotTestEvent("archived-hour-event", fromMS+1_000, 10_000),
			snapshotTestEvent("live-hour-event", fromMS+hourMS+1_000, 20_000),
		}); err != nil {
			t.Fatalf("insert events: %v", err)
		}
		catchUpUsagePricingSnapshot(t, ctx, db)
		for {
			res, err := db.CatchUpUsageMonitoringProjection(ctx, 100, time.Now().UnixMilli())
			if err != nil {
				t.Fatalf("catch up projection: %v", err)
			}
			if !res.Pending {
				break
			}
		}
		// Simulate archived raw deletion in hour 0 while projection_v1 is clearing.
		if _, err := db.db.ExecContext(ctx, `
			delete from usage_events where timestamp_ms < ?;
			update usage_monitoring_rollup_state set status = 'clearing' where rollup_name = 'projection_v1'
		`, fromMS+hourMS); err != nil {
			t.Fatalf("prepare archived clearing state: %v", err)
		}
		return db
	}

	for _, tc := range []struct {
		name string
		sql  string
	}{
		{
			name: "scan error on pricing hourly rollup table fails closed without event recovery",
			sql:  `update usage_pricing_hourly_rollups_v1 set failed = 'corrupt'`,
		},
		{
			name: "SQL error on pricing hourly rollup table fails closed without event recovery",
			sql:  `alter table usage_pricing_hourly_rollups_v1 rename column input_tokens to unavailable_input_tokens`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupArchivedClearingStore(t)
			if _, err := db.db.ExecContext(ctx, tc.sql); err != nil {
				t.Fatalf("corrupt pricing hourly rollups: %v", err)
			}
			recoveryCalled := false
			db.UsagePricing = &failingUsagePricingRecoveryRepository{
				Repository: db.UsagePricing,
				onRecover: func() {
					recoveryCalled = true
				},
			}

			_, err := db.LoadUsageHourlyPricingSnapshot(ctx, aggregateFilter, pricingFilter)
			if recoveryCalled {
				t.Fatal("LoadHourlyRowsFromEventsTx must not be invoked when LoadHourlyRowsTx returns an error")
			}
			if !errors.Is(err, ErrUsagePricingRecoveryFailed) {
				t.Fatalf("err = %v, want ErrUsagePricingRecoveryFailed", err)
			}
			if errors.Is(err, ErrUsagePricingCoverageIncomplete) {
				t.Fatalf("pricing query error must not degrade as ErrUsagePricingCoverageIncomplete: %v", err)
			}
		})
	}

	t.Run("pricing query error returns raw error when permanent aggregate is unavailable", func(t *testing.T) {
		db := setupArchivedClearingStore(t)
		if _, err := db.db.ExecContext(ctx, `
			update usage_hourly_aggregate_state set schema_version = 0;
			alter table usage_pricing_hourly_rollups_v1 rename column input_tokens to unavailable_input_tokens
		`); err != nil {
			t.Fatalf("prepare unavailable aggregate and broken pricing table: %v", err)
		}

		_, err := db.LoadUsageHourlyPricingSnapshot(ctx, aggregateFilter, pricingFilter)
		if err == nil {
			t.Fatal("expected pricing query error, got nil")
		}
		if errors.Is(err, ErrUsagePricingRecoveryFailed) || errors.Is(err, ErrUsagePricingCoverageIncomplete) {
			t.Fatalf("expected raw pricing query error when aggregate unavailable, got %v", err)
		}
	})
}
