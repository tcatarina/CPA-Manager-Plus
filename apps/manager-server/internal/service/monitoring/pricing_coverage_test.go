package monitoring

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/store"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usage"
)

func TestAnalyticsRecoversIncompletePricingFromRetainedEvents(t *testing.T) {
	for _, test := range []struct {
		name string
		sql  string
	}{
		{"missing cache", `delete from usage_pricing_hourly_rollups_v1`},
		{"missing model", `delete from usage_pricing_hourly_rollups_v1 where model = 'tiered'`},
		{"same calls wrong tokens", `update usage_pricing_hourly_rollups_v1 set input_tokens = input_tokens + 1`},
		{"same calls wrong bucket", `update usage_pricing_hourly_rollups_v1 set bucket_ms = bucket_ms + 36000000`},
		{"unsupported cache", `update usage_pricing_rollup_state set schema_version = 0`},
		{"stale pricing revision", `update usage_pricing_rollup_state set structure_revision = 'obsolete'`},
		{"projection with raw tail", `update usage_monitoring_rollup_state set coverage_event_id = coverage_event_id - 1
			where rollup_name = 'projection_v1'; delete from usage_pricing_hourly_rollups_v1`},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, sqlDB, request, want := pricingCoverageFixture(t)
			ctx := context.Background()
			if _, err := sqlDB.ExecContext(ctx, test.sql); err != nil {
				t.Fatalf("damage isolated pricing cache: %v", err)
			}
			before := pricingCoverageCounts(t, sqlDB)
			got, err := New(db, true).Analytics(ctx, request)
			if err != nil {
				t.Fatalf("recover archived analytics: %v", err)
			}
			assertPricingCoverageAnalytics(t, got, want)
			if got.Coverage == nil || !got.Coverage.CoreAggregateUsed || got.Coverage.RawDeletedEventCount == 0 {
				t.Fatalf("test did not read deleted history: %#v", got.Coverage)
			}
			if after := pricingCoverageCounts(t, sqlDB); after != before {
				t.Fatalf("read modified retained history/cache: before=%v after=%v", before, after)
			}
		})
	}
}

// Online raw rows are authoritative even below the monitoring projection watermark.
// An incomplete projection must not make recoverable history look unpriceable.
func TestAnalyticsRecoversOnlineProjectionGapWithArchivedHistory(t *testing.T) {
	db, sqlDB, request, want := pricingCoverageFixture(t)
	ctx := context.Background()
	if _, err := sqlDB.ExecContext(ctx, `delete from usage_monitoring_event_projection_v1
		where event_id in (select id from usage_events);
		delete from usage_pricing_hourly_rollups_v1`); err != nil {
		t.Fatal(err)
	}
	before := pricingCoverageCounts(t, sqlDB)
	got, err := New(db, true).Analytics(ctx, request)
	if err != nil {
		t.Fatalf("recover online raw alongside archived history: %v", err)
	}
	assertPricingCoverageAnalytics(t, got, want)
	if after := pricingCoverageCounts(t, sqlDB); after != before {
		t.Fatalf("read modified retained history: before=%v after=%v", before, after)
	}
}

func TestAnalyticsComparisonRecoversOnlineProjectionGap(t *testing.T) {
	db, sqlDB, request, _ := pricingCoverageFixture(t)
	ctx := context.Background()
	hour := time.Hour.Milliseconds()
	request.FromMS += 3 * hour
	request.ToMS = request.FromMS + hour
	comparisonFromMS := request.FromMS - hour
	onlineMS := comparisonFromMS + 1_000
	want, err := New(db, true).Analytics(ctx, request)
	if err != nil || want.Summary == nil || want.SummaryComparison == nil {
		t.Fatalf("baseline comparison: summary=%#v comparison=%#v error=%v", want.Summary, want.SummaryComparison, err)
	}
	deleted, err := sqlDB.ExecContext(ctx, `delete from usage_monitoring_event_projection_v1
		where event_id in (select id from usage_events where timestamp_ms = ?)`, onlineMS)
	if err != nil {
		t.Fatal(err)
	}
	if affected, err := deleted.RowsAffected(); err != nil || affected != 1 {
		t.Fatalf("fixture did not remove exactly one projection row: affected=%d error=%v", affected, err)
	}
	rollups, err := sqlDB.ExecContext(ctx, `delete from usage_pricing_hourly_rollups_v1
		where bucket_ms >= ? and bucket_ms < ?`, comparisonFromMS, request.FromMS)
	if err != nil {
		t.Fatal(err)
	}
	if affected, err := rollups.RowsAffected(); err != nil || affected < 1 {
		t.Fatalf("fixture did not remove prior-period rollups: affected=%d error=%v", affected, err)
	}
	got, err := New(db, true).Analytics(ctx, request)
	if err != nil {
		t.Fatalf("recover optional comparison from intact raw event: %v", err)
	}
	if !reflect.DeepEqual(got.Summary, want.Summary) || !reflect.DeepEqual(got.SummaryComparison, want.SummaryComparison) {
		t.Fatalf("comparison recovery differs: got=%#v / %#v want=%#v / %#v",
			got.Summary, got.SummaryComparison, want.Summary, want.SummaryComparison)
	}
}

func TestAccountHistoryRecoversOnlineProjectionGap(t *testing.T) {
	db, sqlDB, _, _ := pricingCoverageFixture(t)
	ctx := context.Background()
	request := pricingCoverageAccountRequest()
	want, err := New(db).AccountHistory(ctx, request)
	if err != nil {
		t.Fatalf("baseline account history: %v", err)
	}
	if _, err := sqlDB.ExecContext(ctx, `delete from usage_monitoring_event_projection_v1
		where event_id in (select id from usage_events);
		delete from usage_pricing_account_rollups_v1`); err != nil {
		t.Fatal(err)
	}
	got, err := New(db).AccountHistory(ctx, request)
	if err != nil {
		t.Fatalf("recover account history using original raw events: %v", err)
	}
	if !reflect.DeepEqual(got.Items, want.Items) {
		t.Fatalf("account pricing recovery differs: got=%#v want=%#v", got.Items, want.Items)
	}
}

func TestAnalyticsDegradesCoreOnlyWhenPricingProjectionIncomplete(t *testing.T) {
	for _, test := range []struct {
		name string
		sql  string
	}{
		{"missing archived projection", `delete from usage_monitoring_event_projection_v1 where event_id not in (select id from usage_events)`},
		{"obsolete projection", `update usage_monitoring_rollup_state set structure_revision = 'obsolete' where rollup_name = 'projection_v1'`},
		{"unsupported projection", `update usage_monitoring_rollup_state set schema_version = 0 where rollup_name = 'projection_v1'`},
		{"clearing projection", `update usage_monitoring_rollup_state set status = 'clearing' where rollup_name = 'projection_v1'`},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, sqlDB, request, _ := pricingCoverageFixture(t)
			ctx := context.Background()
			if _, err := sqlDB.ExecContext(ctx, `delete from usage_pricing_hourly_rollups_v1`); err != nil {
				t.Fatal(err)
			}
			if _, err := sqlDB.ExecContext(ctx, test.sql); err != nil {
				t.Fatal(err)
			}
			before := pricingCoverageCounts(t, sqlDB)
			got, err := New(db, true).Analytics(ctx, request)
			if err != nil {
				t.Fatalf("expected degraded analytics response instead of error, got: %v", err)
			}
			if got.Summary == nil || got.Summary.TotalCalls != 7 || got.Summary.TotalTokens != 870_281 || got.Summary.TotalCost != 0 {
				t.Fatalf("unexpected degraded summary: %#v", got.Summary)
			}
			if got.Coverage == nil || !got.Coverage.PricingUnavailable {
				t.Fatalf("expected coverage.pricing_unavailable=true, got: %#v", got.Coverage)
			}
			if got.Coverage.PricingDegradedReason == "" {
				t.Fatalf("expected non-empty pricing_degraded_reason: %#v", got.Coverage)
			}
			if !containsString(got.Coverage.FidelityLimitations, "pricing_metrics_unavailable") {
				t.Fatalf("expected pricing_metrics_unavailable in limitations: %#v", got.Coverage.FidelityLimitations)
			}
			if after := pricingCoverageCounts(t, sqlDB); after != before {
				t.Fatalf("degraded read mutated database state: before=%v after=%v", before, after)
			}
		})
	}
}

func TestAnalyticsIncompletePricingFailsClosedWhenCoreUnavailable(t *testing.T) {
	db, sqlDB, request, _ := pricingCoverageFixture(t)
	ctx := context.Background()
	// Shift start into the middle of an archived hour so LeftEdgeDeleted=true requires projection_v1 for core accuracy.
	request.FromMS += 500
	if _, err := sqlDB.ExecContext(ctx, `delete from usage_monitoring_event_projection_v1 where event_id not in (select id from usage_events)`); err != nil {
		t.Fatal(err)
	}
	got, err := New(db, true).Analytics(ctx, request)
	if !errors.Is(err, store.ErrUsagePricingCoverageIncomplete) || got.Summary != nil {
		t.Fatalf("expected fail-closed when deleted core edge cannot be verified: summary=%#v error=%v", got.Summary, err)
	}
}

func TestAnalyticsComparisonPeriodModelIdentityMismatchDegradesCleanly(t *testing.T) {
	db, sqlDB, fromMS := modelIdentityMismatchFixture(t)
	ctx := context.Background()
	hour := time.Hour.Milliseconds()

	// Corrupt comparison hour model identity in usage_hourly_aggregate_v1 while keeping raw intact (RawDeletedEventCount == 0).
	if _, err := sqlDB.ExecContext(
		ctx,
		`update usage_hourly_aggregate_v1 set model = 'gpt-5.6-sol-tw', billing_model = 'gpt-5.6-sol-tw' where bucket_ms = ?`,
		fromMS-hour,
	); err != nil {
		t.Fatal(err)
	}

	before := pricingCoverageCounts(t, sqlDB)
	got, err := New(db, true).Analytics(ctx, Request{
		FromMS:   fromMS,
		ToMS:     fromMS + hour,
		NowMS:    fromMS + hour,
		TimeZone: "UTC",
		Include: Include{
			Summary:           true,
			SummaryComparison: true,
			Timeline:          true,
			ModelStats:        true,
			Granularity:       "hour",
		},
	})
	if err != nil {
		t.Fatalf("comparison model-identity mismatch failed analytics: %v", err)
	}
	if got.Summary == nil || got.Summary.TotalCalls != 1 || got.Summary.TotalCost <= 0 {
		t.Fatalf("expected healthy primary summary with non-zero cost, got: %#v", got.Summary)
	}
	if got.SummaryComparison != nil {
		t.Fatalf("expected summary comparison to be omitted when comparison pricing mismatches: %#v", got.SummaryComparison)
	}
	if got.Coverage == nil {
		t.Fatalf("expected coverage diagnostics")
	}
	if !got.Coverage.RawComplete || got.Coverage.RawDeletedEventCount != 0 || got.Coverage.ComparisonRawDeletedEventCount != 0 {
		t.Fatalf("expected RawComplete=true with zero deleted raw events: %#v", got.Coverage)
	}
	if got.Coverage.PricingUnavailable || !got.Coverage.ComparisonPricingUnavailable {
		t.Fatalf("unexpected pricing availability flags: %#v", got.Coverage)
	}
	if got.Coverage.ComparisonDegradedReason != "model_identity_mismatch" {
		t.Fatalf("comparison_degraded_reason = %q, want model_identity_mismatch", got.Coverage.ComparisonDegradedReason)
	}
	if got.Coverage.ComparisonAffectedFromMS != fromMS-hour || got.Coverage.ComparisonAffectedToMS != fromMS {
		t.Fatalf("comparison affected window = [%d, %d), want [%d, %d)",
			got.Coverage.ComparisonAffectedFromMS, got.Coverage.ComparisonAffectedToMS, fromMS-hour, fromMS)
	}
	if !containsString(got.Coverage.FidelityLimitations, "comparison_pricing_unavailable") {
		t.Fatalf("expected comparison_pricing_unavailable limitation: %#v", got.Coverage.FidelityLimitations)
	}
	if after := pricingCoverageCounts(t, sqlDB); after != before {
		t.Fatalf("read path mutated database state: before=%v after=%v", before, after)
	}
}

func TestAnalyticsPrimaryPeriodModelIdentityMismatchDegradesCleanly(t *testing.T) {
	db, sqlDB, fromMS := modelIdentityMismatchFixture(t)
	ctx := context.Background()
	hour := time.Hour.Milliseconds()

	// Corrupt primary hour model identity in usage_hourly_aggregate_v1 while keeping raw intact (RawDeletedEventCount == 0).
	if _, err := sqlDB.ExecContext(
		ctx,
		`update usage_hourly_aggregate_v1 set model = 'gpt-5.6-sol-tw', billing_model = 'gpt-5.6-sol-tw' where bucket_ms = ?`,
		fromMS,
	); err != nil {
		t.Fatal(err)
	}

	before := pricingCoverageCounts(t, sqlDB)
	got, err := New(db, true).Analytics(ctx, Request{
		FromMS:   fromMS,
		ToMS:     fromMS + hour,
		NowMS:    fromMS + hour,
		TimeZone: "UTC",
		Include: Include{
			Summary:       true,
			Timeline:      true,
			ModelStats:    true,
			ModelShare:    true,
			ProviderStats: true,
			APIKeyStats:   true,
			Granularity:   "hour",
		},
	})
	if err != nil {
		t.Fatalf("primary model-identity mismatch failed analytics: %v", err)
	}
	if got.Summary == nil || got.Summary.TotalCalls != 1 || got.Summary.TotalTokens != 120_050 || got.Summary.TotalCost != 0 || got.Summary.AverageCostPerCall != 0 {
		t.Fatalf("unexpected degraded primary summary: %#v", got.Summary)
	}
	if got.Summary.AverageLatencyMS == nil || *got.Summary.AverageLatencyMS <= 0 {
		t.Fatalf("expected latency metrics to remain intact: %#v", got.Summary.AverageLatencyMS)
	}
	if len(got.Timeline) != 1 || got.Timeline[0].Calls != 1 || got.Timeline[0].TotalTokens != 120_050 || got.Timeline[0].Cost != 0 {
		t.Fatalf("unexpected degraded timeline: %#v", got.Timeline)
	}
	if len(got.ModelStats) != 1 || got.ModelStats[0].Model != "gpt-5.6-sol-tw" || got.ModelStats[0].Calls != 1 || got.ModelStats[0].Cost != 0 {
		t.Fatalf("unexpected degraded model stats: %#v", got.ModelStats)
	}
	if len(got.ProviderStats) != 1 || got.ProviderStats[0].Calls != 1 || got.ProviderStats[0].Cost != 0 {
		t.Fatalf("unexpected degraded provider stats: %#v", got.ProviderStats)
	}
	if len(got.APIKeyStats) != 1 || got.APIKeyStats[0].Calls != 1 || got.APIKeyStats[0].Cost != 0 {
		t.Fatalf("unexpected degraded api key stats: %#v", got.APIKeyStats)
	}
	if got.Coverage == nil {
		t.Fatalf("expected coverage diagnostics")
	}
	if !got.Coverage.RawComplete || got.Coverage.RawDeletedEventCount != 0 {
		t.Fatalf("expected RawComplete=true and RawDeletedEventCount=0: %#v", got.Coverage)
	}
	if !got.Coverage.PricingUnavailable || got.Coverage.PricingDegradedReason != "model_identity_mismatch" {
		t.Fatalf("unexpected pricing degradation metadata: %#v", got.Coverage)
	}
	if got.Coverage.PricingAffectedFromMS != fromMS || got.Coverage.PricingAffectedToMS != fromMS+hour {
		t.Fatalf("pricing affected window = [%d, %d), want [%d, %d)",
			got.Coverage.PricingAffectedFromMS, got.Coverage.PricingAffectedToMS, fromMS, fromMS+hour)
	}
	if !reflect.DeepEqual(got.Coverage.PricingAffectedModels, []string{"gpt-5.6-sol", "gpt-5.6-sol-tw"}) {
		t.Fatalf("pricing_affected_models = %#v", got.Coverage.PricingAffectedModels)
	}
	if !containsString(got.Coverage.FidelityLimitations, "pricing_metrics_unavailable") {
		t.Fatalf("expected pricing_metrics_unavailable limitation: %#v", got.Coverage.FidelityLimitations)
	}
	if after := pricingCoverageCounts(t, sqlDB); after != before {
		t.Fatalf("read path mutated database state: before=%v after=%v", before, after)
	}
}

func TestAnalyticsDoesNotMaskContextCancelAsDegradedMode(t *testing.T) {
	db, _, fromMS := modelIdentityMismatchFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := New(db, true).Analytics(ctx, Request{
		FromMS: fromMS,
		ToMS:   fromMS + time.Hour.Milliseconds(),
		NowMS:  fromMS + time.Hour.Milliseconds(),
		Include: Include{
			Summary: true,
		},
	})
	if !errors.Is(err, context.Canceled) || got.Summary != nil {
		t.Fatalf("cancelled context must fail closed: summary=%#v err=%v", got.Summary, err)
	}
}

func TestAnalyticsPrimaryPeriodRecoveryQueryErrorFailsFatal(t *testing.T) {
	db, sqlDB, request, _ := pricingCoverageFixture(t)
	ctx := context.Background()
	if _, err := sqlDB.ExecContext(ctx, `delete from usage_pricing_hourly_rollups_v1`); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.ExecContext(ctx, `alter table usage_monitoring_event_projection_v1 rename column normalized_total_input_tokens to unavailable_tokens`); err != nil {
		t.Fatal(err)
	}
	got, err := New(db, true).Analytics(ctx, request)
	if err == nil || !errors.Is(err, store.ErrUsagePricingRecoveryFailed) || errors.Is(err, store.ErrUsagePricingCoverageIncomplete) {
		t.Fatalf("expected ErrUsagePricingRecoveryFailed, got err=%v", err)
	}
	if got.Summary != nil {
		t.Fatalf("query error returned summary: %#v", got.Summary)
	}
}

func TestAnalyticsPricingCoverageChecksComparisonPeriod(t *testing.T) {
	db, sqlDB, request, _ := pricingCoverageFixture(t)
	ctx := context.Background()
	request.FromMS += 2 * time.Hour.Milliseconds()
	request.ToMS = request.FromMS + time.Hour.Milliseconds()
	if _, err := sqlDB.ExecContext(ctx, `delete from usage_pricing_hourly_rollups_v1 where bucket_ms < ?;
		delete from usage_monitoring_event_projection_v1 where timestamp_ms < ?`, request.FromMS, request.FromMS); err != nil {
		t.Fatal(err)
	}
	// Compare the online hour with an archived hour. Neither a successful current
	// snapshot nor its raw tail may hide an incomplete comparison result.
	request.Include.SummaryComparison = false
	if current, err := New(db, true).Analytics(ctx, request); err != nil || current.Summary == nil || current.Summary.TotalCalls != 1 {
		t.Fatalf("current period must be complete: %#v error=%v", current.Summary, err)
	}
	request.Include.SummaryComparison = true
	got, err := New(db, true).Analytics(ctx, request)
	if err != nil {
		t.Fatalf("analytics failed with incomplete comparison pricing: %v", err)
	}
	if got.Summary == nil || got.Summary.TotalCalls != 1 {
		t.Fatalf("current summary expected 1 call, got: %#v", got.Summary)
	}
	if got.SummaryComparison != nil {
		t.Fatalf("summary comparison must be omitted when incomplete: %#v", got.SummaryComparison)
	}
	if got.Coverage == nil {
		t.Fatalf("coverage must be populated")
	}
	hasLimitation := false
	for _, lim := range got.Coverage.FidelityLimitations {
		if lim == "summary_comparison_requires_raw_events" {
			hasLimitation = true
			break
		}
	}
	if !hasLimitation {
		t.Fatalf("coverage limitations must contain summary_comparison_requires_raw_events: %#v", got.Coverage.FidelityLimitations)
	}
}

func TestAnalyticsComparisonPeriodRecoveryQueryErrorFailsFatal(t *testing.T) {
	db, sqlDB, request, _ := pricingCoverageFixture(t)
	ctx := context.Background()
	request.FromMS += 2 * time.Hour.Milliseconds()
	request.ToMS = request.FromMS + time.Hour.Milliseconds()
	if _, err := sqlDB.ExecContext(ctx, `delete from usage_pricing_hourly_rollups_v1 where bucket_ms < ?;
		alter table usage_monitoring_event_projection_v1 rename column normalized_total_input_tokens to unavailable_tokens`, request.FromMS); err != nil {
		t.Fatal(err)
	}
	request.Include.SummaryComparison = true
	got, err := New(db, true).Analytics(ctx, request)
	if err == nil || !errors.Is(err, store.ErrUsagePricingRecoveryFailed) || errors.Is(err, store.ErrUsagePricingCoverageIncomplete) {
		t.Fatalf("expected ErrUsagePricingRecoveryFailed on comparison recovery, got err=%v", err)
	}
	if got.Summary != nil {
		t.Fatalf("query error returned summary: %#v", got.Summary)
	}
}

func TestAnalyticsPricingRecoveryPreservesFiltersAndCollapsedBuckets(t *testing.T) {
	includeFailed := false
	for _, test := range []struct {
		name     string
		filters  Filters
		timeline bool
	}{
		{"success only", Filters{IncludeFailed: &includeFailed}, true},
		{"failed only", Filters{FailedOnly: true}, true},
		{"single model", Filters{Models: []string{"tiered"}}, true},
		{"summary only", Filters{}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, sqlDB, request, _ := pricingCoverageFixture(t)
			ctx := context.Background()
			request.Filters = test.filters
			request.Include.Timeline = test.timeline
			want, err := New(db, true).Analytics(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sqlDB.ExecContext(ctx, `delete from usage_pricing_hourly_rollups_v1`); err != nil {
				t.Fatal(err)
			}
			got, err := New(db, true).Analytics(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			assertPricingCoverageAnalytics(t, got, want)
		})
	}
}

func TestPricingCatchUpRebuildsArchivedHistoryFromRetainedProjection(t *testing.T) {
	for _, test := range []struct {
		name string
		sql  string
	}{
		{"revision change", `update usage_pricing_rollup_state set structure_revision = 'obsolete'`},
		{"resumed clearing", `update usage_pricing_rollup_state set status = 'clearing', coverage_event_id = 0, backfill_last_event_id = 0`},
		{"resumed rebuilding", `delete from usage_pricing_hourly_rollups_v1;
			delete from usage_pricing_account_rollups_v1;
			update usage_pricing_rollup_state set status = 'rebuilding', coverage_event_id = 0, backfill_last_event_id = 0`},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, sqlDB, _, _ := pricingCoverageFixture(t)
			ctx := context.Background()
			before := pricingCoverageCounts(t, sqlDB)
			if _, err := sqlDB.ExecContext(ctx, test.sql); err != nil {
				t.Fatal(err)
			}
			result, err := db.CatchUpUsagePricing(ctx, 100, time.Now().UnixMilli())
			if err != nil {
				t.Fatalf("rebuild from retained projection: %v", err)
			}
			if !result.Rebuilt || result.Pending || result.CoverageEventID < result.TargetEventID {
				t.Fatalf("unexpected retained rebuild result: %#v", result)
			}
			stateAfter, err := db.UsagePricingState(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if stateAfter.Status != "ready" || stateAfter.CoverageEventID < stateAfter.TargetEventID {
				t.Fatalf("retained rebuild state = %#v", stateAfter)
			}
			if after := pricingCoverageCounts(t, sqlDB); after != before {
				t.Fatalf("retained rebuild changed historical coverage: before=%v after=%v", before, after)
			}
		})
	}
}

func TestAccountHistoryRecoversIncompleteArchivedPricing(t *testing.T) {
	for _, test := range []struct {
		name string
		sql  string
	}{
		{"missing cache", `delete from usage_pricing_account_rollups_v1`},
		{"same calls wrong tokens", `update usage_pricing_account_rollups_v1 set input_tokens = input_tokens + 1`},
		{"same calls wrong date", `update usage_pricing_account_rollups_v1 set first_seen_ms = first_seen_ms + 1`},
		{"projection with raw tail", `update usage_monitoring_rollup_state set coverage_event_id = coverage_event_id - 1
			where rollup_name = 'projection_v1'; delete from usage_pricing_account_rollups_v1`},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, sqlDB, _, analytics := pricingCoverageFixture(t)
			ctx := context.Background()
			request := pricingCoverageAccountRequest()
			want, err := New(db).AccountHistory(ctx, request)
			if err != nil || len(want.Items) != 2 {
				t.Fatalf("baseline account history = %#v, %v", want, err)
			}
			if calls := want.Items[0].TotalRequests + want.Items[1].TotalRequests; calls != 8 {
				t.Fatalf("baseline history calls = %d, want 8", calls)
			}
			wantCost := analytics.Summary.TotalCost + analytics.SummaryComparison.TotalCost
			if want.Items[0].TotalCost == nil || want.Items[1].TotalCost == nil {
				t.Fatalf("baseline account costs unavailable: %#v", want.Items)
			}
			if delta := *want.Items[0].TotalCost + *want.Items[1].TotalCost - wantCost; delta < -0.000001 || delta > 0.000001 {
				t.Fatalf("baseline account costs differ from hourly costs: %v", delta)
			}
			if _, err := sqlDB.ExecContext(ctx, test.sql); err != nil {
				t.Fatal(err)
			}
			before := pricingCoverageCounts(t, sqlDB)
			got, err := New(db).AccountHistory(ctx, request)
			if err != nil || !reflect.DeepEqual(got.Items, want.Items) {
				t.Fatalf("recovered account history differs: got=%#v want=%#v error=%v", got.Items, want.Items, err)
			}
			if after := pricingCoverageCounts(t, sqlDB); after != before {
				t.Fatalf("account history read changed data: before=%v after=%v", before, after)
			}
		})
	}
}

func TestAccountHistoryDegradesWhenArchivedPricingCannotBeRecovered(t *testing.T) {
	for _, test := range []struct {
		name    string
		catchUp bool
		sql     string
	}{
		{name: "read", sql: `delete from usage_pricing_account_rollups_v1;
			delete from usage_monitoring_event_projection_v1 where event_id not in (select id from usage_events)`},
		{name: "catch up", catchUp: true, sql: `delete from usage_pricing_account_rollups_v1;
			delete from usage_monitoring_event_projection_v1 where event_id not in (select id from usage_events);
			update usage_pricing_rollup_state set structure_revision = 'obsolete'`},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, sqlDB, _, _ := pricingCoverageFixture(t)
			ctx := context.Background()
			request := pricingCoverageAccountRequest()
			want, err := New(db).AccountHistory(ctx, request)
			if err != nil || len(want.Items) != 2 {
				t.Fatalf("baseline account history = %#v, %v", want, err)
			}
			if _, err := sqlDB.ExecContext(ctx, test.sql); err != nil {
				t.Fatal(err)
			}
			request.CatchUp = test.catchUp
			got, err := New(db).AccountHistory(ctx, request)
			if err != nil || len(got.Items) != len(want.Items) {
				t.Fatalf("degraded account history = %#v, %v", got, err)
			}
			for index := range got.Items {
				item, baseline := got.Items[index], want.Items[index]
				if !item.Matched || item.TotalCost != nil {
					t.Fatalf("degraded item availability = %#v", item)
				}
				if item.TotalRequests != baseline.TotalRequests || item.SuccessCalls != baseline.SuccessCalls ||
					item.FailureCalls != baseline.FailureCalls || item.TotalTokens != baseline.TotalTokens ||
					!reflect.DeepEqual(item.SuccessRate, baseline.SuccessRate) ||
					!reflect.DeepEqual(item.FirstSeenMS, baseline.FirstSeenMS) ||
					!reflect.DeepEqual(item.LastSeenMS, baseline.LastSeenMS) {
					t.Fatalf("degraded core history differs: got=%#v want=%#v", item, baseline)
				}
				if !reflect.DeepEqual(item.LatestRequest, baseline.LatestRequest) ||
					!reflect.DeepEqual(item.RecentRequests, baseline.RecentRequests) {
					t.Fatalf("degraded recent requests differ: got=%#v want=%#v", item, baseline)
				}
			}
		})
	}
}

func TestAccountHistoryIsolatesUnrecoverablePricingByAccount(t *testing.T) {
	db, sqlDB, _, _ := pricingCoverageFixture(t)
	ctx := context.Background()
	request := pricingCoverageAccountRequest()
	want, err := New(db).AccountHistory(ctx, request)
	if err != nil || len(want.Items) != 2 || want.Items[0].TotalCost == nil || want.Items[1].TotalCost == nil {
		t.Fatalf("baseline account history = %#v, %v", want.Items, err)
	}

	if _, err := sqlDB.ExecContext(ctx, `delete from usage_pricing_account_rollups_v1 where auth_index = 'a';
		delete from usage_monitoring_event_projection_v1
		where auth_index = 'a' and event_id not in (select id from usage_events)`); err != nil {
		t.Fatal(err)
	}
	got, err := New(db).AccountHistory(ctx, request)
	if err != nil || len(got.Items) != len(want.Items) {
		t.Fatalf("isolated account history = %#v, %v", got.Items, err)
	}

	wantA := want.Items[0]
	wantA.TotalCost = nil
	if !reflect.DeepEqual(got.Items[0], wantA) {
		t.Fatalf("incomplete account was not isolated: got=%#v want=%#v", got.Items[0], wantA)
	}
	if !reflect.DeepEqual(got.Items[1], want.Items[1]) {
		t.Fatalf("complete account pricing was degraded: got=%#v want=%#v", got.Items[1], want.Items[1])
	}
}

func TestAccountHistoryDoesNotHidePricingRecoveryQueryErrors(t *testing.T) {
	db, sqlDB, _, _ := pricingCoverageFixture(t)
	ctx := context.Background()
	if _, err := sqlDB.ExecContext(ctx, `delete from usage_pricing_account_rollups_v1 where auth_index = 'a';
		alter table usage_monitoring_event_projection_v1
		rename column normalized_total_input_tokens to unavailable_tokens`); err != nil {
		t.Fatal(err)
	}
	_, err := New(db).AccountHistory(ctx, pricingCoverageAccountRequest())
	if err == nil || errors.Is(err, store.ErrUsagePricingCoverageIncomplete) {
		t.Fatalf("pricing recovery query error was hidden: %v", err)
	}
}

func TestAccountHistoryDoesNotHideCoreHistoryReadErrors(t *testing.T) {
	db, sqlDB, _, _ := pricingCoverageFixture(t)
	ctx := context.Background()
	if _, err := sqlDB.ExecContext(ctx, `alter table usage_account_model_rollups rename column total_tokens to unavailable_tokens`); err != nil {
		t.Fatal(err)
	}
	_, err := New(db).AccountHistory(ctx, pricingCoverageAccountRequest())
	if err == nil || errors.Is(err, store.ErrUsagePricingCoverageIncomplete) {
		t.Fatalf("core history read error was hidden: %v", err)
	}
}

func pricingCoverageAccountRequest() AccountHistoryRequest {
	return AccountHistoryRequest{Accounts: []AccountHistoryTarget{
		{RowKey: "a", AuthFileSnapshot: "coverage.json", AuthIndex: "a", AuthProviderSnapshot: "openai", AccountSnapshot: "user@example.com"},
		{RowKey: "b", AuthFileSnapshot: "coverage.json", AuthIndex: "b", AuthProviderSnapshot: "openai", AccountSnapshot: "user@example.com"},
	}}
}

func pricingCoverageFixture(t *testing.T) (*store.Store, *sql.DB, Request, Response) {
	t.Helper()
	sqlDB, err := sqliterepo.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	db := store.New(sqlDB)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	fromMS := time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	hour := time.Hour.Milliseconds()
	if err := db.SaveModelPrices(ctx, map[string]store.ModelPrice{
		"tiered": {
			Prompt: 1, Completion: 2, Cache: 0.1,
			ContextTiers: []store.ModelPriceContextTier{{ThresholdTokens: 100_000, Prompt: 3, PromptConfigured: true}},
		},
		"service": {
			Prompt: 2, Completion: 4,
			ServiceTiers: []store.ModelPriceServiceTier{{Mode: "fast", ServiceTier: "priority", Prompt: 7, PromptConfigured: true}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	latency := int64(321)
	events := []usage.Event{
		monitoringEvent("coverage-prior", fromMS-hour+1_000, "tiered", "a", "a", false, 250_000, 100, 10, 20, 250_100, &latency),
		monitoringEvent("coverage-base", fromMS+1_000, "tiered", "a", "a", false, 100_000, 20, 5, 10, 100_020, &latency),
		monitoringEvent("coverage-context", fromMS+2_000, "tiered", "a", "a", false, 100_001, 20, 5, 10, 100_021, &latency),
		monitoringEvent("coverage-priority", fromMS+hour+1_000, "service", "b", "b", false, 300_000, 40, 2, 0, 300_040, &latency),
		monitoringEvent("coverage-failed", fromMS+hour+2_000, "service", "b", "b", true, 80, 40, 2, 0, 120, nil),
		monitoringEvent("coverage-zero", fromMS+hour+3_000, "service", "b", "b", false, 0, 0, 0, 0, 0, nil),
		monitoringEvent("coverage-online", fromMS+2*hour+1_000, "tiered", "a", "a", false, 120_000, 30, 3, 10, 120_030, &latency),
		monitoringEvent("coverage-tail", fromMS+3*hour+1_000, "service", "b", "b", false, 250_000, 50, 1, 0, 250_050, &latency),
	}
	events[3].ServiceTier = "priority"
	for index := range events {
		events[index].AuthFileSnapshot = "coverage.json"
		events[index].Provider = "openai"
		events[index].AuthProviderSnapshot = "openai"
	}
	if _, err := db.InsertEvents(ctx, events); err != nil {
		t.Fatal(err)
	}
	catchUpMonitoringArchiveDeleteReadiness(t, ctx, db)
	request := Request{
		FromMS: fromMS, ToMS: fromMS + 4*hour, NowMS: fromMS + 4*hour, TimeZone: "Asia/Shanghai",
		Include: Include{Summary: true, SummaryProfile: "compact", SummaryComparison: true, Timeline: true, ModelStats: true, ModelShare: true, Granularity: "hour"},
	}
	want, err := New(db, true).Analytics(ctx, request)
	if err != nil || want.Summary == nil || want.Summary.TotalCalls != 7 || want.Summary.TotalCost <= 0 {
		t.Fatalf("baseline analytics: summary=%#v error=%v", want.Summary, err)
	}
	archiveMonitoringEventsThrough(t, ctx, db, fromMS+2*hour)
	// Archived hourly counters/pricing remain exact, but percentile fidelity
	// still requires raw events under the existing analytics contract.
	for index := range want.Timeline {
		if want.Timeline[index].BucketMS < fromMS+2*hour {
			want.Timeline[index].P95LatencyMS = nil
			want.Timeline[index].P95TTFTMS = nil
		}
	}
	return db, sqlDB, request, want
}

func assertPricingCoverageAnalytics(t *testing.T, got, want Response) {
	t.Helper()
	if !reflect.DeepEqual(got.Summary, want.Summary) || !reflect.DeepEqual(got.SummaryComparison, want.SummaryComparison) ||
		!reflect.DeepEqual(got.Timeline, want.Timeline) || !reflect.DeepEqual(got.ModelStats, want.ModelStats) ||
		!reflect.DeepEqual(got.ModelShare, want.ModelShare) {
		t.Fatalf("recovered pricing differs from complete baseline\nsummary=%#v / %#v\ncomparison=%#v / %#v\ntimeline=%#v / %#v\nmodels=%#v / %#v",
			got.Summary, want.Summary, got.SummaryComparison, want.SummaryComparison, got.Timeline, want.Timeline, got.ModelStats, want.ModelStats)
	}
}

func pricingCoverageCounts(t *testing.T, db *sql.DB) [6]int64 {
	t.Helper()
	var result [6]int64
	if err := db.QueryRow(`select
		(select count(*) from usage_events),
		(select count(*) from usage_monitoring_event_projection_v1),
		(select count(*) from usage_pricing_hourly_rollups_v1),
		(select coalesce(sum(calls), 0) from usage_pricing_hourly_rollups_v1),
		(select count(*) from usage_pricing_account_rollups_v1),
		(select count(*) from usage_archive_event_refs where raw_deleted_at_ms is not null)`).Scan(
		&result[0], &result[1], &result[2], &result[3], &result[4], &result[5],
	); err != nil {
		t.Fatal(err)
	}
	return result
}

func modelIdentityMismatchFixture(t *testing.T) (*store.Store, *sql.DB, int64) {
	t.Helper()
	sqlDB, err := sqliterepo.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	db := store.New(sqlDB)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	fromMS := time.Date(2026, time.July, 2, 1, 0, 0, 0, time.UTC).UnixMilli()
	hour := time.Hour.Milliseconds()
	if err := db.SaveModelPrices(ctx, map[string]store.ModelPrice{
		"gpt-5.6-sol": {Prompt: 2, Completion: 8},
	}); err != nil {
		t.Fatal(err)
	}
	latency := int64(250)
	prior := monitoringEvent("mismatch-prior", fromMS-hour+1_000, "gpt-5.6-sol", "a", "a", false, 100_000, 20, 0, 0, 100_020, &latency)
	current := monitoringEvent("mismatch-current", fromMS+1_000, "gpt-5.6-sol", "a", "a", false, 120_000, 50, 0, 0, 120_050, &latency)
	for _, evt := range []*usage.Event{&prior, &current} {
		evt.Provider = "openai"
		evt.AuthProviderSnapshot = "openai"
		evt.AuthFileSnapshot = "coverage.json"
		evt.APIKeyHash = "hash-1"
	}
	if _, err := db.InsertEvents(ctx, []usage.Event{prior, current}); err != nil {
		t.Fatal(err)
	}
	catchUpMonitoringArchiveDeleteReadiness(t, ctx, db)
	return db, sqlDB, fromMS
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func TestMonitoringAnalyticsPrimaryDegradedWithHealthyComparison(t *testing.T) {
	db, sqlDB, fromMS := modelIdentityMismatchFixture(t)
	ctx := context.Background()
	hour := time.Hour.Milliseconds()

	if _, err := sqlDB.ExecContext(ctx, `
		update usage_hourly_aggregate_v1
		set model = 'gpt-5.6-sol-tw', billing_model = 'gpt-5.6-sol-tw'
		where bucket_ms = ? and model = 'gpt-5.6-sol'
	`, fromMS); err != nil {
		t.Fatalf("corrupt primary aggregate model: %v", err)
	}

	resp, err := New(db, true).Analytics(ctx, Request{
		FromMS:   fromMS,
		ToMS:     fromMS + hour,
		NowMS:    fromMS + hour,
		TimeZone: "UTC",
		Include: Include{
			Summary:           true,
			SummaryProfile:    "compact",
			SummaryComparison: true,
			Timeline:          true,
			Granularity:       "hour",
		},
	})
	if err != nil {
		t.Fatalf("analytics with primary degraded and healthy comparison: %v", err)
	}
	if !resp.Coverage.PricingUnavailable {
		t.Fatal("expected primary Coverage.PricingUnavailable=true")
	}
	if resp.Coverage.ComparisonPricingUnavailable {
		t.Fatal("expected Coverage.ComparisonPricingUnavailable=false when comparison window is healthy")
	}
	if resp.Coverage.PricingDegradedReason != "model_identity_mismatch" {
		t.Fatalf("PricingDegradedReason = %q, want model_identity_mismatch", resp.Coverage.PricingDegradedReason)
	}
	if resp.Summary == nil || resp.Summary.TotalCalls != 1 || resp.Summary.TotalCost != 0 {
		t.Fatalf("unexpected primary summary: %#v", resp.Summary)
	}
	if resp.SummaryComparison == nil {
		t.Fatal("expected SummaryComparison to remain populated when comparison window is healthy")
	}
	if resp.SummaryComparison.TotalCalls != 1 || resp.SummaryComparison.TotalCost != 0 {
		t.Fatalf("unexpected SummaryComparison: %#v", resp.SummaryComparison)
	}
	if !containsString(resp.Coverage.FidelityLimitations, "pricing_metrics_unavailable") {
		t.Fatalf("missing pricing_metrics_unavailable in FidelityLimitations: %#v", resp.Coverage.FidelityLimitations)
	}
	if containsString(resp.Coverage.FidelityLimitations, "comparison_pricing_unavailable") {
		t.Fatalf("unexpected comparison_pricing_unavailable in FidelityLimitations: %#v", resp.Coverage.FidelityLimitations)
	}
}

func TestMonitoringAnalyticsPrimaryDegradedWithComparisonDegraded(t *testing.T) {
	db, sqlDB, fromMS := modelIdentityMismatchFixture(t)
	ctx := context.Background()
	hour := time.Hour.Milliseconds()

	if _, err := sqlDB.ExecContext(ctx, `
		update usage_hourly_aggregate_v1
		set model = 'gpt-5.6-sol-tw', billing_model = 'gpt-5.6-sol-tw'
		where model = 'gpt-5.6-sol'
	`); err != nil {
		t.Fatalf("corrupt primary and comparison aggregate model: %v", err)
	}

	resp, err := New(db, true).Analytics(ctx, Request{
		FromMS:   fromMS,
		ToMS:     fromMS + hour,
		NowMS:    fromMS + hour,
		TimeZone: "UTC",
		Include: Include{
			Summary:           true,
			SummaryProfile:    "compact",
			SummaryComparison: true,
			Timeline:          true,
			Granularity:       "hour",
		},
	})
	if err != nil {
		t.Fatalf("analytics with primary and comparison degraded: %v", err)
	}
	if !resp.Coverage.PricingUnavailable || !resp.Coverage.ComparisonPricingUnavailable {
		t.Fatalf("expected both pricing flags unavailable: %#v", resp.Coverage)
	}
	if resp.Coverage.PricingDegradedReason != "model_identity_mismatch" {
		t.Fatalf("PricingDegradedReason = %q, want model_identity_mismatch", resp.Coverage.PricingDegradedReason)
	}
	if resp.Coverage.ComparisonDegradedReason != "model_identity_mismatch" {
		t.Fatalf("ComparisonDegradedReason = %q, want model_identity_mismatch", resp.Coverage.ComparisonDegradedReason)
	}
	if resp.SummaryComparison != nil {
		t.Fatalf("expected SummaryComparison=nil when comparison window also degraded: %#v", resp.SummaryComparison)
	}
	if !containsString(resp.Coverage.FidelityLimitations, "pricing_metrics_unavailable") ||
		!containsString(resp.Coverage.FidelityLimitations, "comparison_pricing_unavailable") {
		t.Fatalf("unexpected FidelityLimitations: %#v", resp.Coverage.FidelityLimitations)
	}
}

func TestMonitoringAnalyticsCanceledContextFailsClosed(t *testing.T) {
	db, _, fromMS := modelIdentityMismatchFixture(t)
	hour := time.Hour.Milliseconds()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := New(db, true).Analytics(canceledCtx, Request{
		FromMS:   fromMS,
		ToMS:     fromMS + hour,
		NowMS:    fromMS + hour,
		TimeZone: "UTC",
		Include: Include{
			Summary:           true,
			SummaryProfile:    "compact",
			SummaryComparison: true,
			Timeline:          true,
			Granularity:       "hour",
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Analytics(canceledCtx) err = %v, want errors.Is(..., context.Canceled)", err)
	}
}

func TestAnalyticsPricingRollupQueryErrorOnArchivedClearingProjectionFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{
			name: "corrupted column type scan error",
			sql:  `update usage_pricing_hourly_rollups_v1 set failed = 'corrupt' where failed = 0`,
		},
		{
			name: "broken column SQL error",
			sql:  `alter table usage_pricing_hourly_rollups_v1 rename column input_tokens to unavailable_input_tokens`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, sqlDB, request, _ := pricingCoverageFixture(t)
			ctx := context.Background()
			if _, err := sqlDB.ExecContext(ctx, `update usage_monitoring_rollup_state set status = 'clearing' where rollup_name = 'projection_v1'`); err != nil {
				t.Fatal(err)
			}
			if _, err := sqlDB.ExecContext(ctx, tc.sql); err != nil {
				t.Fatal(err)
			}

			got, err := New(db, true).Analytics(ctx, request)
			if err == nil || !errors.Is(err, store.ErrUsagePricingRecoveryFailed) || errors.Is(err, store.ErrUsagePricingCoverageIncomplete) {
				t.Fatalf("expected ErrUsagePricingRecoveryFailed, got err=%v", err)
			}
			if got.Summary != nil || got.Coverage != nil {
				t.Fatalf("pricing rollup query error must fail closed without degraded response: summary=%#v coverage=%#v", got.Summary, got.Coverage)
			}
		})
	}
}

func TestAnalyticsStandaloneAPIKeyTimelineDegradesWhenPricingUnavailable(t *testing.T) {
	db, sqlDB, fromMS := modelIdentityMismatchFixture(t)
	ctx := context.Background()
	hour := time.Hour.Milliseconds()

	if _, err := sqlDB.ExecContext(
		ctx,
		`update usage_hourly_aggregate_v1 set model = 'gpt-5.6-sol-tw', billing_model = 'gpt-5.6-sol-tw' where bucket_ms = ?`,
		fromMS,
	); err != nil {
		t.Fatal(err)
	}

	assertDegradedCoverage := func(t *testing.T, coverage *AnalyticsCoverage) {
		t.Helper()
		if coverage == nil {
			t.Fatal("expected coverage to be populated when pricing degrades")
		}
		if !coverage.PricingUnavailable {
			t.Fatalf("expected coverage.pricing_unavailable=true, got: %#v", coverage)
		}
		if coverage.PricingDegradedReason != "model_identity_mismatch" {
			t.Fatalf("pricing_degraded_reason = %q, want model_identity_mismatch", coverage.PricingDegradedReason)
		}
		if coverage.PricingDegradedDetail == "" {
			t.Fatalf("expected non-empty pricing_degraded_detail: %#v", coverage)
		}
		if coverage.PricingAffectedFromMS != fromMS || coverage.PricingAffectedToMS != fromMS+hour {
			t.Fatalf("pricing affected range = [%d, %d), want [%d, %d)",
				coverage.PricingAffectedFromMS, coverage.PricingAffectedToMS, fromMS, fromMS+hour)
		}
		if coverage.RawDeletedEventCount != 0 {
			t.Fatalf("expected raw_deleted_event_count=0, got %d", coverage.RawDeletedEventCount)
		}
		if !containsString(coverage.FidelityLimitations, "pricing_metrics_unavailable") {
			t.Fatalf("missing pricing_metrics_unavailable in limitations: %#v", coverage.FidelityLimitations)
		}
	}

	t.Run("standalone api_key_timeline", func(t *testing.T) {
		got, err := New(db, true).Analytics(ctx, Request{
			FromMS:   fromMS,
			ToMS:     fromMS + hour,
			NowMS:    fromMS + hour,
			TimeZone: "UTC",
			Include: Include{
				APIKeyTimeline: true,
				Granularity:    "hour",
			},
		})
		if err != nil {
			t.Fatalf("standalone api_key_timeline degraded analytics failed: %v", err)
		}
		for _, point := range got.APIKeyTimeline {
			if point.Cost != 0 {
				t.Fatalf("expected zero cost on degraded api_key_timeline point: %#v", point)
			}
		}
		assertDegradedCoverage(t, got.Coverage)
	})

	t.Run("standalone credential_timeline", func(t *testing.T) {
		got, err := New(db, true).Analytics(ctx, Request{
			FromMS:   fromMS,
			ToMS:     fromMS + hour,
			NowMS:    fromMS + hour,
			TimeZone: "UTC",
			Include: Include{
				CredentialTimeline: true,
				Granularity:        "hour",
			},
		})
		if err != nil {
			t.Fatalf("standalone credential_timeline degraded analytics failed: %v", err)
		}
		if len(got.CredentialTimeline) == 0 {
			t.Fatal("expected non-empty credential_timeline")
		}
		for _, point := range got.CredentialTimeline {
			if point.Calls <= 0 || point.Cost != 0 {
				t.Fatalf("expected non-zero calls and zero cost on degraded credential_timeline point: %#v", point)
			}
		}
		assertDegradedCoverage(t, got.Coverage)
	})

	t.Run("standalone heatmap", func(t *testing.T) {
		got, err := New(db, true).Analytics(ctx, Request{
			FromMS:   fromMS,
			ToMS:     fromMS + hour,
			NowMS:    fromMS + hour,
			TimeZone: "UTC",
			Include: Include{
				Heatmap: true,
			},
		})
		if err != nil {
			t.Fatalf("standalone heatmap degraded analytics failed: %v", err)
		}
		if len(got.Heatmap) == 0 {
			t.Fatal("expected non-empty heatmap")
		}
		for _, point := range got.Heatmap {
			if point.Calls <= 0 || point.Cost != 0 {
				t.Fatalf("expected non-zero calls and zero cost on degraded heatmap point: %#v", point)
			}
		}
		assertDegradedCoverage(t, got.Coverage)
	})

	t.Run("standalone filter_options", func(t *testing.T) {
		got, err := New(db, true).Analytics(ctx, Request{
			FromMS:   fromMS,
			ToMS:     fromMS + hour,
			NowMS:    fromMS + hour,
			TimeZone: "UTC",
			Include: Include{
				FilterOptions: true,
			},
		})
		if err != nil {
			t.Fatalf("standalone filter_options degraded analytics failed: %v", err)
		}
		if got.FilterOptions == nil || len(got.FilterOptions.ModelStats) == 0 {
			t.Fatalf("expected populated filter_options, got: %#v", got.FilterOptions)
		}
		for _, row := range got.FilterOptions.ModelStats {
			if row.Cost != 0 {
				t.Fatalf("expected zero cost on degraded filter_options model stat: %#v", row)
			}
		}
		for _, row := range got.FilterOptions.AccountStats {
			if row.Cost != 0 {
				t.Fatalf("expected zero cost on degraded filter_options account stat: %#v", row)
			}
		}
		for _, row := range got.FilterOptions.ChannelShare {
			if row.Cost != 0 {
				t.Fatalf("expected zero cost on degraded filter_options channel share: %#v", row)
			}
		}
		assertDegradedCoverage(t, got.Coverage)
	})
}

func TestAnalyticsStandaloneIdentityStatsDegradeWhenArchivedPricingUnavailable(t *testing.T) {
	db, sqlDB, request, _ := pricingCoverageFixture(t)
	ctx := context.Background()

	if _, err := sqlDB.ExecContext(ctx, `
		delete from usage_pricing_hourly_rollups_v1;
		update usage_monitoring_rollup_state set status = 'clearing' where rollup_name = 'projection_v1'
	`); err != nil {
		t.Fatal(err)
	}

	got, err := New(db, true).Analytics(ctx, Request{
		FromMS:   request.FromMS,
		ToMS:     request.ToMS,
		NowMS:    request.NowMS,
		TimeZone: "UTC",
		Include: Include{
			ProviderStats: true,
			AccountStats:  true,
			APIKeyStats:   true,
		},
	})
	if err != nil {
		t.Fatalf("standalone identity stats degraded analytics failed: %v", err)
	}
	if got.Coverage == nil || !got.Coverage.PricingUnavailable {
		t.Fatalf("expected coverage.pricing_unavailable=true, got: %#v", got.Coverage)
	}
	if got.Coverage.PricingDegradedReason == "" || got.Coverage.PricingDegradedDetail == "" {
		t.Fatalf("expected populated pricing diagnostic, got: %#v", got.Coverage)
	}
	if !containsString(got.Coverage.FidelityLimitations, "pricing_metrics_unavailable") {
		t.Fatalf("missing pricing_metrics_unavailable in limitations: %#v", got.Coverage.FidelityLimitations)
	}
	if len(got.ProviderStats) == 0 || len(got.AccountStats) == 0 || len(got.APIKeyStats) == 0 {
		t.Fatalf("expected non-empty identity stats: providers=%d accounts=%d apiKeys=%d",
			len(got.ProviderStats), len(got.AccountStats), len(got.APIKeyStats))
	}
	for _, row := range got.ProviderStats {
		if row.Calls <= 0 || row.Cost != 0 {
			t.Fatalf("expected zero cost on degraded provider stat: %#v", row)
		}
		for _, modelRow := range row.Models {
			if modelRow.Cost != 0 {
				t.Fatalf("expected zero cost on degraded provider model stat: %#v", modelRow)
			}
		}
	}
	for _, row := range got.AccountStats {
		if row.Calls <= 0 || row.Cost != 0 {
			t.Fatalf("expected zero cost on degraded account stat: %#v", row)
		}
		for _, modelRow := range row.Models {
			if modelRow.Cost != 0 {
				t.Fatalf("expected zero cost on degraded account model stat: %#v", modelRow)
			}
		}
	}
	for _, row := range got.APIKeyStats {
		if row.Calls <= 0 || row.Cost != 0 {
			t.Fatalf("expected zero cost on degraded api key stat: %#v", row)
		}
		for _, modelRow := range row.Models {
			if modelRow.Cost != 0 {
				t.Fatalf("expected zero cost on degraded api key model stat: %#v", modelRow)
			}
		}
		for _, ctxRow := range row.Contexts {
			if ctxRow.Cost != 0 {
				t.Fatalf("expected zero cost on degraded api key context stat: %#v", ctxRow)
			}
		}
	}
}

func TestAnalyticsStandaloneSubHourTimezoneTimelineAndAnomaliesDegradeWithoutCostSpike(t *testing.T) {
	sqlDB, err := sqliterepo.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	db := store.New(sqlDB)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	fromMS := time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	hour := time.Hour.Milliseconds()
	if err := db.SaveModelPrices(ctx, map[string]store.ModelPrice{
		"tiered":  {Prompt: 1, Completion: 2},
		"service": {Prompt: 4, Completion: 8},
	}); err != nil {
		t.Fatal(err)
	}
	latency := int64(200)
	events := []usage.Event{
		monitoringEvent("kolkata-archived-0", fromMS+1_000, "tiered", "a", "a", false, 100_000, 100, 0, 0, 100_100, &latency),
		monitoringEvent("kolkata-archived-1", fromMS+hour+1_000, "tiered", "a", "a", false, 100_000, 100, 0, 0, 100_100, &latency),
		monitoringEvent("kolkata-live-low", fromMS+2*hour+1_000, "tiered", "a", "a", false, 10_000, 10, 0, 0, 10_010, &latency),
		monitoringEvent("kolkata-live-high", fromMS+3*hour+1_000, "service", "b", "b", false, 500_000, 100, 0, 0, 500_100, &latency),
	}
	for index := range events {
		events[index].AuthFileSnapshot = "coverage.json"
		events[index].Provider = "openai"
		events[index].AuthProviderSnapshot = "openai"
	}
	if _, err := db.InsertEvents(ctx, events); err != nil {
		t.Fatal(err)
	}
	catchUpMonitoringArchiveDeleteReadiness(t, ctx, db)
	archiveMonitoringEventsThrough(t, ctx, db, fromMS+2*hour)

	req := Request{
		FromMS:   fromMS,
		ToMS:     fromMS + 4*hour,
		NowMS:    fromMS + 4*hour,
		TimeZone: "Asia/Kolkata",
		Include: Include{
			Timeline:      true,
			AnomalyPoints: true,
			Granularity:   "hour",
		},
	}

	// Baseline check: with healthy pricing, the live bucket jump emits a cost_spike anomaly.
	healthy, err := New(db, true).Analytics(ctx, req)
	if err != nil {
		t.Fatalf("healthy Asia/Kolkata analytics failed: %v", err)
	}
	sawHealthyCostSpike := false
	for _, anomaly := range healthy.AnomalyPoints {
		if containsString(anomaly.MetricKeys, "cost_spike") {
			sawHealthyCostSpike = true
			break
		}
	}
	if !sawHealthyCostSpike {
		t.Fatalf("expected healthy baseline to emit cost_spike so degradation is meaningfully tested: timeline=%#v anomalies=%#v",
			healthy.Timeline, healthy.AnomalyPoints)
	}

	// Degrade archived pricing coverage.
	if _, err := sqlDB.ExecContext(ctx, `
		delete from usage_pricing_hourly_rollups_v1;
		update usage_monitoring_rollup_state set status = 'clearing' where rollup_name = 'projection_v1'
	`); err != nil {
		t.Fatal(err)
	}

	got, err := New(db, true).Analytics(ctx, req)
	if err != nil {
		t.Fatalf("degraded Asia/Kolkata analytics failed: %v", err)
	}
	if got.Coverage == nil || !got.Coverage.PricingUnavailable {
		t.Fatalf("expected coverage.pricing_unavailable=true, got: %#v", got.Coverage)
	}
	if got.Coverage.PricingDegradedReason == "" {
		t.Fatalf("expected non-empty pricing_degraded_reason: %#v", got.Coverage)
	}
	if !containsString(got.Coverage.FidelityLimitations, "pricing_metrics_unavailable") {
		t.Fatalf("missing pricing_metrics_unavailable in limitations: %#v", got.Coverage.FidelityLimitations)
	}
	if len(got.Timeline) < 2 {
		t.Fatalf("expected at least 2 live timeline buckets, got %d: %#v", len(got.Timeline), got.Timeline)
	}
	for _, point := range got.Timeline {
		if point.Cost != 0 {
			t.Fatalf("expected zero timeline cost on degraded Asia/Kolkata window: %#v", point)
		}
	}
	for _, anomaly := range got.AnomalyPoints {
		if containsString(anomaly.MetricKeys, "cost_spike") {
			t.Fatalf("degraded pricing must not emit cost_spike anomaly: %#v", anomaly)
		}
	}
}

func TestAnalyticsStandaloneAccountStatsRetainedEdgeIncompleteFailsClosed(t *testing.T) {
	db, sqlDB, request, _ := pricingCoverageFixture(t)
	ctx := context.Background()

	// Shift start into the middle of an archived hour so LeftEdgeDeleted=true requires projection_v1.
	if _, err := sqlDB.ExecContext(ctx, `delete from usage_monitoring_event_projection_v1 where event_id not in (select id from usage_events)`); err != nil {
		t.Fatal(err)
	}
	got, err := New(db, true).Analytics(ctx, Request{
		FromMS:   request.FromMS + 500,
		ToMS:     request.ToMS,
		NowMS:    request.NowMS,
		TimeZone: "UTC",
		Include: Include{
			AccountStats: true,
		},
	})
	if !errors.Is(err, store.ErrUsagePricingCoverageIncomplete) {
		t.Fatalf("expected ErrUsagePricingCoverageIncomplete on retained_edge_incomplete, got err=%v", err)
	}
	if got.AccountStats != nil || got.Coverage != nil {
		t.Fatalf("retained_edge_incomplete must fail closed without degradation: accounts=%#v coverage=%#v", got.AccountStats, got.Coverage)
	}
}
