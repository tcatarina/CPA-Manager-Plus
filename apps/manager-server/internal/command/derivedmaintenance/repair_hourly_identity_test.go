package derivedmaintenance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/processlock"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usageaggregate"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/store"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usage"
)

func seedRepairCLIFixture(t *testing.T) (string, int64, int64) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "usage.sqlite")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	hourMS := int64(time.Hour / time.Millisecond)
	hour1 := time.Date(2026, 9, 2, 17, 0, 0, 0, time.UTC).UnixMilli()
	hour2 := hour1 + hourMS

	makeEv := func(name string, ts int64) usage.Event {
		sum := sha256.Sum256([]byte(name))
		in := int64(1000)
		return usage.Event{
			EventHash:                  hex.EncodeToString(sum[:]),
			TimestampMS:                ts,
			Timestamp:                  time.UnixMilli(ts).UTC().Format(time.RFC3339Nano),
			Provider:                   "openai",
			Model:                      "gpt-5.6-sol",
			RequestedModel:             "gpt-5.6-sol",
			ResolvedModel:              "gpt-5.6-sol",
			ServiceTier:                "default",
			InputTokens:                in,
			OutputTokens:               500,
			NormalizedTotalInputTokens: in,
			TotalTokens:                1500,
			CreatedAtMS:                ts + 1,
		}
	}
	if _, err := st.InsertEvents(ctx, []usage.Event{
		makeEv("cli-1", hour1+1000),
		makeEv("cli-2", hour2+1000),
	}); err != nil {
		_ = st.Close()
		t.Fatalf("insert events: %v", err)
	}
	for {
		res, err := st.CatchUpUsageHourlyAggregate(ctx, 100, hour2+hourMS)
		if err != nil {
			_ = st.Close()
			t.Fatalf("catch up hourly aggregate: %v", err)
		}
		if !res.Pending {
			break
		}
	}
	for {
		res, err := st.CatchUpUsagePricing(ctx, 100, hour2+hourMS)
		if err != nil {
			_ = st.Close()
			t.Fatalf("catch up pricing rollup: %v", err)
		}
		if !res.Pending {
			break
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	db, err := sql.Open("sqlite", repairSQLiteDSN(dbPath))
	if err != nil {
		t.Fatalf("open fixture db: %v", err)
	}
	if _, err := db.Exec(`update usage_hourly_aggregate_v1 set model = 'gpt-5.6-sol-tw'`); err != nil {
		_ = db.Close()
		t.Fatalf("seed stale model rows: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close fixture db: %v", err)
	}
	return dbPath, hour1, hour2
}

func TestRunRepairHourlyIdentityDryRunAndApplyWithBounds(t *testing.T) {
	dbPath, hour1, hour2 := seedRepairCLIFixture(t)
	hourMS := int64(time.Hour / time.Millisecond)

	// Default mode (no --apply) must dry-run and leave rows untouched.
	var dryOut, dryErr bytes.Buffer
	if err := RunRepairHourlyIdentity(context.Background(), []string{"--db-path", dbPath}, &dryOut, &dryErr); err != nil {
		t.Fatalf("dry-run CLI error = %v stderr=%s", err, dryErr.String())
	}
	var dryRes usageaggregate.HourlyIdentityRepairResult
	if err := json.Unmarshal(dryOut.Bytes(), &dryRes); err != nil {
		t.Fatalf("decode dry-run JSON %q: %v", dryOut.String(), err)
	}
	if !dryRes.DryRun || dryRes.SourceMode != usageaggregate.RepairSourceModeRaw ||
		dryRes.InspectedBuckets != 2 || dryRes.DriftedBuckets != 2 || dryRes.RepairedBuckets != 0 ||
		len(dryRes.Buckets) != 2 || dryRes.Buckets[0].Status != usageaggregate.RepairBucketStatusWouldRepair {
		t.Fatalf("dry-run result = %+v", dryRes)
	}

	// Scoped --apply with [--from-ms, --to-ms) repairs only hour1.
	var apply1Out, apply1Err bytes.Buffer
	if err := RunRepairHourlyIdentity(context.Background(), []string{
		"--db-path", dbPath,
		"--apply",
		"--from-ms", strconv.FormatInt(hour1, 10),
		"--to-ms", strconv.FormatInt(hour2, 10),
		"--max-buckets", "10",
	}, &apply1Out, &apply1Err); err != nil {
		t.Fatalf("scoped apply CLI error = %v stderr=%s", err, apply1Err.String())
	}
	var apply1Res usageaggregate.HourlyIdentityRepairResult
	if err := json.Unmarshal(apply1Out.Bytes(), &apply1Res); err != nil {
		t.Fatalf("decode apply1 JSON: %v", err)
	}
	if apply1Res.DryRun || apply1Res.InspectedBuckets != 1 || apply1Res.DriftedBuckets != 1 ||
		apply1Res.RepairedBuckets != 1 || apply1Res.Buckets[0].BucketMS != hour1 {
		t.Fatalf("apply1 result = %+v", apply1Res)
	}

	// Full --apply repairs remaining hour2.
	var apply2Out, apply2Err bytes.Buffer
	if err := RunRepairHourlyIdentity(context.Background(), []string{
		"--db-path", dbPath,
		"--apply",
	}, &apply2Out, &apply2Err); err != nil {
		t.Fatalf("full apply CLI error = %v stderr=%s", err, apply2Err.String())
	}
	var apply2Res usageaggregate.HourlyIdentityRepairResult
	if err := json.Unmarshal(apply2Out.Bytes(), &apply2Res); err != nil {
		t.Fatalf("decode apply2 JSON: %v", err)
	}
	if apply2Res.DriftedBuckets != 1 || apply2Res.RepairedBuckets != 1 || apply2Res.Buckets[0].BucketMS != hour2 {
		t.Fatalf("apply2 result = %+v", apply2Res)
	}

	// Repeated --apply is idempotent (0 drifted, 0 repaired) and snapshot reads cleanly.
	var apply3Out, apply3Err bytes.Buffer
	if err := RunRepairHourlyIdentity(context.Background(), []string{"--db-path", dbPath, "--apply"}, &apply3Out, &apply3Err); err != nil {
		t.Fatalf("idempotent apply CLI error = %v stderr=%s", err, apply3Err.String())
	}
	var apply3Res usageaggregate.HourlyIdentityRepairResult
	if err := json.Unmarshal(apply3Out.Bytes(), &apply3Res); err != nil {
		t.Fatalf("decode apply3 JSON: %v", err)
	}
	if apply3Res.DriftedBuckets != 0 || apply3Res.RepairedBuckets != 0 || len(apply3Res.Buckets) != 0 {
		t.Fatalf("idempotent result = %+v", apply3Res)
	}

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st.Close()
	snap, err := st.LoadUsageHourlyPricingSnapshot(context.Background(),
		store.UsageHourlyAggregateFilter{FromMS: hour1, ToMS: hour2 + hourMS, IncludeFailed: true},
		store.UsagePricingHourlyFilter{FromMS: hour1, ToMS: hour2 + hourMS, IncludeFailed: true},
	)
	if err != nil || !snap.PricingAvailable || len(snap.AggregateRows) != 2 {
		t.Fatalf("snapshot after CLI repair: snap=%+v err=%v", snap, err)
	}
}

func TestRunRepairHourlyIdentityRejectsActiveProcessLockAndInvalidFlags(t *testing.T) {
	dbPath, hour1, _ := seedRepairCLIFixture(t)

	// Invalid flag combinations must fail cleanly.
	for _, args := range [][]string{
		{"--db-path", dbPath, "--from-ms", "-1"},
		{"--db-path", dbPath, "--to-ms", "0"},
		{"--db-path", dbPath, "--from-ms", strconv.FormatInt(hour1, 10), "--to-ms", strconv.FormatInt(hour1, 10)},
		{"--db-path", dbPath, "--max-buckets", "0"},
		{"--db-path", dbPath, "unexpected-arg"},
	} {
		var out, errBuf bytes.Buffer
		if err := RunRepairHourlyIdentity(context.Background(), args, &out, &errBuf); err == nil {
			t.Fatalf("args %v unexpectedly succeeded", args)
		}
	}

	// Active process lock must be rejected before mutating the DB.
	lock, err := processlock.Acquire(dbPath)
	if err != nil {
		t.Fatalf("acquire process lock: %v", err)
	}
	defer lock.Close()

	var out, errBuf bytes.Buffer
	err = RunRepairHourlyIdentity(context.Background(), []string{"--db-path", dbPath, "--apply"}, &out, &errBuf)
	if !errors.Is(err, processlock.ErrLocked) || !strings.Contains(err.Error(), "stop Manager Server") {
		t.Fatalf("locked CLI error = %v", err)
	}

	// --help exits cleanly without error.
	var helpOut, helpErr bytes.Buffer
	if err := RunRepairHourlyIdentity(context.Background(), []string{"--help"}, &helpOut, &helpErr); err != nil {
		t.Fatalf("--help error = %v", err)
	}
	if !strings.Contains(helpErr.String(), "repair-usage-hourly-identity") {
		t.Fatalf("help output = %q", helpErr.String())
	}
}

func TestRunRepairHourlyIdentityFailsClosedOnIncompleteRetainedProjection(t *testing.T) {
	dbPath, hour1, hour2 := seedRepairCLIFixture(t)
	hourMS := int64(time.Hour / time.Millisecond)

	db, err := sql.Open("sqlite", repairSQLiteDSN(dbPath))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	var eventHash string
	var ts int64
	if err := db.QueryRow(`select event_hash, timestamp_ms from usage_events where id = 1`).Scan(&eventHash, &ts); err != nil {
		_ = db.Close()
		t.Fatalf("read event 1: %v", err)
	}
	runID := strings.Repeat("f", 32)
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		{
			query: `insert into usage_archive_runs (
				id, mode, schema_version, format, status, cutoff_timestamp_ms, target_event_id,
				event_count, archived_event_count, deleted_event_count, created_at_ms, updated_at_ms
			) values (?, 'manual', 1, 'gzip-jsonl-v1', 'completed', ?, 1, 1, 1, 1, 1, 1)`,
			args: []any{runID, hour2 + hourMS},
		},
		{
			query: `insert into usage_archive_segments (
				run_id, sequence, status, file_name, first_event_id, last_event_id,
				min_timestamp_ms, max_timestamp_ms, event_count, uncompressed_bytes, compressed_bytes,
				content_sha256, event_hash_digest, created_at_ms, verified_at_ms
			) values (?, 1, 'verified', 'seg.jsonl.gz', 1, 1, ?, ?, 1, 10, 5, 'sha', 'digest', 1, 1)`,
			args: []any{runID, ts, ts},
		},
		{
			query: `insert into usage_archive_event_refs (
				event_hash, run_id, segment_sequence, raw_event_id, timestamp_ms, archived_at_ms, raw_deleted_at_ms
			) values (?, ?, 1, 1, ?, 1, 1)`,
			args: []any{eventHash, runID, ts},
		},
		{
			query: `delete from usage_events where id = 1`,
		},
	} {
		if _, err := db.Exec(stmt.query, stmt.args...); err != nil {
			_ = db.Close()
			t.Fatalf("prepare incomplete projection fixture: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	var out, errBuf bytes.Buffer
	err = RunRepairHourlyIdentity(context.Background(), []string{"--db-path", dbPath, "--apply"}, &out, &errBuf)
	if !errors.Is(err, usageaggregate.ErrHourlyIdentityRepairSourceIncomplete) {
		t.Fatalf("incomplete source CLI error = %v, want ErrHourlyIdentityRepairSourceIncomplete", err)
	}

	// Confirm 0 rows were modified.
	db, err = sql.Open("sqlite", repairSQLiteDSN(dbPath))
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer db.Close()
	var staleCount int
	if err := db.QueryRow(`select count(*) from usage_hourly_aggregate_v1 where bucket_ms in (?, ?) and model = 'gpt-5.6-sol-tw'`, hour1, hour2).Scan(&staleCount); err != nil {
		t.Fatalf("count stale rows: %v", err)
	}
	if staleCount != 2 {
		t.Fatalf("stale rows after fail-closed CLI = %d, want 2", staleCount)
	}
}
