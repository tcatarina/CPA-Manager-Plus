package usagepricing_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/model"
	modelpricerepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/modelprice"
	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usagepricing"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/store"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/testutil"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usage"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usageidentity"
)

func TestPricingRollupBandsStrictThresholdsAndMergesRawDelta(t *testing.T) {
	ctx := context.Background()
	cfg := testutil.NewConfig(t)
	st := testutil.NewStore(t, cfg)
	if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{
		"resolved-model": {
			Prompt: 1,
			ContextTiers: []store.ModelPriceContextTier{
				{ThresholdTokens: 100, Prompt: 2, PromptConfigured: true},
				{ThresholdTokens: 200, Prompt: 3, PromptConfigured: true},
			},
		},
	}); err != nil {
		t.Fatalf("save prices: %v", err)
	}
	events := []usage.Event{
		pricingEvent("base", 3_600_001, 100),
		pricingEvent("tier-one", 3_600_002, 101),
		pricingEvent("tier-two", 3_600_003, 201),
	}
	if _, err := st.UsageEvents.InsertBatch(ctx, events); err != nil {
		t.Fatalf("insert events: %v", err)
	}

	result, err := st.CatchUpUsagePricing(ctx, 2, 10_000)
	if err != nil {
		t.Fatalf("catch up pricing: %v", err)
	}
	if result.Processed != 2 || !result.Pending || !result.Rebuilt {
		t.Fatalf("catch-up result = %#v", result)
	}
	rows, state, available, err := st.UsagePricingHourlyRows(ctx, store.UsagePricingHourlyFilter{
		FromMS:        3_600_000,
		ToMS:          7_200_000,
		IncludeFailed: true,
	})
	if err != nil {
		t.Fatalf("load pricing rows: %v", err)
	}
	if !available || state.StructureRevision == "" || len(rows) != 3 {
		t.Fatalf("pricing rows available=%v state=%#v rows=%#v", available, state, rows)
	}
	byThreshold := map[int64]store.UsagePricingHourlyRow{}
	for _, row := range rows {
		byThreshold[row.ContextThresholdTokens] = row
	}
	if byThreshold[model.ModelPriceBaseContextThreshold].Calls != 1 ||
		byThreshold[100].Calls != 1 || byThreshold[200].Calls != 1 {
		t.Fatalf("threshold rows = %#v", byThreshold)
	}
	if byThreshold[100].PricingModel != "resolved-model" || byThreshold[100].InputTokens != 101 {
		t.Fatalf("tier-one row = %#v", byThreshold[100])
	}

	accountRows, _, available, err := st.UsagePricingAccountRows(ctx, []string{pricingAccountKey("team-a.json", "auth-team-a")})
	if err != nil {
		t.Fatalf("load account pricing rows: %v", err)
	}
	if !available || len(accountRows) != 3 {
		t.Fatalf("account pricing rows available=%v rows=%#v", available, accountRows)
	}
}

func TestPricingRollupRebuildsFromRetainedProjectionAfterRawDeletion(t *testing.T) {
	ctx := context.Background()
	cfg := testutil.NewConfig(t)
	st := testutil.NewStore(t, cfg)
	price := store.ModelPrice{
		Prompt: 1,
		ContextTiers: []store.ModelPriceContextTier{{
			ThresholdTokens: 100,
			Prompt:          2,
			PromptConfigured: true,
		}},
	}
	if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{"resolved-model": price}); err != nil {
		t.Fatalf("save initial prices: %v", err)
	}
	events := []usage.Event{
		pricingEvent("retained-live", 3_600_001, 150),
		pricingEvent("retained-deleted-highest", 3_600_002, 250),
	}
	if _, err := st.UsageEvents.InsertBatch(ctx, events); err != nil {
		t.Fatalf("insert retained rebuild events: %v", err)
	}
	projection, err := st.CatchUpUsageMonitoringProjection(ctx, 10, 9_000)
	if err != nil {
		t.Fatalf("build monitoring projection: %v", err)
	}
	if projection.CoverageEventID != 2 || projection.Pending {
		t.Fatalf("projection result = %#v", projection)
	}
	if _, err := st.CatchUpUsagePricing(ctx, 10, 10_000); err != nil {
		t.Fatalf("build initial pricing rollup: %v", err)
	}

	db, err := sqliterepo.Open(cfg.DBPath)
	if err != nil {
		t.Fatalf("open raw sqlite handle: %v", err)
	}
	defer db.Close()
	var deletedID, deletedTimestamp int64
	if err := db.QueryRowContext(ctx, `select id, timestamp_ms from usage_events where event_hash = ?`,
		events[1].EventHash).Scan(&deletedID, &deletedTimestamp); err != nil {
		t.Fatalf("resolve deleted event: %v", err)
	}
	if _, err := db.ExecContext(ctx, `pragma foreign_keys = off`); err != nil {
		t.Fatalf("disable foreign keys: %v", err)
	}
	if _, err := db.ExecContext(ctx, `insert into usage_archive_event_refs(
		event_hash, run_id, segment_sequence, raw_event_id, timestamp_ms, archived_at_ms, raw_deleted_at_ms
	) values(?, 'retained-pricing-run', 1, ?, ?, 11000, 12000)`,
		events[1].EventHash, deletedID, deletedTimestamp); err != nil {
		t.Fatalf("insert retained archive ref: %v", err)
	}
	if _, err := db.ExecContext(ctx, `delete from usage_events where id = ?`, deletedID); err != nil {
		t.Fatalf("delete highest raw event: %v", err)
	}

	price.ContextTiers[0].ThresholdTokens = 200
	if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{"resolved-model": price}); err != nil {
		t.Fatalf("save structural price change with retained history: %v", err)
	}
	result, err := st.CatchUpUsagePricing(ctx, 10, 13_000)
	if err != nil {
		t.Fatalf("rebuild pricing from retained history: %v", err)
	}
	if !result.Rebuilt || result.Pending || result.TargetEventID != deletedID || result.CoverageEventID != deletedID {
		t.Fatalf("retained rebuild result = %#v, deletedID=%d", result, deletedID)
	}

	rows, _, available, err := st.UsagePricingHourlyRows(ctx, store.UsagePricingHourlyFilter{
		FromMS:        3_600_000,
		ToMS:          7_200_000,
		IncludeFailed: true,
	})
	if err != nil || !available {
		t.Fatalf("load retained pricing rows: available=%v err=%v", available, err)
	}
	var calls int64
	byThreshold := map[int64]int64{}
	for _, row := range rows {
		calls += row.Calls
		byThreshold[row.ContextThresholdTokens] += row.Calls
	}
	if calls != 2 {
		t.Fatalf("retained rebuild calls=%d rows=%#v", calls, rows)
	}
	if byThreshold[model.ModelPriceBaseContextThreshold] != 1 || byThreshold[200] != 1 {
		t.Fatalf("retained rebuild threshold rows=%#v", byThreshold)
	}

	accountRows, _, accountAvailable, err := st.UsagePricingAccountRows(ctx, []string{
		pricingAccountKey("team-a.json", "auth-team-a"),
	})
	if err != nil || !accountAvailable {
		t.Fatalf("load retained account rows: available=%v err=%v", accountAvailable, err)
	}
	var accountCalls int64
	for _, row := range accountRows {
		accountCalls += row.Calls
	}
	if accountCalls != 2 {
		t.Fatalf("retained account calls=%d rows=%#v", accountCalls, accountRows)
	}
}

func TestPricingRollupDoesNotClassifyIncrementalBacklogAsRebuild(t *testing.T) {
	ctx := context.Background()
	cfg := testutil.NewConfig(t)
	st := testutil.NewStore(t, cfg)
	if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{"resolved-model": {Prompt: 1}}); err != nil {
		t.Fatalf("save prices: %v", err)
	}
	if _, err := st.UsageEvents.InsertBatch(ctx, []usage.Event{pricingEvent("pricing-prime", 3_600_001, 10)}); err != nil {
		t.Fatalf("insert prime event: %v", err)
	}
	if _, err := st.CatchUpUsagePricing(ctx, 10, 10_000); err != nil {
		t.Fatalf("prime pricing revision: %v", err)
	}
	if _, err := st.UsageEvents.InsertBatch(ctx, []usage.Event{
		pricingEvent("pricing-incremental-1", 3_600_002, 20),
		pricingEvent("pricing-incremental-2", 3_600_003, 30),
	}); err != nil {
		t.Fatalf("insert incremental backlog: %v", err)
	}
	first, err := st.CatchUpUsagePricing(ctx, 1, 20_000)
	if err != nil {
		t.Fatalf("first incremental batch: %v", err)
	}
	if first.Rebuilt || !first.Pending || first.CoverageEventID != 2 {
		t.Fatalf("first incremental batch = %#v", first)
	}
	second, err := st.CatchUpUsagePricing(ctx, 1, 21_000)
	if err != nil {
		t.Fatalf("second incremental batch: %v", err)
	}
	if second.Rebuilt || second.Pending || second.CoverageEventID != 3 {
		t.Fatalf("second incremental batch = %#v", second)
	}
}

func TestPricingRollupSQLiteBusyDoesNotPoisonState(t *testing.T) {
	ctx := context.Background()
	cfg := testutil.NewConfig(t)
	st := testutil.NewStore(t, cfg)

	before, err := st.UsagePricingState(ctx)
	if err != nil {
		t.Fatalf("read pricing state before sqlite busy: %v", err)
	}
	if err := st.RecordUsagePricingFailure(ctx, errors.New("database is locked (SQLITE_BUSY)"), 10_000); err != nil {
		t.Fatalf("record pricing sqlite busy: %v", err)
	}
	after, err := st.UsagePricingState(ctx)
	if err != nil {
		t.Fatalf("read pricing state after sqlite busy: %v", err)
	}
	if after.Status != before.Status || after.CoverageEventID != before.CoverageEventID ||
		after.TargetEventID != before.TargetEventID || after.LastError != before.LastError {
		t.Fatalf("pricing state changed after sqlite busy: before=%#v after=%#v", before, after)
	}
}

func TestPricingRollupPreservesRebuildingStatusAcrossFailure(t *testing.T) {
	ctx := context.Background()
	cfg := testutil.NewConfig(t)
	st := testutil.NewStore(t, cfg)
	if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{"resolved-model": {Prompt: 1}}); err != nil {
		t.Fatalf("save prices: %v", err)
	}
	if _, err := st.UsageEvents.InsertBatch(ctx, []usage.Event{
		pricingEvent("pricing-rebuild-resume-1", 3_600_001, 10),
		pricingEvent("pricing-rebuild-resume-2", 3_600_002, 20),
	}); err != nil {
		t.Fatalf("insert rebuild events: %v", err)
	}

	first, err := st.CatchUpUsagePricing(ctx, 1, 10_000)
	if err != nil {
		t.Fatalf("run partial pricing rebuild: %v", err)
	}
	if !first.Rebuilt || !first.Pending || first.CoverageEventID != 1 {
		t.Fatalf("partial pricing rebuild = %#v", first)
	}
	if err := st.RecordUsagePricingFailure(ctx, errors.New("interrupted pricing rebuild"), 11_000); err != nil {
		t.Fatalf("record pricing rebuild failure: %v", err)
	}
	state, err := st.UsagePricingState(ctx)
	if err != nil {
		t.Fatalf("read interrupted pricing state: %v", err)
	}
	if state.Status != "rebuilding" || state.LastError != "interrupted pricing rebuild" {
		t.Fatalf("interrupted pricing state = %#v", state)
	}
	hourlyRows, _, available, err := st.UsagePricingHourlyRows(ctx, store.UsagePricingHourlyFilter{
		FromMS:        3_600_000,
		ToMS:          7_200_000,
		IncludeFailed: true,
	})
	if err != nil || !available || len(hourlyRows) != 1 || hourlyRows[0].Calls != 2 {
		t.Fatalf("interrupted pricing hourly rows = available:%v err:%v rows:%#v", available, err, hourlyRows)
	}
	accountRows, _, available, err := st.UsagePricingAccountRows(ctx, []string{pricingAccountKey("team-a.json", "auth-team-a")})
	if err != nil || !available || len(accountRows) != 1 || accountRows[0].Calls != 2 {
		t.Fatalf("interrupted pricing account rows = available:%v err:%v rows:%#v", available, err, accountRows)
	}

	completed, err := st.CatchUpUsagePricing(ctx, 10, 12_000)
	if err != nil {
		t.Fatalf("resume pricing rebuild: %v", err)
	}
	if !completed.Rebuilt || completed.Pending || completed.CoverageEventID != 2 {
		t.Fatalf("resumed pricing rebuild = %#v", completed)
	}
}

func TestPricingAccountRollupSeparatesSharedAccountByAuthIndex(t *testing.T) {
	ctx := context.Background()
	cfg := testutil.NewConfig(t)
	st := testutil.NewStore(t, cfg)
	first := pricingEvent("shared-pricing-a", 3_600_001, 10)
	first.AccountSnapshot = "same@example.com"
	first.AuthFileSnapshot = "shared.json"
	first.AuthIndex = "auth-a"
	second := pricingEvent("shared-pricing-b", 3_600_002, 20)
	second.AccountSnapshot = "same@example.com"
	second.AuthFileSnapshot = "shared.json"
	second.AuthIndex = "auth-b"
	if _, err := st.UsageEvents.InsertBatch(ctx, []usage.Event{first, second}); err != nil {
		t.Fatalf("insert shared pricing events: %v", err)
	}
	if _, err := st.CatchUpUsagePricing(ctx, 10, 10_000); err != nil {
		t.Fatalf("catch up shared pricing events: %v", err)
	}

	firstKey := pricingAccountKey("shared.json", "auth-a")
	secondKey := pricingAccountKey("shared.json", "auth-b")
	rows, _, available, err := st.UsagePricingAccountRows(ctx, []string{secondKey, firstKey})
	if err != nil {
		t.Fatalf("load shared pricing rows: %v", err)
	}
	if !available || len(rows) != 2 {
		t.Fatalf("shared pricing rows available=%v rows=%#v", available, rows)
	}
	byKey := make(map[string]store.UsagePricingAccountRow, len(rows))
	for _, row := range rows {
		byKey[row.AccountKey] = row
	}
	if byKey[firstKey].Calls != 1 || byKey[firstKey].TotalTokens != 20 {
		t.Fatalf("first shared pricing row = %#v", byKey[firstKey])
	}
	if byKey[secondKey].Calls != 1 || byKey[secondKey].TotalTokens != 30 {
		t.Fatalf("second shared pricing row = %#v", byKey[secondKey])
	}
}

func TestPricingAccountRollupSeparatesCodexMembersSharingWorkspace(t *testing.T) {
	ctx := context.Background()
	cfg := testutil.NewConfig(t)
	st := testutil.NewStore(t, cfg)

	makeEvent := func(hash, member, file, authIndex string, inputTokens int64) usage.Event {
		event := pricingEvent(hash, 3_600_001+inputTokens, inputTokens)
		event.Provider = "codex"
		event.AccountSnapshot = member
		event.AuthFileSnapshot = file
		event.AuthIndex = authIndex
		event.AuthProviderSnapshot = "codex"
		event.AuthAccountIDSnapshot = "workspace-team"
		event.Source = file
		return event
	}
	if _, err := st.UsageEvents.InsertBatch(ctx, []usage.Event{
		makeEvent("codex-pricing-alice", "alice@example.com", "alice.json", "auth-alice", 100),
		makeEvent("codex-pricing-bob", "bob@example.com", "bob.json", "auth-bob", 200),
	}); err != nil {
		t.Fatalf("insert shared-workspace Codex pricing events: %v", err)
	}
	if _, err := st.CatchUpUsagePricing(ctx, 10, 10_000); err != nil {
		t.Fatalf("catch up shared-workspace Codex pricing events: %v", err)
	}

	accountKey := func(member string) string {
		key, valid := usageidentity.AccountKey(usageidentity.Fields{
			AuthFileSnapshot:      member + ".json",
			AuthIndex:             "auth-" + strings.Split(member, "@")[0],
			AuthProviderSnapshot:  "codex",
			AuthAccountIDSnapshot: "workspace-team",
			AccountSnapshot:       member,
		})
		if !valid {
			t.Fatalf("invalid Codex pricing identity for %s", member)
		}
		return key
	}
	aliceKey := accountKey("alice@example.com")
	bobKey := accountKey("bob@example.com")
	if aliceKey == bobKey {
		t.Fatalf("shared-workspace Codex members merged into %q", aliceKey)
	}

	rows, _, available, err := st.UsagePricingAccountRows(ctx, []string{aliceKey, bobKey})
	if err != nil {
		t.Fatalf("load shared-workspace Codex pricing rows: %v", err)
	}
	if !available || len(rows) != 2 {
		t.Fatalf("shared-workspace Codex pricing rows available=%v rows=%#v", available, rows)
	}
	byKey := make(map[string]store.UsagePricingAccountRow, len(rows))
	for _, row := range rows {
		byKey[row.AccountKey] = row
	}
	if row := byKey[aliceKey]; row.Calls != 1 || row.InputTokens != 100 || row.TotalTokens != 110 {
		t.Fatalf("Alice shared-workspace Codex pricing row = %#v", row)
	}
	if row := byKey[bobKey]; row.Calls != 1 || row.InputTokens != 200 || row.TotalTokens != 210 {
		t.Fatalf("Bob shared-workspace Codex pricing row = %#v", row)
	}
}

func TestPricingRollupRateUpdatesKeepRevisionAndThresholdUpdatesRebuild(t *testing.T) {
	ctx := context.Background()
	cfg := testutil.NewConfig(t)
	st := testutil.NewStore(t, cfg)
	price := store.ModelPrice{
		Prompt:       1,
		ContextTiers: []store.ModelPriceContextTier{{ThresholdTokens: 100, Prompt: 2, PromptConfigured: true}},
		ServiceTiers: []store.ModelPriceServiceTier{{
			Mode: "fast", ServiceTier: "priority", Prompt: 3, PromptConfigured: true,
		}},
	}
	if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{"resolved-model": price}); err != nil {
		t.Fatalf("save prices: %v", err)
	}
	if _, err := st.UsageEvents.InsertBatch(ctx, []usage.Event{pricingEvent("event", 3_600_001, 150)}); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	first, err := st.CatchUpUsagePricing(ctx, 10, 10_000)
	if err != nil {
		t.Fatalf("initial catch up: %v", err)
	}
	if !first.Rebuilt {
		t.Fatalf("initial catch up did not initialize revision: %#v", first)
	}
	initialState, err := st.UsagePricingState(ctx)
	if err != nil {
		t.Fatalf("initial state: %v", err)
	}

	price.ContextTiers[0].Prompt = 9
	price.ServiceTiers[0].Prompt = 11
	if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{"resolved-model": price}); err != nil {
		t.Fatalf("save rate update: %v", err)
	}
	rateResult, err := st.CatchUpUsagePricing(ctx, 10, 20_000)
	if err != nil {
		t.Fatalf("catch up rate update: %v", err)
	}
	if rateResult.Rebuilt {
		t.Fatalf("rate-only update rebuilt rollup: %#v", rateResult)
	}
	rateState, err := st.UsagePricingState(ctx)
	if err != nil {
		t.Fatalf("rate state: %v", err)
	}
	if rateState.StructureRevision != initialState.StructureRevision {
		t.Fatalf("rate revision = %q, want %q", rateState.StructureRevision, initialState.StructureRevision)
	}

	price.ContextTiers[0].ThresholdTokens = 200
	if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{"resolved-model": price}); err != nil {
		t.Fatalf("save threshold update: %v", err)
	}
	thresholdResult, err := st.CatchUpUsagePricing(ctx, 10, 30_000)
	if err != nil {
		t.Fatalf("catch up threshold update: %v", err)
	}
	if !thresholdResult.Rebuilt || thresholdResult.Processed != 1 {
		t.Fatalf("threshold update result = %#v", thresholdResult)
	}
	rows, _, available, err := st.UsagePricingHourlyRows(ctx, store.UsagePricingHourlyFilter{
		FromMS:        3_600_000,
		ToMS:          7_200_000,
		IncludeFailed: true,
	})
	if err != nil || !available || len(rows) != 1 {
		t.Fatalf("rebuilt rows available=%v err=%v rows=%#v", available, err, rows)
	}
	if rows[0].ContextThresholdTokens != model.ModelPriceBaseContextThreshold {
		t.Fatalf("rebuilt threshold = %d", rows[0].ContextThresholdTokens)
	}
}

// TestPricingRollupRevisionRollbackDoesNotDoubleCount covers a deterministic
// A-to-B-to-A rollback. Target-revision rows are cleared in bounded batches,
// readers use raw events while clearing, and the restored revision is rebuilt
// exactly once.
func TestPricingRollupRevisionRollbackDoesNotDoubleCount(t *testing.T) {
	ctx := context.Background()
	cfg := testutil.NewConfig(t)
	st := testutil.NewStore(t, cfg)
	threshold := func(value int64) store.ModelPrice {
		return store.ModelPrice{
			Prompt:       1,
			ContextTiers: []store.ModelPriceContextTier{{ThresholdTokens: value, Prompt: 2, PromptConfigured: true}},
		}
	}
	accountKey := pricingAccountKey("team-a.json", "auth-team-a")
	hourlyFilter := store.UsagePricingHourlyFilter{FromMS: 3_600_000, ToMS: 7_200_000, IncludeFailed: true}
	assertSingleCall := func() {
		t.Helper()
		hourlyRows, _, available, err := st.UsagePricingHourlyRows(ctx, hourlyFilter)
		if err != nil || !available || len(hourlyRows) != 1 || hourlyRows[0].Calls != 1 {
			t.Fatalf("pricing hourly rows after rollback = available:%v err:%v %#v", available, err, hourlyRows)
		}
		accountRows, _, accountAvailable, err := st.UsagePricingAccountRows(ctx, []string{accountKey})
		if err != nil || !accountAvailable || len(accountRows) != 1 || accountRows[0].Calls != 1 {
			t.Fatalf("pricing account rows after rollback = available:%v err:%v %#v", accountAvailable, err, accountRows)
		}
	}

	// Build revision A (threshold 100).
	if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{"resolved-model": threshold(100)}); err != nil {
		t.Fatalf("save prices A: %v", err)
	}
	if _, err := st.UsageEvents.InsertBatch(ctx, []usage.Event{pricingEvent("rollback", 3_600_001, 150)}); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	if _, err := st.CatchUpUsagePricing(ctx, 10, 10_000); err != nil {
		t.Fatalf("initial catch up: %v", err)
	}
	assertSingleCall()
	// Switch to revision B.
	if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{"resolved-model": threshold(200)}); err != nil {
		t.Fatalf("save prices B: %v", err)
	}
	if _, err := st.CatchUpUsagePricing(ctx, 10, 20_000); err != nil {
		t.Fatalf("catch up threshold update: %v", err)
	}
	assertSingleCall()
	// Restore revision A. A limit of one clears only the hourly row in the first
	// transaction, leaving the account row for the resumed transaction.
	if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{"resolved-model": threshold(100)}); err != nil {
		t.Fatalf("rollback to prices A: %v", err)
	}
	result, err := st.CatchUpUsagePricing(ctx, 1, 30_000)
	if err != nil {
		t.Fatalf("start bounded rollback clearing: %v", err)
	}
	if !result.Pending || !result.Rebuilt || result.Processed != 0 || !result.ContinueSoon {
		t.Fatalf("first bounded rollback result = %#v", result)
	}
	state, err := st.UsagePricingState(ctx)
	if err != nil {
		t.Fatalf("read clearing state: %v", err)
	}
	if state.Status != "clearing" || state.CoverageEventID != 0 {
		t.Fatalf("bounded clearing state = %#v", state)
	}
	assertSingleCall()
	if err := st.RecordUsagePricingFailure(ctx, errors.New("interrupted clearing"), 31_000); err != nil {
		t.Fatalf("record clearing interruption: %v", err)
	}
	state, err = st.UsagePricingState(ctx)
	if err != nil {
		t.Fatalf("read interrupted clearing state: %v", err)
	}
	if state.Status != "clearing" || state.LastError != "interrupted clearing" {
		t.Fatalf("interrupted clearing state = %#v", state)
	}
	result, err = st.CatchUpUsagePricing(ctx, 1, 32_000)
	if err != nil {
		t.Fatalf("resume bounded rollback clearing: %v", err)
	}
	if result.Pending || result.Processed != 1 || result.ContinueSoon {
		t.Fatalf("resumed bounded rollback result = %#v", result)
	}
	assertSingleCall()
}

func TestPricingRollupUsesResolvedThenAnalyticsThenRawModelPrices(t *testing.T) {
	ctx := context.Background()
	cfg := testutil.NewConfig(t)
	st := testutil.NewStore(t, cfg)
	if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{
		"resolved-model":               {Prompt: 1},
		"deepseek-v4-flash":            {Prompt: 2},
		"deepseek-v4-flash(max)":       {Prompt: 3},
		"deepseek-v4-flash(region-us)": {Prompt: 4},
	}); err != nil {
		t.Fatalf("save prices: %v", err)
	}
	events := []usage.Event{
		pricingIdentityEvent("resolved-priority", 3_600_001, "deepseek-v4-flash(max)", "resolved-model"),
		pricingIdentityEvent("analytics-priority", 3_600_002, "deepseek-v4-flash(max)", ""),
		pricingIdentityEvent("raw-fallback", 3_600_003, "deepseek-v4-flash(region-us)", ""),
	}
	if _, err := st.UsageEvents.InsertBatch(ctx, events); err != nil {
		t.Fatalf("insert events: %v", err)
	}
	if _, err := st.CatchUpUsagePricing(ctx, 10, 10_000); err != nil {
		t.Fatalf("catch up pricing: %v", err)
	}
	rows, _, available, err := st.UsagePricingHourlyRows(ctx, store.UsagePricingHourlyFilter{
		FromMS:        3_600_000,
		ToMS:          7_200_000,
		IncludeFailed: true,
	})
	if err != nil || !available {
		t.Fatalf("load pricing rows: available=%v err=%v", available, err)
	}
	byPricingModel := make(map[string]store.UsagePricingHourlyRow, len(rows))
	for _, row := range rows {
		byPricingModel[row.PricingModel] = row
	}
	if row := byPricingModel["resolved-model"]; row.Model != "deepseek-v4-flash" || row.BillingModel != "resolved-model" || row.Calls != 1 {
		t.Fatalf("resolved-priority row = %#v", row)
	}
	if row := byPricingModel["deepseek-v4-flash"]; row.Model != "deepseek-v4-flash" || row.BillingModel != "deepseek-v4-flash" || row.Calls != 1 {
		t.Fatalf("analytics-priority row = %#v", row)
	}
	if row := byPricingModel["deepseek-v4-flash(region-us)"]; row.Model != "deepseek-v4-flash(region-us)" || row.Calls != 1 {
		t.Fatalf("raw-fallback row = %#v", row)
	}
	filtered, _, available, err := st.UsagePricingHourlyRows(ctx, store.UsagePricingHourlyFilter{
		FromMS:        3_600_000,
		ToMS:          7_200_000,
		Models:        []string{"deepseek-v4-flash"},
		IncludeFailed: true,
	})
	if err != nil || !available || len(filtered) != 2 {
		t.Fatalf("canonical filtered rows available=%v err=%v rows=%#v", available, err, filtered)
	}
	suffixFiltered, _, available, err := st.UsagePricingHourlyRows(ctx, store.UsagePricingHourlyFilter{
		FromMS:        3_600_000,
		ToMS:          7_200_000,
		Models:        []string{"deepseek-v4-flash(max)"},
		IncludeFailed: true,
	})
	if err != nil || !available || len(suffixFiltered) != 2 {
		t.Fatalf("suffix filtered rows available=%v err=%v rows=%#v", available, err, suffixFiltered)
	}
}

func TestPricingAccountRollupSeparatesAnalyticsModelsSharingBillingModel(t *testing.T) {
	ctx := context.Background()
	cfg := testutil.NewConfig(t)
	st := testutil.NewStore(t, cfg)
	if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{
		"resolved-x": {Prompt: 1},
	}); err != nil {
		t.Fatalf("save prices: %v", err)
	}
	first := pricingIdentityEvent("pricing-shared-billing-a", 3_600_001, "model-a", "resolved-x")
	second := pricingIdentityEvent("pricing-shared-billing-b", 3_600_002, "model-b", "resolved-x")
	second.InputTokens = 20
	second.TotalTokens = 30
	if _, err := st.UsageEvents.InsertBatch(ctx, []usage.Event{first, second}); err != nil {
		t.Fatalf("insert events: %v", err)
	}
	if _, err := st.CatchUpUsagePricing(ctx, 10, 10_000); err != nil {
		t.Fatalf("catch up pricing: %v", err)
	}
	rows, _, available, err := st.UsagePricingAccountRows(ctx, []string{pricingAccountKey("team-a.json", "auth-team-a")})
	if err != nil || !available {
		t.Fatalf("load account rows: available=%v err=%v", available, err)
	}
	if len(rows) != 2 {
		t.Fatalf("account rows = %#v, want one row per analytics model", rows)
	}
	byModel := make(map[string]store.UsagePricingAccountRow, len(rows))
	for _, row := range rows {
		byModel[row.Model] = row
	}
	if row := byModel["model-a"]; row.BillingModel != "resolved-x" || row.PricingModel != "resolved-x" || row.Calls != 1 || row.TotalTokens != 20 {
		t.Fatalf("model-a row = %#v", row)
	}
	if row := byModel["model-b"]; row.BillingModel != "resolved-x" || row.PricingModel != "resolved-x" || row.Calls != 1 || row.TotalTokens != 30 {
		t.Fatalf("model-b row = %#v", row)
	}
}

func TestPricingRollupRebuildRejectsProjectionTimestampMismatch(t *testing.T) {
	ctx := context.Background()
	cfg := testutil.NewConfig(t)
	st := testutil.NewStore(t, cfg)
	hourMS := int64(3_600_000)

	event := pricingEvent("deleted-timestamp-mismatch", hourMS+1_000, 150)
	if _, err := st.UsageEvents.InsertBatch(ctx, []usage.Event{event}); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	if _, err := st.CatchUpUsageMonitoringProjection(ctx, 10, 10_000); err != nil {
		t.Fatalf("catch up projection: %v", err)
	}
	if _, err := st.CatchUpUsagePricing(ctx, 10, 10_000); err != nil {
		t.Fatalf("initial pricing catch up: %v", err)
	}

	rawDB, err := sqliterepo.Open(cfg.DBPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	if _, err := rawDB.ExecContext(ctx, `pragma foreign_keys = off`); err != nil {
		t.Fatalf("disable foreign keys: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `insert into usage_archive_event_refs (
		event_hash, run_id, segment_sequence, raw_event_id, timestamp_ms, archived_at_ms, raw_deleted_at_ms
	) values (?, 'run-1', 1, 1, ?, 12000, 13000)`, event.EventHash, event.TimestampMS); err != nil {
		t.Fatalf("insert archive ref: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `delete from usage_events where id = 1`); err != nil {
		t.Fatalf("delete raw event: %v", err)
	}
	// Mutate the retained projection timestamp so it no longer matches the archived ref.
	if _, err := rawDB.ExecContext(ctx, `update usage_monitoring_event_projection_v1 set timestamp_ms = ? where event_id = 1`, event.TimestampMS+5_000); err != nil {
		t.Fatalf("mutate projection timestamp: %v", err)
	}

	// Structural price change must be rejected because VerifyRetainedPricingRebuildSourceTx checks timestamp parity.
	err = st.SaveModelPrices(ctx, map[string]store.ModelPrice{
		"resolved-model": {
			Prompt: 2,
			ContextTiers: []store.ModelPriceContextTier{
				{ThresholdTokens: 100, Prompt: 4, PromptConfigured: true},
			},
		},
	})
	if !errors.Is(err, modelpricerepo.ErrStructureChangeAfterRawDeletion) ||
		!strings.Contains(err.Error(), usagepricing.ErrRetainedPricingHistoryIncomplete.Error()) {
		t.Fatalf("SaveModelPrices on timestamp mismatch = %v, want ErrStructureChangeAfterRawDeletion wrapping retained pricing incomplete", err)
	}
	// Force a stale revision directly to verify CatchUp also rejects timestamp mismatch.
	if _, err := rawDB.ExecContext(ctx, `update usage_pricing_rollup_state set structure_revision = 'stale-rev' where rollup_name = 'pricing_v1'`); err != nil {
		t.Fatalf("force stale revision: %v", err)
	}
	if _, err := st.CatchUpUsagePricing(ctx, 10, 20_000); !errors.Is(err, usagepricing.ErrRetainedPricingHistoryIncomplete) {
		t.Fatalf("CatchUpUsagePricing on timestamp mismatch = %v, want ErrRetainedPricingHistoryIncomplete", err)
	}
}

func TestPricingRollupMultiBatchRebuildChecksWindowAndFinalCompleteness(t *testing.T) {
	ctx := context.Background()
	cfg := testutil.NewConfig(t)
	st := testutil.NewStore(t, cfg)
	hourMS := int64(3_600_000)

	// Insert 6 events: 1..4 will be archived+deleted across 2 archive runs, 5..6 remain live.
	events := make([]usage.Event, 0, 6)
	for i := 1; i <= 6; i++ {
		events = append(events, pricingEvent(fmt.Sprintf("mb-event-%d", i), hourMS+int64(i)*1_000, 150))
	}
	if _, err := st.UsageEvents.InsertBatch(ctx, events); err != nil {
		t.Fatalf("insert events: %v", err)
	}
	if _, err := st.CatchUpUsageMonitoringProjection(ctx, 10, 10_000); err != nil {
		t.Fatalf("catch up projection: %v", err)
	}
	if _, err := st.CatchUpUsagePricing(ctx, 10, 10_000); err != nil {
		t.Fatalf("initial pricing catch up: %v", err)
	}

	rawDB, err := sqliterepo.Open(cfg.DBPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	if _, err := rawDB.ExecContext(ctx, `pragma foreign_keys = off`); err != nil {
		t.Fatalf("disable foreign keys: %v", err)
	}
	for i := 1; i <= 4; i++ {
		runID := "run-1"
		if i > 2 {
			runID = "run-2"
		}
		if _, err := rawDB.ExecContext(ctx, `insert into usage_archive_event_refs (
			event_hash, run_id, segment_sequence, raw_event_id, timestamp_ms, archived_at_ms, raw_deleted_at_ms
		) values (?, ?, 1, ?, ?, 12000, 13000)`, events[i-1].EventHash, runID, i, events[i-1].TimestampMS); err != nil {
			t.Fatalf("insert archive ref %d: %v", i, err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `delete from usage_events where id <= 4`); err != nil {
		t.Fatalf("delete archived raw events: %v", err)
	}

	// Trigger a structural pricing rebuild.
	if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{
		"resolved-model": {
			Prompt: 1,
			ContextTiers: []store.ModelPriceContextTier{
				{ThresholdTokens: 100, Prompt: 2, PromptConfigured: true},
			},
		},
	}); err != nil {
		t.Fatalf("save model prices: %v", err)
	}

	// Batch 1 (limit=2): processes deleted archived IDs [1, 2], remains rebuilding.
	b1, err := st.CatchUpUsagePricing(ctx, 2, 20_000)
	if err != nil {
		t.Fatalf("batch 1 catch up: %v", err)
	}
	if b1.Processed != 2 || b1.CoverageEventID != 2 || !b1.Pending || !b1.Rebuilt {
		t.Fatalf("batch 1 result = %#v, want processed=2 coverage=2 pending rebuilt", b1)
	}

	// Corrupt projection row 3 (inside batch 2 window) with a timestamp mismatch:
	// per-batch window check must reject batch 2 without advancing coverage.
	if _, err := rawDB.ExecContext(ctx, `update usage_monitoring_event_projection_v1 set timestamp_ms = ? where event_id = 3`, events[2].TimestampMS+999); err != nil {
		t.Fatalf("corrupt row 3 timestamp: %v", err)
	}
	if _, err := st.CatchUpUsagePricing(ctx, 2, 21_000); !errors.Is(err, usagepricing.ErrRetainedPricingHistoryIncomplete) {
		t.Fatalf("batch 2 with corrupted window row = %v, want ErrRetainedPricingHistoryIncomplete", err)
	}
	stateAfterFailedB2, err := st.UsagePricingState(ctx)
	if err != nil {
		t.Fatalf("state after failed batch 2: %v", err)
	}
	if stateAfterFailedB2.CoverageEventID != 2 || stateAfterFailedB2.Status != "rebuilding" {
		t.Fatalf("state after failed batch 2 = %#v, want coverage=2 rebuilding", stateAfterFailedB2)
	}

	// Restore row 3 so batch 2 ([3, 4]) succeeds cleanly.
	if _, err := rawDB.ExecContext(ctx, `update usage_monitoring_event_projection_v1 set timestamp_ms = ? where event_id = 3`, events[2].TimestampMS); err != nil {
		t.Fatalf("restore row 3 timestamp: %v", err)
	}
	b2, err := st.CatchUpUsagePricing(ctx, 2, 22_000)
	if err != nil {
		t.Fatalf("batch 2 catch up: %v", err)
	}
	if b2.Processed != 2 || b2.CoverageEventID != 4 || !b2.Pending {
		t.Fatalf("batch 2 result = %#v, want processed=2 coverage=4 pending", b2)
	}

	// Before final live batch ([5, 6]), corrupt earlier already-processed row 1:
	// final completion gate must run full verification and refuse to mark ready.
	if _, err := rawDB.ExecContext(ctx, `update usage_monitoring_event_projection_v1 set timestamp_ms = ? where event_id = 1`, events[0].TimestampMS+999); err != nil {
		t.Fatalf("corrupt earlier row 1: %v", err)
	}
	if _, err := st.CatchUpUsagePricing(ctx, 2, 23_000); !errors.Is(err, usagepricing.ErrRetainedPricingHistoryIncomplete) {
		t.Fatalf("final batch with mutated earlier row = %v, want ErrRetainedPricingHistoryIncomplete", err)
	}
	stateAfterBlockedFinal, err := st.UsagePricingState(ctx)
	if err != nil {
		t.Fatalf("state after blocked final batch: %v", err)
	}
	if stateAfterBlockedFinal.Status != "rebuilding" || stateAfterBlockedFinal.CoverageEventID != 4 {
		t.Fatalf("state after blocked final batch = %#v, want rebuilding coverage=4", stateAfterBlockedFinal)
	}

	// Restore row 1 and finish final batch ([5, 6]).
	if _, err := rawDB.ExecContext(ctx, `update usage_monitoring_event_projection_v1 set timestamp_ms = ? where event_id = 1`, events[0].TimestampMS); err != nil {
		t.Fatalf("restore row 1: %v", err)
	}
	b3, err := st.CatchUpUsagePricing(ctx, 2, 24_000)
	if err != nil {
		t.Fatalf("final batch catch up: %v", err)
	}
	if b3.Processed != 2 || b3.CoverageEventID != 6 || b3.Pending {
		t.Fatalf("final batch result = %#v, want processed=2 coverage=6 !pending", b3)
	}
	rows, state, available, err := st.UsagePricingHourlyRows(ctx, store.UsagePricingHourlyFilter{
		FromMS: hourMS,
		ToMS:   hourMS * 2,
	})
	if err != nil || !available || state.Status != "ready" {
		t.Fatalf("load rebuilt hourly rows: available=%v state=%#v err=%v", available, state, err)
	}
	if len(rows) != 1 || rows[0].Calls != 6 || rows[0].ContextThresholdTokens != 100 {
		t.Fatalf("rebuilt hourly rows = %#v, want 1 row with 6 calls at threshold 100", rows)
	}
}

func TestLoadRowsReturnsUnavailableOnStaleOrRebuildingStateAfterRawDeletion(t *testing.T) {
	ctx := context.Background()
	cfg := testutil.NewConfig(t)
	st := testutil.NewStore(t, cfg)
	hourMS := int64(3_600_000)

	first := pricingEvent("deleted-read-1", hourMS+1_000, 150)
	second := pricingEvent("deleted-read-2", hourMS+2_000, 150)
	if _, err := st.UsageEvents.InsertBatch(ctx, []usage.Event{first, second}); err != nil {
		t.Fatalf("insert events: %v", err)
	}
	if _, err := st.CatchUpUsageHourlyAggregate(ctx, 10, 10_000); err != nil {
		t.Fatalf("catch up hourly aggregate: %v", err)
	}
	if _, err := st.CatchUpAccountHistoryRollups(ctx, 10, 10_000); err != nil {
		t.Fatalf("catch up account history: %v", err)
	}
	if _, err := st.CatchUpUsageMonitoringProjection(ctx, 10, 10_000); err != nil {
		t.Fatalf("catch up projection: %v", err)
	}
	if _, err := st.CatchUpUsagePricing(ctx, 10, 10_000); err != nil {
		t.Fatalf("initial pricing catch up: %v", err)
	}

	rawDB, err := sqliterepo.Open(cfg.DBPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	if _, err := rawDB.ExecContext(ctx, `pragma foreign_keys = off`); err != nil {
		t.Fatalf("disable foreign keys: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `insert into usage_archive_event_refs (
		event_hash, run_id, segment_sequence, raw_event_id, timestamp_ms, archived_at_ms, raw_deleted_at_ms
	) values (?, 'run-1', 1, 1, ?, 12000, 13000), (?, 'run-1', 1, 2, ?, 12000, 13000)`,
		first.EventHash, first.TimestampMS, second.EventHash, second.TimestampMS); err != nil {
		t.Fatalf("insert archive refs: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `delete from usage_events`); err != nil {
		t.Fatalf("delete raw events: %v", err)
	}

	// Trigger a revision mismatch (structural price change before CatchUp runs).
	if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{
		"resolved-model": {
			Prompt: 1,
			ContextTiers: []store.ModelPriceContextTier{
				{ThresholdTokens: 100, Prompt: 2, PromptConfigured: true},
			},
		},
	}); err != nil {
		t.Fatalf("save model prices: %v", err)
	}

	accountKey := pricingAccountKey("team-a.json", "auth-team-a")
	filter := store.UsagePricingHourlyFilter{FromMS: hourMS, ToMS: hourMS * 2}

	// Direct LoadHourlyRows/LoadAccountRows must report unavailable rather than
	// returning empty/underreported rows from depleted usage_events.
	if rows, _, available, err := st.UsagePricingHourlyRows(ctx, filter); err != nil || available || len(rows) != 0 {
		t.Fatalf("stale hourly rows after raw deletion = (rows=%#v, available=%v, err=%v), want unavailable", rows, available, err)
	}
	if rows, _, available, err := st.UsagePricingAccountRows(ctx, []string{accountKey}); err != nil || available || len(rows) != 0 {
		t.Fatalf("stale account rows after raw deletion = (rows=%#v, available=%v, err=%v), want unavailable", rows, available, err)
	}

	// Store snapshot readers must recover full counts via Load*RowsFromEventsTx.
	hourlySnap, err := st.LoadUsageHourlyPricingSnapshot(ctx, store.UsageHourlyAggregateFilter{FromMS: hourMS, ToMS: hourMS * 2}, filter)
	if err != nil || !hourlySnap.PricingAvailable || len(hourlySnap.PricingRows) != 1 || hourlySnap.PricingRows[0].Calls != 2 {
		t.Fatalf("recovered hourly snapshot = %#v, err=%v, want 2 calls", hourlySnap, err)
	}
	acctSnap, err := st.LoadUsagePricingAccountSnapshot(ctx, []string{accountKey})
	if err != nil || !acctSnap.Available || len(acctSnap.Rows) != 1 || acctSnap.Rows[0].Calls != 2 {
		t.Fatalf("recovered account snapshot = %#v, err=%v, want 2 calls", acctSnap, err)
	}

	// Partially rebuild (1 of 2 deleted events): direct loaders must still report unavailable
	// while snapshot readers recover both calls.
	if _, err := st.CatchUpUsagePricing(ctx, 1, 20_000); err != nil {
		t.Fatalf("partial rebuild batch: %v", err)
	}
	if rows, _, available, err := st.UsagePricingHourlyRows(ctx, filter); err != nil || available || len(rows) != 0 {
		t.Fatalf("rebuilding hourly rows after raw deletion = (rows=%#v, available=%v, err=%v), want unavailable", rows, available, err)
	}
	if rows, _, available, err := st.UsagePricingAccountRows(ctx, []string{accountKey}); err != nil || available || len(rows) != 0 {
		t.Fatalf("rebuilding account rows after raw deletion = (rows=%#v, available=%v, err=%v), want unavailable", rows, available, err)
	}
	hourlySnapPartial, err := st.LoadUsageHourlyPricingSnapshot(ctx, store.UsageHourlyAggregateFilter{FromMS: hourMS, ToMS: hourMS * 2}, filter)
	if err != nil || !hourlySnapPartial.PricingAvailable || len(hourlySnapPartial.PricingRows) != 1 || hourlySnapPartial.PricingRows[0].Calls != 2 {
		t.Fatalf("recovered hourly snapshot mid-rebuild = %#v, err=%v, want 2 calls", hourlySnapPartial, err)
	}
}

func TestPricingRollupIdleCatchUpDoesNotAcquireWriteLock(t *testing.T) {
	ctx := context.Background()
	cfg := testutil.NewConfig(t)
	sqlDB, err := sqliterepo.Open(cfg.DBPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	sqlDB.SetMaxOpenConns(1)
	if _, err := sqlDB.Exec(`pragma busy_timeout = 25`); err != nil {
		t.Fatalf("set busy timeout: %v", err)
	}
	st := store.New(sqlDB)

	if _, err := st.UsageEvents.InsertBatch(ctx, []usage.Event{
		pricingEvent("idle-lock-free", 3_600_000+1_000, 100),
	}); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	if _, err := st.CatchUpUsagePricing(ctx, 10, 10_000); err != nil {
		t.Fatalf("initial catch up: %v", err)
	}

	// Acquire an external write lock on the SQLite database.
	blockerDB, err := sql.Open("sqlite", cfg.DBPath)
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
		t.Fatalf("begin external write lock: %v", err)
	}
	defer func() { _, _ = lockConn.ExecContext(ctx, `ROLLBACK`) }()

	// Idle CatchUp must complete cleanly via its read-only precheck without hitting SQLITE_BUSY.
	res, err := st.CatchUpUsagePricing(ctx, 10, 20_000)
	if err != nil {
		t.Fatalf("idle CatchUpUsagePricing unexpectedly hit lock contention: %v", err)
	}
	if res.Processed != 0 || res.Pending || res.CoverageEventID != 1 {
		t.Fatalf("idle CatchUpUsagePricing result = %#v, want processed=0 !pending coverage=1", res)
	}
}

func TestPricingRollupZeroTargetMultiBatchRebuildStaysRebuildingAndGuardsReads(t *testing.T) {
	for _, startStatus := range []string{"pending", "rebuilding", "failed"} {
		t.Run("start_"+startStatus, func(t *testing.T) {
			ctx := context.Background()
			cfg := testutil.NewConfig(t)
			st := testutil.NewStore(t, cfg)
			hourMS := int64(3_600_000)

			if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{
				"resolved-model": {
					Prompt: 1,
					ContextTiers: []store.ModelPriceContextTier{
						{ThresholdTokens: 100, Prompt: 2, PromptConfigured: true},
					},
				},
			}); err != nil {
				t.Fatalf("save prices: %v", err)
			}

			// Insert 25 events: IDs 1..18 will be archived and deleted across two runs
			// (spanning beyond the batch limit of 10), while IDs 19..25 remain live.
			const totalEvents = 25
			const archivedCount = 18
			events := make([]usage.Event, 0, totalEvents)
			for i := 1; i <= totalEvents; i++ {
				events = append(events, pricingEvent(fmt.Sprintf("zero-target-%s-%d", startStatus, i), hourMS+int64(i)*1_000, 150))
			}
			if _, err := st.UsageEvents.InsertBatch(ctx, events); err != nil {
				t.Fatalf("insert events: %v", err)
			}
			if _, err := st.CatchUpUsageMonitoringProjection(ctx, 100, 10_000); err != nil {
				t.Fatalf("catch up projection: %v", err)
			}
			if _, err := st.CatchUpUsagePricing(ctx, 100, 10_000); err != nil {
				t.Fatalf("initial pricing catch up: %v", err)
			}

			rawDB, err := sqliterepo.Open(cfg.DBPath)
			if err != nil {
				t.Fatalf("open sqlite: %v", err)
			}
			t.Cleanup(func() { _ = rawDB.Close() })
			if _, err := rawDB.ExecContext(ctx, `pragma foreign_keys = off`); err != nil {
				t.Fatalf("disable foreign keys: %v", err)
			}
			for i := 1; i <= archivedCount; i++ {
				runID := "run-1"
				if i > 9 {
					runID = "run-2"
				}
				if _, err := rawDB.ExecContext(ctx, `insert into usage_archive_event_refs (
					event_hash, run_id, segment_sequence, raw_event_id, timestamp_ms, archived_at_ms, raw_deleted_at_ms
				) values (?, ?, 1, ?, ?, 12000, 13000)`, events[i-1].EventHash, runID, i, events[i-1].TimestampMS); err != nil {
					t.Fatalf("insert archive ref %d: %v", i, err)
				}
			}
			if _, err := rawDB.ExecContext(ctx, `delete from usage_events where id <= ?`, archivedCount); err != nil {
				t.Fatalf("delete archived raw events: %v", err)
			}

			accountKey := pricingAccountKey("team-a.json", "auth-team-a")
			filter := store.UsagePricingHourlyFilter{FromMS: hourMS, ToMS: hourMS * 2}

			// Clear rollups and reset state to failed with coverage=0 first to confirm
			// Load*RowsTx guards failed-at-zero state when deleted raw history exists.
			if _, err := rawDB.ExecContext(ctx, `delete from usage_pricing_hourly_rollups_v1`); err != nil {
				t.Fatalf("clear hourly rollups: %v", err)
			}
			if _, err := rawDB.ExecContext(ctx, `delete from usage_pricing_account_rollups_v1`); err != nil {
				t.Fatalf("clear account rollups: %v", err)
			}
			if _, err := rawDB.ExecContext(ctx, `update usage_pricing_rollup_state set
				status = 'failed', backfill_last_event_id = 0, coverage_event_id = 0, target_event_id = 0, processed_events = 0
				where rollup_name = 'pricing_v1'`); err != nil {
				t.Fatalf("set failed zero-coverage state: %v", err)
			}
			if rows, _, available, err := st.UsagePricingHourlyRows(ctx, filter); err != nil || available || len(rows) != 0 {
				t.Fatalf("failed zero-coverage hourly rows = (rows=%#v, available=%v, err=%v), want unavailable", rows, available, err)
			}
			if rows, _, available, err := st.UsagePricingAccountRows(ctx, []string{accountKey}); err != nil || available || len(rows) != 0 {
				t.Fatalf("failed zero-coverage account rows = (rows=%#v, available=%v, err=%v), want unavailable", rows, available, err)
			}

			// Enter pending/rebuilding/failed with TargetEventID = 0, CoverageEventID = 0, BackfillLastEventID = 0
			// while keeping structure_revision equal to the active revision. For "failed", exercise the real
			// RecordUsagePricingFailure transition from a zero-target pending state.
			if startStatus == "failed" {
				if _, err := rawDB.ExecContext(ctx, `update usage_pricing_rollup_state set
					status = 'pending', backfill_last_event_id = 0, coverage_event_id = 0, target_event_id = 0, processed_events = 0
					where rollup_name = 'pricing_v1'`); err != nil {
					t.Fatalf("set pending before RecordUsagePricingFailure: %v", err)
				}
				if err := st.RecordUsagePricingFailure(ctx, errors.New("transient projection clearing"), 19_000); err != nil {
					t.Fatalf("record transient pricing failure: %v", err)
				}
				failedState, err := st.UsagePricingState(ctx)
				if err != nil {
					t.Fatalf("load failed state: %v", err)
				}
				if failedState.Status != "failed" || failedState.CoverageEventID != 0 || failedState.TargetEventID != 0 {
					t.Fatalf("failed state = %#v, want status=failed coverage=0 target=0", failedState)
				}
			} else {
				if _, err := rawDB.ExecContext(ctx, `update usage_pricing_rollup_state set
					status = ?, backfill_last_event_id = 0, coverage_event_id = 0, target_event_id = 0, processed_events = 0
					where rollup_name = 'pricing_v1'`, startStatus); err != nil {
					t.Fatalf("set %s zero-target state: %v", startStatus, err)
				}
			}
			if rows, _, available, err := st.UsagePricingHourlyRows(ctx, filter); err != nil || available || len(rows) != 0 {
				t.Fatalf("%s zero-target hourly rows = (rows=%#v, available=%v, err=%v), want unavailable", startStatus, rows, available, err)
			}
			if rows, _, available, err := st.UsagePricingAccountRows(ctx, []string{accountKey}); err != nil || available || len(rows) != 0 {
				t.Fatalf("%s zero-target account rows = (rows=%#v, available=%v, err=%v), want unavailable", startStatus, rows, available, err)
			}

			// Batch 1 (limit=10): IDs 1..10 -> must initialize target=25 and remain in rebuilding.
			b1, err := st.CatchUpUsagePricing(ctx, 10, 20_000)
			if err != nil {
				t.Fatalf("batch 1 catch up: %v", err)
			}
			if b1.Processed != 10 || b1.CoverageEventID != 10 || b1.TargetEventID != totalEvents || !b1.Pending || !b1.Rebuilt {
				t.Fatalf("batch 1 result = %#v, want processed=10 coverage=10 target=%d pending rebuilt", b1, totalEvents)
			}
			s1, err := st.UsagePricingState(ctx)
			if err != nil {
				t.Fatalf("state after batch 1: %v", err)
			}
			if s1.Status != "rebuilding" || s1.CoverageEventID != 10 || s1.TargetEventID != totalEvents {
				t.Fatalf("state after batch 1 = %#v, want rebuilding coverage=10 target=%d", s1, totalEvents)
			}
			if rows, _, available, err := st.UsagePricingHourlyRows(ctx, filter); err != nil || available || len(rows) != 0 {
				t.Fatalf("after batch 1 hourly rows = (rows=%#v, available=%v, err=%v), want unavailable", rows, available, err)
			}
			if rows, _, available, err := st.UsagePricingAccountRows(ctx, []string{accountKey}); err != nil || available || len(rows) != 0 {
				t.Fatalf("after batch 1 account rows = (rows=%#v, available=%v, err=%v), want unavailable", rows, available, err)
			}

			// Batch 2 (limit=10): IDs 11..20 (archived 11..18 + live 19..20) -> must stay rebuilding.
			b2, err := st.CatchUpUsagePricing(ctx, 10, 21_000)
			if err != nil {
				t.Fatalf("batch 2 catch up: %v", err)
			}
			if b2.Processed != 10 || b2.CoverageEventID != 20 || b2.TargetEventID != totalEvents || !b2.Pending || !b2.Rebuilt {
				t.Fatalf("batch 2 result = %#v, want processed=10 coverage=20 target=%d pending rebuilt", b2, totalEvents)
			}
			s2, err := st.UsagePricingState(ctx)
			if err != nil {
				t.Fatalf("state after batch 2: %v", err)
			}
			if s2.Status != "rebuilding" || s2.CoverageEventID != 20 || s2.TargetEventID != totalEvents {
				t.Fatalf("state after batch 2 = %#v, want rebuilding coverage=20 target=%d", s2, totalEvents)
			}
			if rows, _, available, err := st.UsagePricingHourlyRows(ctx, filter); err != nil || available || len(rows) != 0 {
				t.Fatalf("after batch 2 hourly rows = (rows=%#v, available=%v, err=%v), want unavailable", rows, available, err)
			}
			if rows, _, available, err := st.UsagePricingAccountRows(ctx, []string{accountKey}); err != nil || available || len(rows) != 0 {
				t.Fatalf("after batch 2 account rows = (rows=%#v, available=%v, err=%v), want unavailable", rows, available, err)
			}

			// Batch 3 (limit=10): IDs 21..25 -> completes rebuild and marks ready.
			b3, err := st.CatchUpUsagePricing(ctx, 10, 22_000)
			if err != nil {
				t.Fatalf("batch 3 catch up: %v", err)
			}
			if b3.Processed != 5 || b3.CoverageEventID != totalEvents || b3.TargetEventID != totalEvents || b3.Pending || !b3.Rebuilt {
				t.Fatalf("batch 3 result = %#v, want processed=5 coverage=%d target=%d !pending rebuilt", b3, totalEvents, totalEvents)
			}
			s3, err := st.UsagePricingState(ctx)
			if err != nil {
				t.Fatalf("state after batch 3: %v", err)
			}
			if s3.Status != "ready" || s3.CoverageEventID != totalEvents || s3.TargetEventID != totalEvents {
				t.Fatalf("state after batch 3 = %#v, want ready coverage=%d target=%d", s3, totalEvents, totalEvents)
			}

			hourlyRows, _, hourlyAvailable, err := st.UsagePricingHourlyRows(ctx, filter)
			if err != nil || !hourlyAvailable || len(hourlyRows) != 1 || hourlyRows[0].Calls != totalEvents || hourlyRows[0].ContextThresholdTokens != 100 {
				t.Fatalf("completed hourly rows = (available=%v, err=%v, rows=%#v), want %d calls at threshold 100", hourlyAvailable, err, hourlyRows, totalEvents)
			}
			accountRows, _, accountAvailable, err := st.UsagePricingAccountRows(ctx, []string{accountKey})
			if err != nil || !accountAvailable || len(accountRows) != 1 || accountRows[0].Calls != totalEvents || accountRows[0].ContextThresholdTokens != 100 {
				t.Fatalf("completed account rows = (available=%v, err=%v, rows=%#v), want %d calls at threshold 100", accountAvailable, err, accountRows, totalEvents)
			}
		})
	}
}

func TestPricingRollupPrecheckSnapshotDriftRejectsBeforeReset(t *testing.T) {
	cases := []struct {
		name       string
		setupSQL   string
		triggerSQL string
	}{
		{
			name: "projection status degraded and row timestamp corrupted",
			triggerSQL: `
				update usage_monitoring_rollup_state set status = 'rebuilding' where rollup_name = 'projection_v1';
				update usage_monitoring_event_projection_v1 set timestamp_ms = timestamp_ms + 999 where event_id = 2;
			`,
		},
		{
			name: "projection coverage degraded below deleted archive ref",
			triggerSQL: `
				update usage_monitoring_rollup_state set coverage_event_id = 0 where rollup_name = 'projection_v1';
			`,
		},
		{
			name: "new deleted archive run without projection row",
			setupSQL: `
				insert into usage_archive_event_refs (
					event_hash, run_id, segment_sequence, raw_event_id, timestamp_ms, archived_at_ms, raw_deleted_at_ms
				) values ('missing-after-precheck', 'run-2', 1, 99, 3609000, 25000, null);
			`,
			triggerSQL: `
				update usage_archive_event_refs set raw_deleted_at_ms = 26000 where run_id = 'run-2';
			`,
		},
		{
			name: "same archive run newly deleted ref without projection row",
			setupSQL: `
				insert into usage_archive_event_refs (
					event_hash, run_id, segment_sequence, raw_event_id, timestamp_ms, archived_at_ms, raw_deleted_at_ms
				) values ('missing-in-existing-run', 'run-1', 1, 99, 3609000, 25000, null);
			`,
			triggerSQL: `
				update usage_archive_event_refs set raw_deleted_at_ms = 26000 where event_hash = 'missing-in-existing-run';
			`,
		},
		{
			name: "projection row timestamp corrupted with unchanged state metadata",
			triggerSQL: `
				update usage_monitoring_event_projection_v1 set timestamp_ms = timestamp_ms + 999 where event_id = 2;
			`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := testutil.NewConfig(t)
			st := testutil.NewStore(t, cfg)
			hourMS := int64(3_600_000)
			threshold := func(value int64) store.ModelPrice {
				return store.ModelPrice{
					Prompt: 1,
					ContextTiers: []store.ModelPriceContextTier{
						{ThresholdTokens: value, Prompt: 2, PromptConfigured: true},
					},
				}
			}

			// Build revision A, archive and delete both events, then build revision B so
			// both revisions have stored rows and switching back to revision A requires clearing.
			if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{"resolved-model": threshold(100)}); err != nil {
				t.Fatalf("save prices A: %v", err)
			}
			events := []usage.Event{
				pricingEvent("drift-event-1", hourMS+1_000, 150),
				pricingEvent("drift-event-2", hourMS+2_000, 150),
			}
			if _, err := st.UsageEvents.InsertBatch(ctx, events); err != nil {
				t.Fatalf("insert events: %v", err)
			}
			if _, err := st.CatchUpUsageMonitoringProjection(ctx, 10, 10_000); err != nil {
				t.Fatalf("catch up projection: %v", err)
			}
			if _, err := st.CatchUpUsagePricing(ctx, 10, 10_000); err != nil {
				t.Fatalf("build pricing revision A: %v", err)
			}
			stateRevA, err := st.UsagePricingState(ctx)
			if err != nil {
				t.Fatalf("read revision A state: %v", err)
			}

			rawDB, err := sqliterepo.Open(cfg.DBPath)
			if err != nil {
				t.Fatalf("open sqlite: %v", err)
			}
			t.Cleanup(func() { _ = rawDB.Close() })
			if _, err := rawDB.ExecContext(ctx, `pragma foreign_keys = off`); err != nil {
				t.Fatalf("disable foreign keys: %v", err)
			}
			for i, ev := range events {
				if _, err := rawDB.ExecContext(ctx, `insert into usage_archive_event_refs (
					event_hash, run_id, segment_sequence, raw_event_id, timestamp_ms, archived_at_ms, raw_deleted_at_ms
				) values (?, 'run-1', 1, ?, ?, 12000, 13000)`, ev.EventHash, i+1, ev.TimestampMS); err != nil {
					t.Fatalf("insert archive ref %d: %v", i+1, err)
				}
			}
			if _, err := rawDB.ExecContext(ctx, `delete from usage_events`); err != nil {
				t.Fatalf("delete archived raw events: %v", err)
			}
			if tc.setupSQL != "" {
				if _, err := rawDB.ExecContext(ctx, tc.setupSQL); err != nil {
					t.Fatalf("run drift setup SQL: %v", err)
				}
			}

			if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{"resolved-model": threshold(200)}); err != nil {
				t.Fatalf("save prices B: %v", err)
			}
			if _, err := st.CatchUpUsagePricing(ctx, 10, 20_000); err != nil {
				t.Fatalf("build pricing revision B: %v", err)
			}
			stateRevB, err := st.UsagePricingState(ctx)
			if err != nil {
				t.Fatalf("read revision B state: %v", err)
			}
			if stateRevB.StructureRevision == stateRevA.StructureRevision {
				t.Fatalf("expected distinct structure revisions, got %q", stateRevB.StructureRevision)
			}

			// Restore revision A while projection is healthy: the trigger mutates retained
			// history at the start of the write transaction before stateQuery,
			// resetForRevision, or clearRevisionRowsBatch.
			if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{"resolved-model": threshold(100)}); err != nil {
				t.Fatalf("restore prices A: %v", err)
			}
			const driftNowMS = int64(30_000)
			if _, err := rawDB.ExecContext(ctx, fmt.Sprintf(`create trigger test_pricing_precheck_drift
				before update of last_run_started_at_ms on usage_pricing_rollup_state
				when new.rollup_name = 'pricing_v1' and new.last_run_started_at_ms = %d
				begin
					%s
				end`, driftNowMS, tc.triggerSQL)); err != nil {
				t.Fatalf("create drift trigger: %v", err)
			}
			defer func() {
				_, _ = rawDB.ExecContext(ctx, `drop trigger if exists test_pricing_precheck_drift`)
			}()

			// Limit=1 would otherwise commit status='clearing' after deleting one revA row
			// if precheckFullVerified bypassed in-tx verification despite snapshot drift.
			if _, err := st.CatchUpUsagePricing(ctx, 1, driftNowMS); !errors.Is(err, usagepricing.ErrRetainedPricingHistoryIncomplete) {
				t.Fatalf("CatchUpUsagePricing with drifted snapshot = %v, want ErrRetainedPricingHistoryIncomplete", err)
			}

			stateAfterDrift, err := st.UsagePricingState(ctx)
			if err != nil {
				t.Fatalf("read state after drifted catch up: %v", err)
			}
			if stateAfterDrift.StructureRevision != stateRevB.StructureRevision ||
				stateAfterDrift.Status != "ready" ||
				stateAfterDrift.CoverageEventID != 2 {
				t.Fatalf("drifted catch up mutated state before verification: got %#v, want revision=%q ready coverage=2",
					stateAfterDrift, stateRevB.StructureRevision)
			}
			var revAHourlyCount, revAAccountCount int
			if err := rawDB.QueryRowContext(ctx, `select count(*) from usage_pricing_hourly_rollups_v1 where structure_revision = ?`, stateRevA.StructureRevision).Scan(&revAHourlyCount); err != nil {
				t.Fatalf("count revA hourly rows: %v", err)
			}
			if err := rawDB.QueryRowContext(ctx, `select count(*) from usage_pricing_account_rollups_v1 where structure_revision = ?`, stateRevA.StructureRevision).Scan(&revAAccountCount); err != nil {
				t.Fatalf("count revA account rows: %v", err)
			}
			if revAHourlyCount != 1 || revAAccountCount != 1 {
				t.Fatalf("drifted catch up partially cleared revA rows: hourly=%d account=%d, want 1 and 1", revAHourlyCount, revAAccountCount)
			}

			// Without drift, CatchUp proceeds and completes cleanly.
			if _, err := rawDB.ExecContext(ctx, `drop trigger test_pricing_precheck_drift`); err != nil {
				t.Fatalf("drop drift trigger: %v", err)
			}
			if _, err := st.CatchUpUsagePricing(ctx, 10, 40_000); err != nil {
				t.Fatalf("clean catch up after dropping drift trigger: %v", err)
			}
			stateFinal, err := st.UsagePricingState(ctx)
			if err != nil {
				t.Fatalf("read final state: %v", err)
			}
			if stateFinal.StructureRevision != stateRevA.StructureRevision || stateFinal.Status != "ready" || stateFinal.CoverageEventID != 2 {
				t.Fatalf("final state = %#v, want revision=%q ready coverage=2", stateFinal, stateRevA.StructureRevision)
			}
		})
	}
}

func TestPricingRollupFailedPositiveCoverageZeroTargetRebuildsRetainedHistory(t *testing.T) {
	ctx := context.Background()
	cfg := testutil.NewConfig(t)
	st := testutil.NewStore(t, cfg)
	hourMS := int64(3_600_000)

	if err := st.SaveModelPrices(ctx, map[string]store.ModelPrice{
		"resolved-model": {
			Prompt: 1,
			ContextTiers: []store.ModelPriceContextTier{
				{ThresholdTokens: 100, Prompt: 2, PromptConfigured: true},
			},
		},
	}); err != nil {
		t.Fatalf("save prices: %v", err)
	}

	// Seed events 1..10 into both projection and pricing rollups.
	const initialCount = 10
	const archivedCount = 20
	const totalCount = 25
	events := make([]usage.Event, 0, totalCount)
	for i := 1; i <= totalCount; i++ {
		events = append(events, pricingEvent(fmt.Sprintf("failed-pos-cov-%d", i), hourMS+int64(i)*1_000, 150))
	}
	if _, err := st.UsageEvents.InsertBatch(ctx, events[:initialCount]); err != nil {
		t.Fatalf("insert initial events: %v", err)
	}
	if _, err := st.CatchUpUsageMonitoringProjection(ctx, 100, 10_000); err != nil {
		t.Fatalf("catch up initial projection: %v", err)
	}
	if _, err := st.CatchUpUsagePricing(ctx, 100, 10_000); err != nil {
		t.Fatalf("catch up initial pricing: %v", err)
	}

	// Insert events 11..25 and advance only the monitoring projection; then archive
	// and delete raw events 1..20 so 11..20 exist only in retained history while
	// 21..25 remain live.
	if _, err := st.UsageEvents.InsertBatch(ctx, events[initialCount:]); err != nil {
		t.Fatalf("insert remaining events: %v", err)
	}
	if _, err := st.CatchUpUsageMonitoringProjection(ctx, 100, 11_000); err != nil {
		t.Fatalf("catch up full projection: %v", err)
	}

	rawDB, err := sqliterepo.Open(cfg.DBPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	if _, err := rawDB.ExecContext(ctx, `pragma foreign_keys = off`); err != nil {
		t.Fatalf("disable foreign keys: %v", err)
	}
	for i := 1; i <= archivedCount; i++ {
		if _, err := rawDB.ExecContext(ctx, `insert into usage_archive_event_refs (
			event_hash, run_id, segment_sequence, raw_event_id, timestamp_ms, archived_at_ms, raw_deleted_at_ms
		) values (?, 'run-1', 1, ?, ?, 12000, 13000)`, events[i-1].EventHash, i, events[i-1].TimestampMS); err != nil {
			t.Fatalf("insert archive ref %d: %v", i, err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `delete from usage_events where id <= ?`, archivedCount); err != nil {
		t.Fatalf("delete archived raw events: %v", err)
	}

	// Persist failed state with positive coverage=10 and target_event_id=0.
	if _, err := rawDB.ExecContext(ctx, `update usage_pricing_rollup_state set
		status = 'failed', backfill_last_event_id = ?, coverage_event_id = ?, target_event_id = 0, last_error = 'interrupted'
		where rollup_name = 'pricing_v1'`, initialCount, initialCount); err != nil {
		t.Fatalf("set failed positive-coverage zero-target state: %v", err)
	}

	accountKey := pricingAccountKey("team-a.json", "auth-team-a")
	filter := store.UsagePricingHourlyFilter{FromMS: hourMS, ToMS: hourMS * 2}
	if rows, _, available, err := st.UsagePricingHourlyRows(ctx, filter); err != nil || available || len(rows) != 0 {
		t.Fatalf("failed positive-coverage zero-target hourly rows = (rows=%#v, available=%v, err=%v), want unavailable", rows, available, err)
	}
	if rows, _, available, err := st.UsagePricingAccountRows(ctx, []string{accountKey}); err != nil || available || len(rows) != 0 {
		t.Fatalf("failed positive-coverage zero-target account rows = (rows=%#v, available=%v, err=%v), want unavailable", rows, available, err)
	}

	// First batch of 5 must process retained-only events 11..15, stay rebuilding,
	// and keep direct rollup reads guarded.
	res1, err := st.CatchUpUsagePricing(ctx, 5, 20_000)
	if err != nil {
		t.Fatalf("first recovery batch: %v", err)
	}
	if !res1.Pending || !res1.Rebuilt || res1.CoverageEventID != 15 || res1.TargetEventID != totalCount {
		t.Fatalf("first recovery batch result = %#v, want pending rebuilt coverage=15 target=%d", res1, totalCount)
	}
	stateMid, err := st.UsagePricingState(ctx)
	if err != nil {
		t.Fatalf("read mid-recovery state: %v", err)
	}
	if stateMid.Status != "rebuilding" || stateMid.CoverageEventID != 15 || stateMid.TargetEventID != totalCount {
		t.Fatalf("mid-recovery state = %#v, want rebuilding coverage=15 target=%d", stateMid, totalCount)
	}
	if rows, _, available, err := st.UsagePricingHourlyRows(ctx, filter); err != nil || available || len(rows) != 0 {
		t.Fatalf("mid-recovery hourly rows = (rows=%#v, available=%v, err=%v), want unavailable", rows, available, err)
	}

	// Large batch finishes retained 16..20 and live 21..25 without skipping any event.
	res2, err := st.CatchUpUsagePricing(ctx, 100, 21_000)
	if err != nil {
		t.Fatalf("final recovery batch: %v", err)
	}
	if res2.Pending || res2.CoverageEventID != totalCount || res2.TargetEventID != totalCount {
		t.Fatalf("final recovery batch result = %#v, want complete coverage=%d target=%d", res2, totalCount, totalCount)
	}

	stateFinal, err := st.UsagePricingState(ctx)
	if err != nil {
		t.Fatalf("read final state: %v", err)
	}
	if stateFinal.Status != "ready" || stateFinal.CoverageEventID != totalCount || stateFinal.TargetEventID != totalCount {
		t.Fatalf("final state = %#v, want ready coverage=%d target=%d", stateFinal, totalCount, totalCount)
	}

	hourlyRows, _, available, err := st.UsagePricingHourlyRows(ctx, filter)
	if err != nil || !available || len(hourlyRows) != 1 {
		t.Fatalf("final hourly rows = (rows=%#v, available=%v, err=%v), want 1 available row", hourlyRows, available, err)
	}
	if hourlyRows[0].Calls != totalCount || hourlyRows[0].ContextThresholdTokens != 100 {
		t.Fatalf("final hourly row = %#v, want Calls=%d at threshold 100 (retained-only events 11..20 must be included)", hourlyRows[0], totalCount)
	}
	accountRows, _, available, err := st.UsagePricingAccountRows(ctx, []string{accountKey})
	if err != nil || !available || len(accountRows) != 1 {
		t.Fatalf("final account rows = (rows=%#v, available=%v, err=%v), want 1 available row", accountRows, available, err)
	}
	if accountRows[0].Calls != totalCount || accountRows[0].ContextThresholdTokens != 100 {
		t.Fatalf("final account row = %#v, want Calls=%d at threshold 100", accountRows[0], totalCount)
	}
}

func pricingEvent(hash string, timestampMS int64, inputTokens int64) usage.Event {
	sum := sha256.Sum256([]byte(hash))
	return usage.Event{
		EventHash:            hex.EncodeToString(sum[:]),
		TimestampMS:          timestampMS,
		Timestamp:            "1970-01-01T01:00:00Z",
		Provider:             "openai",
		Model:                "display-model",
		ResolvedModel:        "resolved-model",
		AccountSnapshot:      "team-a",
		AuthFileSnapshot:     "team-a.json",
		AuthProviderSnapshot: "openai",
		AuthIndex:            "auth-team-a",
		InputTokens:          inputTokens,
		OutputTokens:         10,
		TotalTokens:          inputTokens + 10,
		CreatedAtMS:          timestampMS,
	}
}

func pricingIdentityEvent(hash string, timestampMS int64, requestedModel, resolvedModel string) usage.Event {
	event := pricingEvent(hash, timestampMS, 10)
	event.Model = requestedModel
	event.ResolvedModel = resolvedModel
	return event
}

func pricingAccountKey(authFileSnapshot, authIndex string) string {
	key, valid := usageidentity.AccountKey(usageidentity.Fields{
		AuthFileSnapshot:     authFileSnapshot,
		AuthIndex:            authIndex,
		AuthProviderSnapshot: "openai",
	})
	if !valid {
		panic("invalid pricing test identity")
	}
	return key
}
