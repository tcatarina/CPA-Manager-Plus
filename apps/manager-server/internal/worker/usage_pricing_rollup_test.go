package worker

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/store"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usage"
)

func TestUsagePricingRollupWorkerCatchUp(t *testing.T) {
	db := newUsagePricingRollupWorkerStore(t)
	ctx := context.Background()
	timestampMS := int64(1_800_000_001_000)
	if err := db.SaveModelPrices(ctx, map[string]store.ModelPrice{
		"gpt-a": {
			Prompt: 1,
			ContextTiers: []store.ModelPriceContextTier{
				{ThresholdTokens: 100, Prompt: 2, PromptConfigured: true},
			},
		},
	}); err != nil {
		t.Fatalf("save model prices: %v", err)
	}
	if _, err := db.InsertEvents(ctx, []usage.Event{usagePricingRollupWorkerEvent(
		"usage-pricing-worker-event",
		timestampMS,
		150,
	)}); err != nil {
		t.Fatalf("insert event: %v", err)
	}

	worker := NewUsagePricingRollupWorker(db)
	worker.batchLimit = 10
	worker.maxBatches = usageDerivedTaskCount
	if pending := worker.catchUp(ctx); pending {
		t.Fatal("completed catch-up reported pending work")
	}

	rows, state, available, err := db.UsagePricingHourlyRows(ctx, store.UsagePricingHourlyFilter{
		FromMS:        timestampMS - timestampMS%hourWindowMS,
		ToMS:          timestampMS - timestampMS%hourWindowMS + hourWindowMS,
		IncludeFailed: true,
	})
	if err != nil {
		t.Fatalf("query pricing rollup: %v", err)
	}
	if !available || state.Status != "ready" || state.CoverageEventID != 1 {
		t.Fatalf("pricing state = available:%v state:%#v", available, state)
	}
	if len(rows) != 1 || rows[0].Calls != 1 || rows[0].InputTokens != 150 || rows[0].ContextThresholdTokens != 100 {
		t.Fatalf("pricing rows = %#v", rows)
	}
	for _, rollupName := range []string{"projection_v1", "metadata_v1", "stats_v1", "codex_legacy_identity_v1"} {
		monitoringState, err := db.UsageMonitoringState(ctx, rollupName)
		if err != nil {
			t.Fatalf("monitoring state %s: %v", rollupName, err)
		}
		if monitoringState.Status != "ready" || monitoringState.CoverageEventID != 1 {
			t.Fatalf("monitoring state %s = %#v", rollupName, monitoringState)
		}
	}
}

func TestUsagePricingRollupWorkerLogsOnlyRebuildResults(t *testing.T) {
	logs := captureWorkerLogs(t)
	worker := NewUsagePricingRollupWorker(nil)
	worker.logTaskProgress(usageDerivedPricingTask, usageDerivedCatchUpResult{
		Processed:       1,
		CoverageEventID: 1,
		TargetEventID:   1,
	})
	if output := logs.String(); strings.Contains(output, "rebuild") {
		t.Fatalf("incremental result emitted rebuild logs:\n%s", output)
	}

	logs.Reset()
	worker.logTaskProgress(usageDerivedPricingTask, usageDerivedCatchUpResult{
		Processed:       1,
		CoverageEventID: 1,
		TargetEventID:   2,
		Pending:         true,
		Rebuilt:         true,
	})
	worker.logTaskProgress(usageDerivedPricingTask, usageDerivedCatchUpResult{
		Processed:       1,
		CoverageEventID: 2,
		TargetEventID:   2,
		Rebuilt:         true,
	})
	output := logs.String()
	for _, fragment := range []string{
		"pricing rebuild started",
		"pricing rebuild progress",
		"pricing rebuild completed",
	} {
		if !strings.Contains(output, fragment) {
			t.Fatalf("rebuild logs missing %q:\n%s", fragment, output)
		}
	}
}

func TestUsagePricingRollupWorkerContinuesPendingBacklog(t *testing.T) {
	db := newUsagePricingRollupWorkerStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	baseMS := int64(1_800_000_000_000)
	events := make([]usage.Event, 0, 5)
	for index := 0; index < 5; index++ {
		events = append(events, usagePricingRollupWorkerEvent(
			fmt.Sprintf("usage-pricing-worker-backlog-%d", index),
			baseMS+int64(index)*1000,
			int64(index+1),
		))
	}
	if _, err := db.InsertEvents(ctx, events); err != nil {
		t.Fatalf("insert events: %v", err)
	}

	worker := NewUsagePricingRollupWorker(db)
	worker.batchLimit = 1
	worker.maxBatches = 1
	worker.checkInterval = time.Hour
	worker.continuationDelay = time.Millisecond
	worker.Start(ctx)

	deadline := time.Now().Add(10 * time.Second)
	for {
		state, err := db.UsagePricingState(ctx)
		if err != nil {
			t.Fatalf("pricing state: %v", err)
		}
		if state.CoverageEventID == 5 && state.Status == "ready" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("backlog did not continue: state=%#v", state)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestUsagePricingRollupWorkerContinuesRevisionClearing(t *testing.T) {
	db := newUsagePricingRollupWorkerStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	threshold := func(value int64) store.ModelPrice {
		return store.ModelPrice{
			Prompt: 1,
			ContextTiers: []store.ModelPriceContextTier{
				{ThresholdTokens: value, Prompt: 2, PromptConfigured: true},
			},
		}
	}
	pricesA := map[string]store.ModelPrice{"gpt-a": threshold(100)}
	pricesB := map[string]store.ModelPrice{"gpt-a": threshold(200)}
	if err := db.SaveModelPrices(ctx, pricesA); err != nil {
		t.Fatalf("save prices A: %v", err)
	}
	event := usagePricingRollupWorkerEvent("usage-pricing-worker-clearing", 1_800_000_001_000, 150)
	event.AccountSnapshot = "team-a"
	event.AuthFileSnapshot = "team-a.json"
	event.AuthProviderSnapshot = "openai"
	event.AuthIndex = "auth-team-a"
	if _, err := db.InsertEvents(ctx, []usage.Event{event}); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	if _, err := db.CatchUpUsagePricing(ctx, 10, 10_000); err != nil {
		t.Fatalf("build pricing revision A: %v", err)
	}
	revisionA, err := db.UsagePricingState(ctx)
	if err != nil {
		t.Fatalf("read pricing revision A: %v", err)
	}
	if err := db.SaveModelPrices(ctx, pricesB); err != nil {
		t.Fatalf("save prices B: %v", err)
	}
	if _, err := db.CatchUpUsagePricing(ctx, 10, 20_000); err != nil {
		t.Fatalf("build pricing revision B: %v", err)
	}
	if err := db.SaveModelPrices(ctx, pricesA); err != nil {
		t.Fatalf("restore prices A: %v", err)
	}

	worker := NewUsagePricingRollupWorker(db)
	worker.batchLimit = 1
	worker.maxBatches = usageDerivedTaskCount
	worker.checkInterval = time.Hour
	worker.continuationDelay = time.Millisecond
	worker.Start(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for {
		state, err := db.UsagePricingState(ctx)
		if err != nil {
			t.Fatalf("pricing state: %v", err)
		}
		if state.Status == "ready" && state.StructureRevision == revisionA.StructureRevision {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("revision clearing did not continue: state=%#v want_revision=%q", state, revisionA.StructureRevision)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestUsagePricingRollupWorkerRecordsFailure(t *testing.T) {
	sqlDB, err := sqliterepo.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	db := store.New(sqlDB)
	ctx := context.Background()
	baseMS := int64(1_800_000_000_000)
	if _, err := db.InsertEvents(ctx, []usage.Event{
		usagePricingRollupWorkerEvent("usage-pricing-worker-failure", baseMS, 1),
	}); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	if _, err := sqlDB.ExecContext(ctx, `drop table usage_pricing_hourly_rollups_v1`); err != nil {
		t.Fatalf("drop pricing rollup fixture: %v", err)
	}

	worker := NewUsagePricingRollupWorker(db)
	worker.catchUp(ctx)
	state, err := db.UsagePricingState(ctx)
	if err != nil {
		t.Fatalf("pricing state: %v", err)
	}
	if state.Status != "failed" || state.LastError == "" {
		t.Fatalf("failure state = %#v", state)
	}
	if ctx.Err() != nil {
		t.Fatalf("worker failure unexpectedly canceled context: %v", ctx.Err())
	}
}

func TestUsagePricingRollupWorkerYieldsAndBacksOffOnSQLiteBusy(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "usage.sqlite")
	sqlDB, err := sqliterepo.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	sqlDB.SetMaxOpenConns(1)
	if _, err := sqlDB.Exec(`pragma busy_timeout = 25`); err != nil {
		t.Fatalf("set busy timeout: %v", err)
	}
	db := store.New(sqlDB)
	ctx := context.Background()

	if _, err := db.InsertEvents(ctx, []usage.Event{
		usagePricingRollupWorkerEvent("usage-pricing-worker-busy", 1_800_000_000_000, 10),
	}); err != nil {
		t.Fatalf("insert event: %v", err)
	}

	// Hold a real concurrent SQLite write lock from a second connection so
	// every derived rollup write encounters SQLITE_BUSY.
	blockerDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open blocker db: %v", err)
	}
	t.Cleanup(func() { _ = blockerDB.Close() })
	lockConn, err := blockerDB.Conn(ctx)
	if err != nil {
		t.Fatalf("blocker conn: %v", err)
	}
	t.Cleanup(func() { _ = lockConn.Close() })
	if _, err := lockConn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatalf("acquire external write lock: %v", err)
	}

	worker := NewUsagePricingRollupWorker(db)
	for attempt := 1; attempt <= maxConsecutiveBusyContinues; attempt++ {
		if !worker.catchUp(ctx) {
			t.Fatalf("busy attempt %d unexpectedly backed off early (streak=%d)", attempt, worker.busyStreak)
		}
	}
	if worker.catchUp(ctx) {
		t.Fatalf("sustained busy attempt %d should back off until next check interval", maxConsecutiveBusyContinues+1)
	}

	// Transient SQLITE_BUSY must not permanently mark the pricing rollup failed.
	stateDuringBusy, err := db.UsagePricingState(ctx)
	if err != nil {
		t.Fatalf("pricing state during busy: %v", err)
	}
	if stateDuringBusy.Status == "failed" {
		t.Fatalf("busy contention marked pricing state failed: %#v", stateDuringBusy)
	}

	if _, err := lockConn.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatalf("release external write lock: %v", err)
	}

	// Once contention clears, the worker resets its busy streak and catches up cleanly.
	for range 5 {
		if !worker.catchUp(ctx) {
			break
		}
	}
	if worker.busyStreak != 0 {
		t.Fatalf("busyStreak after recovery = %d, want 0", worker.busyStreak)
	}
	stateAfter, err := db.UsagePricingState(ctx)
	if err != nil {
		t.Fatalf("pricing state after recovery: %v", err)
	}
	if stateAfter.Status != "ready" || stateAfter.CoverageEventID != 1 {
		t.Fatalf("recovered pricing state = %#v, want ready coverage=1", stateAfter)
	}
}

func TestUsagePricingRollupWorkerBusyBackoffNotResetByIdlePricingPrecheck(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "usage.sqlite")
	sqlDB, err := sqliterepo.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	sqlDB.SetMaxOpenConns(1)
	if _, err := sqlDB.Exec(`pragma busy_timeout = 25`); err != nil {
		t.Fatalf("set busy timeout: %v", err)
	}
	db := store.New(sqlDB)
	ctx := context.Background()

	if _, err := db.InsertEvents(ctx, []usage.Event{
		usagePricingRollupWorkerEvent("usage-pricing-worker-idle-busy", 1_800_000_000_000, 10),
	}); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	// Catch up ONLY pricing so its read-only precheck returns idle
	// (Processed: 0, ContinueSoon: false, err: nil) while sibling monitoring tasks need writes.
	if _, err := db.CatchUpUsagePricing(ctx, 10, 10_000); err != nil {
		t.Fatalf("catch up pricing: %v", err)
	}

	blockerDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open blocker db: %v", err)
	}
	t.Cleanup(func() { _ = blockerDB.Close() })
	lockConn, err := blockerDB.Conn(ctx)
	if err != nil {
		t.Fatalf("blocker conn: %v", err)
	}
	t.Cleanup(func() { _ = lockConn.Close() })
	if _, err := lockConn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatalf("acquire external write lock: %v", err)
	}

	worker := NewUsagePricingRollupWorker(db)
	// Start at the last task so attempt 1 hits SQLITE_BUSY and attempt 2 runs
	// idle pricing precheck immediately before sibling monitoring projection hits SQLITE_BUSY.
	worker.nextTask = usageDerivedCodexLegacyIdentityTask
	for attempt := 1; attempt <= maxConsecutiveBusyContinues; attempt++ {
		if !worker.catchUp(ctx) {
			t.Fatalf("busy attempt %d unexpectedly backed off early (streak=%d)", attempt, worker.busyStreak)
		}
		if worker.busyStreak != attempt {
			t.Fatalf("busy attempt %d streak = %d, want %d (idle pricing precheck must not reset busyStreak)", attempt, worker.busyStreak, attempt)
		}
	}
	for extra := 1; extra <= 3; extra++ {
		wantStreak := maxConsecutiveBusyContinues + extra
		if worker.catchUp(ctx) {
			t.Fatalf("sustained busy attempt %d should stay backed off (streak=%d)", wantStreak, worker.busyStreak)
		}
		if worker.busyStreak != wantStreak {
			t.Fatalf("sustained busy attempt %d streak = %d, want %d", wantStreak, worker.busyStreak, wantStreak)
		}
	}

	if _, err := lockConn.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatalf("release external write lock: %v", err)
	}

	for range 5 {
		if !worker.catchUp(ctx) {
			break
		}
	}
	if worker.busyStreak != 0 {
		t.Fatalf("busyStreak after recovery = %d, want 0", worker.busyStreak)
	}
	for _, rollupName := range []string{"projection_v1", "metadata_v1", "stats_v1", "codex_legacy_identity_v1"} {
		state, err := db.UsageMonitoringState(ctx, rollupName)
		if err != nil {
			t.Fatalf("monitoring state %s: %v", rollupName, err)
		}
		if state.Status != "ready" || state.CoverageEventID != 1 {
			t.Fatalf("recovered monitoring state %s = %#v, want ready coverage=1", rollupName, state)
		}
	}
}

func TestUsagePricingRollupWorkerBusyBackoffNotResetByMigrationGatedTasks(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "usage.sqlite")
	sqlDB, err := sqliterepo.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	sqlDB.SetMaxOpenConns(1)
	if _, err := sqlDB.Exec(`pragma busy_timeout = 25`); err != nil {
		t.Fatalf("set busy timeout: %v", err)
	}
	db := store.New(sqlDB)
	ctx := context.Background()

	if _, err := db.InsertEvents(ctx, []usage.Event{
		usagePricingRollupWorkerEvent("usage-pricing-worker-migration-gated", 1_800_000_000_000, 10),
	}); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	// Leave cache-accounting migration incomplete so pricing, projection, and stats
	// return {Pending: true, Processed: 0}, nil without acquiring a write lock,
	// interleaved with metadata and Codex legacy tasks that hit SQLITE_BUSY.
	if _, err := sqlDB.ExecContext(ctx, `delete from usage_data_migrations where name = 'usage_cache_accounting_v2'`); err != nil {
		t.Fatalf("clear cache accounting migration row: %v", err)
	}

	blockerDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open blocker db: %v", err)
	}
	t.Cleanup(func() { _ = blockerDB.Close() })
	lockConn, err := blockerDB.Conn(ctx)
	if err != nil {
		t.Fatalf("blocker conn: %v", err)
	}
	t.Cleanup(func() { _ = lockConn.Close() })
	if _, err := lockConn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatalf("acquire external write lock: %v", err)
	}

	worker := NewUsagePricingRollupWorker(db)
	for attempt := 1; attempt <= maxConsecutiveBusyContinues; attempt++ {
		if !worker.catchUp(ctx) {
			t.Fatalf("migration-gated busy attempt %d unexpectedly backed off early (streak=%d)", attempt, worker.busyStreak)
		}
		if worker.busyStreak != attempt {
			t.Fatalf("migration-gated busy attempt %d streak = %d, want %d", attempt, worker.busyStreak, attempt)
		}
	}
	if worker.catchUp(ctx) {
		t.Fatalf("migration-gated busy attempt %d should back off until next check interval (streak=%d)", maxConsecutiveBusyContinues+1, worker.busyStreak)
	}
	if worker.busyStreak != maxConsecutiveBusyContinues+1 {
		t.Fatalf("migration-gated backed-off streak = %d, want %d", worker.busyStreak, maxConsecutiveBusyContinues+1)
	}

	if _, err := lockConn.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatalf("release external write lock: %v", err)
	}

	// Once contention clears, runnable tasks process work and reset busyStreak.
	for range 5 {
		if !worker.catchUp(ctx) {
			break
		}
	}
	if worker.busyStreak != 0 {
		t.Fatalf("busyStreak after recovery = %d, want 0", worker.busyStreak)
	}
	for _, rollupName := range []string{"metadata_v1", "codex_legacy_identity_v1"} {
		state, err := db.UsageMonitoringState(ctx, rollupName)
		if err != nil {
			t.Fatalf("monitoring state %s: %v", rollupName, err)
		}
		if state.Status != "ready" || state.CoverageEventID != 1 {
			t.Fatalf("recovered ungated state %s = %#v, want ready coverage=1", rollupName, state)
		}
	}

	// A full pass over all runnable tasks with zero write work and no busy error
	// still resets a stale busyStreak after the loop completes.
	worker.busyStreak = 2
	if worker.catchUp(ctx) {
		t.Fatal("idle full pass unexpectedly reported pending work")
	}
	if worker.busyStreak != 0 {
		t.Fatalf("busyStreak after full idle pass = %d, want 0", worker.busyStreak)
	}
}

func newUsagePricingRollupWorkerStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func usagePricingRollupWorkerEvent(hash string, timestampMS, inputTokens int64) usage.Event {
	sum := sha256.Sum256([]byte(hash))
	return usage.Event{
		EventHash:     hex.EncodeToString(sum[:]),
		TimestampMS:   timestampMS,
		Timestamp:     time.UnixMilli(timestampMS).UTC().Format(time.RFC3339Nano),
		Model:         "gpt-a",
		ResolvedModel: "gpt-a",
		Endpoint:      "POST /v1/chat/completions",
		Method:        "POST",
		Path:          "/v1/chat/completions",
		InputTokens:   inputTokens,
		OutputTokens:  5,
		TotalTokens:   inputTokens + 5,
		CreatedAtMS:   timestampMS,
	}
}
