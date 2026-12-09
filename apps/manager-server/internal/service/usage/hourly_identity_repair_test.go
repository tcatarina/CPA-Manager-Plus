package usage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usageaggregate"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/testutil"
	usageparser "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usage"
)

func TestServiceRepairHourlyIdentityCoordinatesWithArchiveLockAndRepairs(t *testing.T) {
	ctx := context.Background()
	cfg := testutil.NewConfig(t)
	st := testutil.NewStore(t, cfg)
	svc := New(st, WithArchive(ArchiveConfig{
		Directory:             cfg.UsageArchiveDir,
		AggregateReadsEnabled: true,
	}))

	hourMS := int64(time.Hour / time.Millisecond)
	bucketMS := time.Date(2026, 9, 2, 18, 0, 0, 0, time.UTC).UnixMilli()
	sum := sha256.Sum256([]byte("svc-repair-1"))
	inputTokens := int64(500)
	if _, err := st.InsertEvents(ctx, []usageparser.Event{{
		EventHash:                  hex.EncodeToString(sum[:]),
		TimestampMS:                bucketMS + 1000,
		Timestamp:                  time.UnixMilli(bucketMS + 1000).UTC().Format(time.RFC3339Nano),
		Provider:                   "openai",
		Model:                      "gpt-5.6-sol",
		RequestedModel:             "gpt-5.6-sol",
		ResolvedModel:              "gpt-5.6-sol",
		ServiceTier:                "default",
		InputTokens:                inputTokens,
		OutputTokens:               250,
		NormalizedTotalInputTokens: inputTokens,
		TotalTokens:                750,
		CreatedAtMS:                bucketMS + 1001,
	}}); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	for {
		res, err := st.CatchUpUsageHourlyAggregate(ctx, 100, bucketMS+hourMS)
		if err != nil {
			t.Fatalf("catch up hourly aggregate: %v", err)
		}
		if !res.Pending {
			break
		}
	}
	for {
		res, err := st.CatchUpUsagePricing(ctx, 100, bucketMS+hourMS)
		if err != nil {
			t.Fatalf("catch up pricing rollup: %v", err)
		}
		if !res.Pending {
			break
		}
	}

	rawDB, err := sqliterepo.Open(cfg.DBPath)
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	if _, err := rawDB.ExecContext(ctx, `update usage_hourly_aggregate_v1
		set model = 'gpt-5.6-sol-tw'
		where bucket_ms = ?`, bucketMS); err != nil {
		t.Fatalf("seed stale row: %v", err)
	}

	// While archive manager holds its in-process mutex, apply must fail closed immediately with lock error.
	svc.archive.mu.Lock()
	_, lockedErr := svc.RepairHourlyIdentity(ctx, HourlyIdentityRepairOptions{DryRun: false})
	svc.archive.mu.Unlock()
	if !errors.Is(lockedErr, ErrHourlyIdentityRepairMaintenanceLocked) || !errors.Is(lockedErr, ErrArchiveMaintenanceLocked) {
		t.Fatalf("locked service repair error = %v, want maintenance locked sentinel", lockedErr)
	}

	// Invalid request options must return invalid request even when lock is held.
	svc.archive.mu.Lock()
	_, invalidErr := svc.RepairHourlyIdentity(ctx, HourlyIdentityRepairOptions{DryRun: false, FromMS: 100, ToMS: 50})
	svc.archive.mu.Unlock()
	if !errors.Is(invalidErr, ErrHourlyIdentityRepairInvalidRequest) {
		t.Fatalf("invalid options error = %v, want ErrHourlyIdentityRepairInvalidRequest", invalidErr)
	}

	// Dry-run succeeds without mutating rows.
	dryRes, err := svc.RepairHourlyIdentity(ctx, HourlyIdentityRepairOptions{DryRun: true})
	if err != nil {
		t.Fatalf("service dry-run repair: %v", err)
	}
	if dryRes.DriftedBuckets != 1 || dryRes.RepairedBuckets != 0 || len(dryRes.Buckets) != 1 ||
		dryRes.Buckets[0].Status != usageaggregate.RepairBucketStatusWouldRepair {
		t.Fatalf("service dry-run result = %+v", dryRes)
	}

	// Apply repairs cleanly.
	applyRes, err := svc.RepairHourlyIdentity(ctx, HourlyIdentityRepairOptions{DryRun: false})
	if err != nil {
		t.Fatalf("service apply repair: %v", err)
	}
	if applyRes.RepairedBuckets != 1 || applyRes.Buckets[0].Status != usageaggregate.RepairBucketStatusRepaired {
		t.Fatalf("service apply result = %+v", applyRes)
	}

	// Verify DB row model is now repaired.
	var modelAfter string
	if err := rawDB.QueryRowContext(ctx, `select model from usage_hourly_aggregate_v1 where bucket_ms = ?`, bucketMS).Scan(&modelAfter); err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("query repaired row: %v", err)
	}
	if modelAfter != "gpt-5.6-sol" {
		t.Fatalf("model after service repair = %q, want gpt-5.6-sol", modelAfter)
	}
}
