package usageaggregate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usagepricing"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usageprojection"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usage"
)

const (
	DefaultRepairMaxBuckets = 500
	MaxRepairMaxBuckets     = 5000

	RepairSourceModeRaw                = "raw"
	RepairSourceModeRetainedProjection = "retained_projection"

	RepairBucketStatusWouldRepair  = "would_repair"
	RepairBucketStatusRepaired     = "repaired"
	RepairBucketStatusUnrepairable = "unrepairable"

	RepairReasonTotalConservationMismatch = "total_conservation_mismatch"
	RepairReasonPricingRollupMismatch     = "pricing_rollup_mismatch"
	RepairReasonFrontierCoverageMismatch  = "frontier_coverage_mismatch"

	usageCacheAccountingMigrationName        = "usage_cache_accounting_v2"
	usageCacheAccountingAggregateRevisionKey = "usage_cache_accounting_v2_aggregate_revision"
	usageCacheAccountingStatusCompleted      = "completed"
)

var (
	ErrHourlyIdentityRepairInvalidRequest    = errors.New("invalid usage hourly identity repair request")
	ErrHourlyIdentityRepairSourceIncomplete  = errors.New("usage hourly identity repair source is incomplete")
	ErrHourlyIdentityRepairNotReady          = errors.New("usage hourly identity repair rollups are not ready")
	ErrHourlyIdentityRepairMaintenanceLocked = errors.New("usage maintenance is already active")
)

type HourlyIdentityRepairOptions struct {
	DryRun     bool
	FromMS     int64
	ToMS       int64
	MaxBuckets int
	NowMS      int64
}

type HourlyIdentityRepairBucketResult struct {
	BucketMS     int64    `json:"bucket_ms"`
	Status       string   `json:"status"`
	Reason       string   `json:"reason,omitempty"`
	BeforeModels []string `json:"before_models"`
	AfterModels  []string `json:"after_models"`
	CallsBefore  int64    `json:"calls_before"`
	CallsAfter   int64    `json:"calls_after"`
	TokensBefore int64    `json:"tokens_before"`
	TokensAfter  int64    `json:"tokens_after"`
}

type HourlyIdentityRepairResult struct {
	SourceMode          string                             `json:"source_mode"`
	DryRun              bool                               `json:"dry_run"`
	InspectedBuckets    int                                `json:"inspected_buckets"`
	DriftedBuckets      int                                `json:"drifted_buckets"`
	RepairedBuckets     int                                `json:"repaired_buckets"`
	UnrepairableBuckets int                                `json:"unrepairable_buckets"`
	Buckets             []HourlyIdentityRepairBucketResult `json:"buckets"`
}

func ValidateHourlyIdentityRepairOptions(options HourlyIdentityRepairOptions) (HourlyIdentityRepairOptions, error) {
	if options.FromMS < 0 {
		return HourlyIdentityRepairOptions{}, fmt.Errorf("%w: from_ms must be non-negative", ErrHourlyIdentityRepairInvalidRequest)
	}
	if options.ToMS < 0 {
		return HourlyIdentityRepairOptions{}, fmt.Errorf("%w: to_ms must be non-negative", ErrHourlyIdentityRepairInvalidRequest)
	}
	if options.FromMS > 0 && options.ToMS > 0 && options.FromMS >= options.ToMS {
		return HourlyIdentityRepairOptions{}, fmt.Errorf("%w: from_ms must be less than to_ms", ErrHourlyIdentityRepairInvalidRequest)
	}
	if options.MaxBuckets < 0 {
		return HourlyIdentityRepairOptions{}, fmt.Errorf("%w: max_buckets must be positive", ErrHourlyIdentityRepairInvalidRequest)
	}
	if options.MaxBuckets == 0 {
		options.MaxBuckets = DefaultRepairMaxBuckets
	} else if options.MaxBuckets > MaxRepairMaxBuckets {
		options.MaxBuckets = MaxRepairMaxBuckets
	}
	if options.NowMS <= 0 {
		options.NowMS = time.Now().UnixMilli()
	}
	return options, nil
}

type repairPreconditions struct {
	aggregateState       State
	pricingState         pricingStateSummary
	pricingRevision      string
	sourceMode           string
	projectionCoverageID int64
}

type pricingStateSummary struct {
	SchemaVersion     int
	StructureRevision string
	Status            string
	CoverageEventID   int64
}

type cacheAccountingMigrationState struct {
	Exists            bool
	Status            string
	StartedAtMS       int64
	TargetEventID     int64
	AggregateRevision string
}

type conservedTotals [16]int64

var retainedHourlyRepairColumns = []string{
	"timestamp_ms",
	"model",
	"requested_model",
	"resolved_model",
	"service_tier",
	"failed",
	"input_tokens",
	"output_tokens",
	"reasoning_tokens",
	"cached_tokens",
	"cache_tokens",
	"cache_read_tokens",
	"cache_creation_tokens",
	"normalized_total_input_tokens",
	"total_tokens",
	"latency_ms",
}

func (r *repository) RepairHourlyIdentity(
	ctx context.Context,
	options HourlyIdentityRepairOptions,
) (HourlyIdentityRepairResult, error) {
	validated, err := ValidateHourlyIdentityRepairOptions(options)
	if err != nil {
		return HourlyIdentityRepairResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return HourlyIdentityRepairResult{}, err
	}

	readTx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return HourlyIdentityRepairResult{}, err
	}
	defer func() { _ = readTx.Rollback() }()

	if !validated.DryRun {
		if err := ensureNoActiveMaintenanceLockTx(ctx, readTx); err != nil {
			return HourlyIdentityRepairResult{}, err
		}
	}
	pre, err := verifyRepairPreconditionsAndSourceTx(ctx, readTx)
	if err != nil {
		return HourlyIdentityRepairResult{}, err
	}

	inspectedBuckets, err := countInspectedBucketsTx(ctx, readTx, pre.pricingRevision, validated.FromMS, validated.ToMS)
	if err != nil {
		return HourlyIdentityRepairResult{}, err
	}
	driftedBuckets, err := findDriftedBucketsTx(ctx, readTx, pre.pricingRevision, validated.FromMS, validated.ToMS)
	if err != nil {
		return HourlyIdentityRepairResult{}, err
	}

	result := HourlyIdentityRepairResult{
		SourceMode:       pre.sourceMode,
		DryRun:           validated.DryRun,
		InspectedBuckets: inspectedBuckets,
		DriftedBuckets:   len(driftedBuckets),
		Buckets:          make([]HourlyIdentityRepairBucketResult, 0, min(len(driftedBuckets), validated.MaxBuckets)),
	}

	targetBuckets := driftedBuckets
	if len(targetBuckets) > validated.MaxBuckets {
		targetBuckets = targetBuckets[:validated.MaxBuckets]
	}

	if validated.DryRun {
		var frontierBuckets map[int64]struct{}
		if len(targetBuckets) > 0 && pre.aggregateState.CoverageEventID != pre.pricingState.CoverageEventID {
			frontierBuckets, err = loadFrontierBucketsTx(ctx, readTx, pre)
			if err != nil {
				return HourlyIdentityRepairResult{}, err
			}
		}
		for _, bucketMS := range targetBuckets {
			if err := ctx.Err(); err != nil {
				return HourlyIdentityRepairResult{}, err
			}
			_, isFrontier := frontierBuckets[bucketMS]
			bucketResult, _, err := evaluateBucketRepairTx(ctx, readTx, pre, bucketMS, isFrontier, true)
			if err != nil {
				return HourlyIdentityRepairResult{}, err
			}
			result.Buckets = append(result.Buckets, bucketResult)
			if bucketResult.Status == RepairBucketStatusUnrepairable {
				result.UnrepairableBuckets++
			}
		}
		if err := readTx.Commit(); err != nil {
			return HourlyIdentityRepairResult{}, err
		}
		return result, nil
	}

	if err := readTx.Commit(); err != nil {
		return HourlyIdentityRepairResult{}, err
	}
	if len(targetBuckets) == 0 {
		return result, nil
	}

	if err := r.acquireCatchUp(ctx); err != nil {
		return HourlyIdentityRepairResult{}, err
	}
	defer r.releaseCatchUp()

	for _, bucketMS := range targetBuckets {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		bucketResult, appliedSourceMode, skippedAligned, err := r.applyBucketRepair(ctx, bucketMS, validated.NowMS)
		if err != nil {
			return result, err
		}
		if appliedSourceMode != "" {
			result.SourceMode = appliedSourceMode
		}
		if skippedAligned {
			if result.DriftedBuckets > 0 {
				result.DriftedBuckets--
			}
			continue
		}
		result.Buckets = append(result.Buckets, bucketResult)
		switch bucketResult.Status {
		case RepairBucketStatusRepaired:
			result.RepairedBuckets++
		case RepairBucketStatusUnrepairable:
			result.UnrepairableBuckets++
		}
	}

	return result, nil
}

func (r *repository) applyBucketRepair(
	ctx context.Context,
	bucketMS int64,
	nowMS int64,
) (HourlyIdentityRepairBucketResult, string, bool, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return HourlyIdentityRepairBucketResult{}, "", false, err
	}
	defer func() { _ = tx.Rollback() }()

	// Acquire SQLite's write lock on usage_hourly_aggregate_state before reading
	// checkpoints so UsageHourlyAggregateWorker.CatchUp cannot advance
	// coverage_event_id concurrently while this bucket is recomputed and replaced.
	if _, err := tx.ExecContext(ctx, `update usage_hourly_aggregate_state
		set updated_at_ms = updated_at_ms
		where aggregate_name = ? and schema_version = ?`,
		AggregateName, SchemaVersion,
	); err != nil {
		return HourlyIdentityRepairBucketResult{}, "", false, err
	}

	if err := ensureNoActiveMaintenanceLockTx(ctx, tx); err != nil {
		return HourlyIdentityRepairBucketResult{}, "", false, err
	}
	pre, err := verifyRepairPreconditionsAndSourceTx(ctx, tx)
	if err != nil {
		return HourlyIdentityRepairBucketResult{}, "", false, err
	}

	beforeRows, err := loadCoreBucketRowsTx(ctx, tx, bucketMS)
	if err != nil {
		return HourlyIdentityRepairBucketResult{}, pre.sourceMode, false, err
	}
	pricingRows, err := loadPricingBucketRowsTx(ctx, tx, pre.pricingRevision, bucketMS)
	if err != nil {
		return HourlyIdentityRepairBucketResult{}, pre.sourceMode, false, err
	}
	if rowsMatchConservedMetrics(beforeRows, pricingRows) {
		return HourlyIdentityRepairBucketResult{}, pre.sourceMode, true, nil
	}

	isFrontier := false
	if pre.aggregateState.CoverageEventID != pre.pricingState.CoverageEventID {
		isFrontier, err = bucketHasFrontierSkewTx(ctx, tx, pre, bucketMS)
		if err != nil {
			return HourlyIdentityRepairBucketResult{}, pre.sourceMode, false, err
		}
	}

	bucketResult, afterRows, err := evaluateBucketWithLoadedRowsTx(ctx, tx, pre, bucketMS, beforeRows, pricingRows, isFrontier, false)
	if err != nil {
		return HourlyIdentityRepairBucketResult{}, pre.sourceMode, false, err
	}
	if bucketResult.Status == RepairBucketStatusUnrepairable {
		return bucketResult, pre.sourceMode, false, nil
	}

	if _, err := tx.ExecContext(ctx, `delete from usage_hourly_aggregate_v1 where bucket_ms = ?`, bucketMS); err != nil {
		return HourlyIdentityRepairBucketResult{}, pre.sourceMode, false, err
	}
	for _, row := range afterRows {
		failedInt := 0
		if row.Failed {
			failedInt = 1
		}
		if _, err := tx.ExecContext(ctx, `insert into usage_hourly_aggregate_v1 (
			bucket_ms,
			model,
			billing_model,
			service_tier,
			failed,
			calls,
			input_tokens,
			output_tokens,
			reasoning_tokens,
			cached_tokens,
			cache_read_tokens,
			cache_creation_tokens,
			long_input_tokens,
			long_output_tokens,
			long_cached_tokens,
			long_cache_read_tokens,
			long_cache_creation_tokens,
			total_tokens,
			latency_sum_ms,
			latency_samples,
			zero_token_calls,
			updated_at_ms
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			row.BucketMS,
			row.Model,
			row.BillingModel,
			row.ServiceTier,
			failedInt,
			row.Calls,
			row.InputTokens,
			row.OutputTokens,
			row.ReasoningTokens,
			row.CachedTokens,
			row.CacheReadTokens,
			row.CacheCreationTokens,
			row.LongInputTokens,
			row.LongOutputTokens,
			row.LongCachedTokens,
			row.LongCacheReadTokens,
			row.LongCacheCreationTokens,
			row.TotalTokens,
			row.LatencySumMS,
			row.LatencySamples,
			row.ZeroTokenCalls,
			nowMS,
		); err != nil {
			return HourlyIdentityRepairBucketResult{}, pre.sourceMode, false, err
		}
	}

	postWriteRows, err := loadCoreBucketRowsTx(ctx, tx, bucketMS)
	if err != nil {
		return HourlyIdentityRepairBucketResult{}, pre.sourceMode, false, err
	}
	if !rowsMatchConservedMetrics(postWriteRows, pricingRows) {
		return HourlyIdentityRepairBucketResult{}, pre.sourceMode, false, fmt.Errorf(
			"post-write alignment verification failed for bucket %d",
			bucketMS,
		)
	}

	if err := tx.Commit(); err != nil {
		return HourlyIdentityRepairBucketResult{}, pre.sourceMode, false, err
	}
	return bucketResult, pre.sourceMode, false, nil
}

func ensureNoActiveMaintenanceLockTx(ctx context.Context, tx *sql.Tx) error {
	var lockTableExists int
	if err := tx.QueryRowContext(ctx, `select count(*) from sqlite_master where type = 'table' and name = 'usage_maintenance_locks'`).Scan(&lockTableExists); err != nil {
		return err
	}
	if lockTableExists > 0 {
		var lockName, runID, operation string
		err := tx.QueryRowContext(ctx, `select name, run_id, operation
			from usage_maintenance_locks
			order by acquired_at_ms asc limit 1`).Scan(&lockName, &runID, &operation)
		if err == nil {
			return fmt.Errorf("%w: lock %q held by run %s (%s)", ErrHourlyIdentityRepairMaintenanceLocked, lockName, runID, operation)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}

	var runsTableExists int
	if err := tx.QueryRowContext(ctx, `select count(*) from sqlite_master where type = 'table' and name = 'usage_archive_runs'`).Scan(&runsTableExists); err != nil {
		return err
	}
	if runsTableExists > 0 {
		var runID, mode, status string
		err := tx.QueryRowContext(ctx, `select id, mode, status
			from usage_archive_runs
			where status in ('archiving', 'verifying', 'deleting')
			order by created_at_ms asc limit 1`).Scan(&runID, &mode, &status)
		if err == nil {
			return fmt.Errorf("%w: active %s archive run %s (%s)", ErrHourlyIdentityRepairMaintenanceLocked, mode, runID, status)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	return nil
}

func verifyRepairPreconditionsAndSourceTx(ctx context.Context, tx *sql.Tx) (repairPreconditions, error) {
	migration, err := loadCacheAccountingMigrationStateTx(ctx, tx)
	if err != nil {
		return repairPreconditions{}, err
	}
	if !migration.Exists || migration.Status != usageCacheAccountingStatusCompleted {
		return repairPreconditions{}, fmt.Errorf(
			"%w: cache accounting migration is not completed (exists=%t status=%q)",
			ErrHourlyIdentityRepairNotReady,
			migration.Exists,
			migration.Status,
		)
	}

	aggregateState, err := stateQuery(ctx, tx, AggregateName)
	if errors.Is(err, sql.ErrNoRows) {
		return repairPreconditions{}, fmt.Errorf("%w: hourly aggregate state is missing", ErrHourlyIdentityRepairNotReady)
	}
	if err != nil {
		return repairPreconditions{}, err
	}
	if aggregateState.SchemaVersion != SchemaVersion {
		return repairPreconditions{}, fmt.Errorf(
			"%w: hourly aggregate schema version=%d want=%d",
			ErrHourlyIdentityRepairNotReady,
			aggregateState.SchemaVersion,
			SchemaVersion,
		)
	}
	if aggregateState.Status != "ready" {
		return repairPreconditions{}, fmt.Errorf(
			"%w: hourly aggregate status=%q want=\"ready\"",
			ErrHourlyIdentityRepairNotReady,
			aggregateState.Status,
		)
	}
	if !IsCurrentStructureRevisionWithMigration(aggregateState.StructureRevision, CacheAccountingMigrationContext{
		Completed:                  true,
		PersistedAggregateRevision: migration.AggregateRevision,
		StartedAtMS:                migration.StartedAtMS,
		TargetEventID:              migration.TargetEventID,
	}) {
		return repairPreconditions{}, fmt.Errorf(
			"%w: hourly aggregate structure revision %q is not current",
			ErrHourlyIdentityRepairNotReady,
			aggregateState.StructureRevision,
		)
	}

	currentPricingRevision, err := usagepricing.StructureRevision(ctx, tx)
	if err != nil {
		return repairPreconditions{}, err
	}
	pricingState, err := loadPricingStateSummaryTx(ctx, tx)
	if errors.Is(err, sql.ErrNoRows) {
		return repairPreconditions{}, fmt.Errorf("%w: pricing rollup state is missing", ErrHourlyIdentityRepairNotReady)
	}
	if err != nil {
		return repairPreconditions{}, err
	}
	if pricingState.SchemaVersion != usagepricing.SchemaVersion {
		return repairPreconditions{}, fmt.Errorf(
			"%w: pricing rollup schema version=%d want=%d",
			ErrHourlyIdentityRepairNotReady,
			pricingState.SchemaVersion,
			usagepricing.SchemaVersion,
		)
	}
	if pricingState.Status != "ready" {
		return repairPreconditions{}, fmt.Errorf(
			"%w: pricing rollup status=%q want=\"ready\"",
			ErrHourlyIdentityRepairNotReady,
			pricingState.Status,
		)
	}
	if pricingState.StructureRevision != currentPricingRevision {
		return repairPreconditions{}, fmt.Errorf(
			"%w: pricing rollup structure revision %q does not match current %q",
			ErrHourlyIdentityRepairNotReady,
			pricingState.StructureRevision,
			currentPricingRevision,
		)
	}
	if aggregateState.CoverageEventID > 0 && pricingState.CoverageEventID == 0 {
		return repairPreconditions{}, fmt.Errorf(
			"%w: pricing rollup has not yet covered hourly aggregate events",
			ErrHourlyIdentityRepairNotReady,
		)
	}

	hasDeletedRaw, err := historicalRawDeletionExistsTx(ctx, tx)
	if err != nil {
		return repairPreconditions{}, err
	}
	sourceMode := RepairSourceModeRaw
	var projectionCoverageID int64
	if hasDeletedRaw {
		if err := usagepricing.VerifyRetainedPricingRebuildSourceTx(ctx, tx); err != nil {
			if errors.Is(err, usagepricing.ErrRetainedPricingHistoryIncomplete) {
				return repairPreconditions{}, fmt.Errorf("%w: %w", ErrHourlyIdentityRepairSourceIncomplete, err)
			}
			return repairPreconditions{}, err
		}
		projectionCoverageID, err = loadProjectionCoverageIDTx(ctx, tx)
		if err != nil {
			return repairPreconditions{}, err
		}
		sourceMode = RepairSourceModeRetainedProjection
	}

	return repairPreconditions{
		aggregateState:       aggregateState,
		pricingState:         pricingState,
		pricingRevision:      currentPricingRevision,
		sourceMode:           sourceMode,
		projectionCoverageID: projectionCoverageID,
	}, nil
}

func loadCacheAccountingMigrationStateTx(ctx context.Context, tx *sql.Tx) (cacheAccountingMigrationState, error) {
	var state cacheAccountingMigrationState
	var startedAtMS sql.NullInt64
	var aggregateRevision sql.NullString
	err := tx.QueryRowContext(ctx, `select
		m.status, m.started_at_ms, m.target_event_id,
		(select value from settings where key = ?)
		from usage_data_migrations m
		where m.name = ?`,
		usageCacheAccountingAggregateRevisionKey,
		usageCacheAccountingMigrationName,
	).Scan(&state.Status, &startedAtMS, &state.TargetEventID, &aggregateRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return cacheAccountingMigrationState{}, nil
	}
	if err != nil {
		return cacheAccountingMigrationState{}, err
	}
	state.Exists = true
	state.StartedAtMS = startedAtMS.Int64
	state.AggregateRevision = aggregateRevision.String
	return state, nil
}

func loadPricingStateSummaryTx(ctx context.Context, tx *sql.Tx) (pricingStateSummary, error) {
	var state pricingStateSummary
	err := tx.QueryRowContext(ctx, `select
		schema_version, structure_revision, status, coverage_event_id
		from usage_pricing_rollup_state
		where rollup_name = ?`,
		usagepricing.RollupName,
	).Scan(
		&state.SchemaVersion,
		&state.StructureRevision,
		&state.Status,
		&state.CoverageEventID,
	)
	return state, err
}

func historicalRawDeletionExistsTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	var tableExists int
	if err := tx.QueryRowContext(ctx, `select count(*) from sqlite_master where type = 'table' and name = 'usage_archive_event_refs'`).Scan(&tableExists); err != nil {
		return false, fmt.Errorf("inspect usage archive event refs table for raw deletion: %w", err)
	}
	if tableExists == 0 {
		return false, nil
	}
	var hasDeletedRaw int
	if err := tx.QueryRowContext(ctx, `select exists (
		select 1 from usage_archive_event_refs where raw_deleted_at_ms is not null
	)`).Scan(&hasDeletedRaw); err != nil {
		return false, fmt.Errorf("inspect deleted raw events: %w", err)
	}
	return hasDeletedRaw != 0, nil
}

func loadProjectionCoverageIDTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	var coverageID int64
	err := tx.QueryRowContext(ctx, `select coverage_event_id
		from usage_monitoring_rollup_state
		where rollup_name = 'projection_v1'`).Scan(&coverageID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: retained usage projection state is unavailable", ErrHourlyIdentityRepairSourceIncomplete)
	}
	return coverageID, err
}

func bucketRangePredicates(fromMS, toMS int64) (string, []any) {
	conditions := []string{"1 = 1"}
	args := make([]any, 0, 2)
	if fromMS > 0 {
		conditions = append(conditions, "bucket_ms >= ?")
		args = append(args, fromMS)
	}
	if toMS > 0 {
		conditions = append(conditions, "bucket_ms < ?")
		args = append(args, toMS)
	}
	return strings.Join(conditions, " and "), args
}

func countInspectedBucketsTx(ctx context.Context, tx *sql.Tx, pricingRevision string, fromMS, toMS int64) (int, error) {
	rangeClause, rangeArgs := bucketRangePredicates(fromMS, toMS)
	args := make([]any, 0, len(rangeArgs)*2+1)
	args = append(args, rangeArgs...)
	args = append(args, pricingRevision)
	args = append(args, rangeArgs...)

	var count int
	query := fmt.Sprintf(`select count(*) from (
		select distinct bucket_ms from usage_hourly_aggregate_v1 where %s
		union
		select distinct bucket_ms from usage_pricing_hourly_rollups_v1 where structure_revision = ? and %s
	)`, rangeClause, rangeClause)
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

func findDriftedBucketsTx(ctx context.Context, tx *sql.Tx, pricingRevision string, fromMS, toMS int64) ([]int64, error) {
	rangeClause, rangeArgs := bucketRangePredicates(fromMS, toMS)
	args := make([]any, 0, len(rangeArgs)*2+1)
	args = append(args, rangeArgs...)
	args = append(args, pricingRevision)
	args = append(args, rangeArgs...)

	query := fmt.Sprintf(`with core as (
		select
			bucket_ms,
			model,
			billing_model,
			service_tier,
			case when failed != 0 then 1 else 0 end as failed,
			calls,
			input_tokens,
			output_tokens,
			reasoning_tokens,
			cached_tokens,
			cache_read_tokens,
			cache_creation_tokens,
			long_input_tokens,
			long_output_tokens,
			long_cached_tokens,
			long_cache_read_tokens,
			long_cache_creation_tokens,
			total_tokens,
			latency_sum_ms,
			latency_samples,
			zero_token_calls
		from usage_hourly_aggregate_v1
		where %s
	),
	pricing as (
		select
			bucket_ms,
			model,
			billing_model,
			service_tier,
			case when failed != 0 then 1 else 0 end as failed,
			sum(calls) as calls,
			sum(input_tokens) as input_tokens,
			sum(output_tokens) as output_tokens,
			sum(reasoning_tokens) as reasoning_tokens,
			sum(cached_tokens) as cached_tokens,
			sum(cache_read_tokens) as cache_read_tokens,
			sum(cache_creation_tokens) as cache_creation_tokens,
			sum(long_input_tokens) as long_input_tokens,
			sum(long_output_tokens) as long_output_tokens,
			sum(long_cached_tokens) as long_cached_tokens,
			sum(long_cache_read_tokens) as long_cache_read_tokens,
			sum(long_cache_creation_tokens) as long_cache_creation_tokens,
			sum(total_tokens) as total_tokens,
			sum(latency_sum_ms) as latency_sum_ms,
			sum(latency_samples) as latency_samples,
			sum(zero_token_calls) as zero_token_calls
		from usage_pricing_hourly_rollups_v1
		where structure_revision = ? and %s
		group by bucket_ms, model, billing_model, service_tier, case when failed != 0 then 1 else 0 end
	)
	select distinct bucket_ms from (
		select bucket_ms from (
			select * from core
			except
			select * from pricing
		)
		union
		select bucket_ms from (
			select * from pricing
			except
			select * from core
		)
	)
	order by bucket_ms asc`, rangeClause, rangeClause)

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var buckets []int64
	for rows.Next() {
		var bucketMS int64
		if err := rows.Scan(&bucketMS); err != nil {
			return nil, err
		}
		buckets = append(buckets, bucketMS)
	}
	return buckets, rows.Err()
}

func loadFrontierBucketsTx(ctx context.Context, tx *sql.Tx, pre repairPreconditions) (map[int64]struct{}, error) {
	minCov := min(pre.aggregateState.CoverageEventID, pre.pricingState.CoverageEventID)
	maxCov := max(pre.aggregateState.CoverageEventID, pre.pricingState.CoverageEventID)
	if minCov >= maxCov {
		return nil, nil
	}

	var query string
	var args []any
	if pre.sourceMode == RepairSourceModeRetainedProjection {
		query = fmt.Sprintf(`select distinct timestamp_ms - (timestamp_ms %% %d) as bucket_ms
			from usage_events
			where id > ? and id <= ?
			union
			select distinct archived.timestamp_ms - (archived.timestamp_ms %% %d) as bucket_ms
			from usage_archive_event_refs archived
			where archived.raw_deleted_at_ms is not null
				and archived.raw_event_id > ? and archived.raw_event_id <= ?
				and not exists (
					select 1 from usage_events live
					where live.event_hash = archived.event_hash and live.id <= ?
				)`, hourMS, hourMS)
		args = []any{minCov, maxCov, minCov, maxCov, maxCov}
	} else {
		query = fmt.Sprintf(`select distinct timestamp_ms - (timestamp_ms %% %d) as bucket_ms
			from usage_events
			where id > ? and id <= ?`, hourMS)
		args = []any{minCov, maxCov}
	}

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	buckets := map[int64]struct{}{}
	for rows.Next() {
		var bucketMS int64
		if err := rows.Scan(&bucketMS); err != nil {
			return nil, err
		}
		buckets[bucketMS] = struct{}{}
	}
	return buckets, rows.Err()
}

func bucketHasFrontierSkewTx(ctx context.Context, tx *sql.Tx, pre repairPreconditions, bucketMS int64) (bool, error) {
	minCov := min(pre.aggregateState.CoverageEventID, pre.pricingState.CoverageEventID)
	maxCov := max(pre.aggregateState.CoverageEventID, pre.pricingState.CoverageEventID)
	if minCov >= maxCov {
		return false, nil
	}
	nextBucketMS := bucketMS + hourMS

	var hasLive bool
	if err := tx.QueryRowContext(ctx, `select exists (
		select 1 from usage_events
		where id > ? and id <= ?
			and timestamp_ms >= ? and timestamp_ms < ?
	)`, minCov, maxCov, bucketMS, nextBucketMS).Scan(&hasLive); err != nil {
		return false, err
	}
	if hasLive || pre.sourceMode != RepairSourceModeRetainedProjection {
		return hasLive, nil
	}

	var hasDeleted bool
	if err := tx.QueryRowContext(ctx, `select exists (
		select 1 from usage_archive_event_refs archived
		where archived.raw_deleted_at_ms is not null
			and archived.raw_event_id > ? and archived.raw_event_id <= ?
			and archived.timestamp_ms >= ? and archived.timestamp_ms < ?
			and not exists (
				select 1 from usage_events live
				where live.event_hash = archived.event_hash and live.id <= ?
			)
	)`, minCov, maxCov, bucketMS, nextBucketMS, maxCov).Scan(&hasDeleted); err != nil {
		return false, err
	}
	return hasDeleted, nil
}

func evaluateBucketRepairTx(
	ctx context.Context,
	tx *sql.Tx,
	pre repairPreconditions,
	bucketMS int64,
	isFrontier bool,
	dryRun bool,
) (HourlyIdentityRepairBucketResult, []Row, error) {
	beforeRows, err := loadCoreBucketRowsTx(ctx, tx, bucketMS)
	if err != nil {
		return HourlyIdentityRepairBucketResult{}, nil, err
	}
	pricingRows, err := loadPricingBucketRowsTx(ctx, tx, pre.pricingRevision, bucketMS)
	if err != nil {
		return HourlyIdentityRepairBucketResult{}, nil, err
	}
	return evaluateBucketWithLoadedRowsTx(ctx, tx, pre, bucketMS, beforeRows, pricingRows, isFrontier, dryRun)
}

func evaluateBucketWithLoadedRowsTx(
	ctx context.Context,
	tx *sql.Tx,
	pre repairPreconditions,
	bucketMS int64,
	beforeRows []Row,
	pricingRows []Row,
	isFrontier bool,
	dryRun bool,
) (HourlyIdentityRepairBucketResult, []Row, error) {
	afterRows, err := recomputeBucketRowsTx(ctx, tx, pre, bucketMS)
	if err != nil {
		return HourlyIdentityRepairBucketResult{}, nil, err
	}

	callsBefore, tokensBefore := sumCallsAndTokens(beforeRows)
	callsAfter, tokensAfter := sumCallsAndTokens(afterRows)

	bucketResult := HourlyIdentityRepairBucketResult{
		BucketMS:     bucketMS,
		BeforeModels: collectRowModelIdentities(beforeRows),
		AfterModels:  collectRowModelIdentities(afterRows),
		CallsBefore:  callsBefore,
		CallsAfter:   callsAfter,
		TokensBefore: tokensBefore,
		TokensAfter:  tokensAfter,
	}

	switch {
	case isFrontier:
		bucketResult.Status = RepairBucketStatusUnrepairable
		bucketResult.Reason = RepairReasonFrontierCoverageMismatch
		return bucketResult, nil, nil
	case callsBefore != callsAfter || tokensBefore != tokensAfter:
		bucketResult.Status = RepairBucketStatusUnrepairable
		bucketResult.Reason = RepairReasonTotalConservationMismatch
		return bucketResult, nil, nil
	case !rowsMatchConservedMetrics(afterRows, pricingRows):
		bucketResult.Status = RepairBucketStatusUnrepairable
		bucketResult.Reason = RepairReasonPricingRollupMismatch
		return bucketResult, nil, nil
	}

	if dryRun {
		bucketResult.Status = RepairBucketStatusWouldRepair
	} else {
		bucketResult.Status = RepairBucketStatusRepaired
	}
	return bucketResult, afterRows, nil
}

func loadCoreBucketRowsTx(ctx context.Context, tx *sql.Tx, bucketMS int64) ([]Row, error) {
	rows, err := tx.QueryContext(ctx, `select
		bucket_ms,
		model,
		billing_model,
		service_tier,
		failed,
		calls,
		input_tokens,
		output_tokens,
		reasoning_tokens,
		cached_tokens,
		cache_read_tokens,
		cache_creation_tokens,
		long_input_tokens,
		long_output_tokens,
		long_cached_tokens,
		long_cache_read_tokens,
		long_cache_creation_tokens,
		total_tokens,
		latency_sum_ms,
		latency_samples,
		zero_token_calls
	from usage_hourly_aggregate_v1
	where bucket_ms = ?
	order by bucket_ms, model, billing_model, service_tier, failed`, bucketMS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	grouped := make(map[rowKey]*Row)
	if err := scanAndMergeRows(rows, grouped); err != nil {
		return nil, err
	}
	return sortedRows(grouped), nil
}

func loadPricingBucketRowsTx(ctx context.Context, tx *sql.Tx, pricingRevision string, bucketMS int64) ([]Row, error) {
	rows, err := tx.QueryContext(ctx, `select
		bucket_ms,
		model,
		billing_model,
		service_tier,
		case when failed != 0 then 1 else 0 end as failed,
		sum(calls),
		sum(input_tokens),
		sum(output_tokens),
		sum(reasoning_tokens),
		sum(cached_tokens),
		sum(cache_read_tokens),
		sum(cache_creation_tokens),
		sum(long_input_tokens),
		sum(long_output_tokens),
		sum(long_cached_tokens),
		sum(long_cache_read_tokens),
		sum(long_cache_creation_tokens),
		sum(total_tokens),
		sum(latency_sum_ms),
		sum(latency_samples),
		sum(zero_token_calls)
	from usage_pricing_hourly_rollups_v1
	where structure_revision = ? and bucket_ms = ?
	group by bucket_ms, model, billing_model, service_tier, case when failed != 0 then 1 else 0 end
	order by bucket_ms, model, billing_model, service_tier, failed`, pricingRevision, bucketMS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	grouped := make(map[rowKey]*Row)
	if err := scanAndMergeRows(rows, grouped); err != nil {
		return nil, err
	}
	return sortedRows(grouped), nil
}

func recomputeBucketRowsTx(ctx context.Context, tx *sql.Tx, pre repairPreconditions, bucketMS int64) ([]Row, error) {
	nextBucketMS := bucketMS + hourMS
	coverageID := pre.aggregateState.CoverageEventID

	var sourceSQL string
	var args []any
	if pre.sourceMode == RepairSourceModeRetainedProjection {
		projectionUpper := coverageID
		if pre.projectionCoverageID < projectionUpper {
			projectionUpper = pre.projectionCoverageID
		}
		liveCols := strings.Join(retainedHourlyRepairColumns, ", e.")
		projCols := strings.Join(retainedHourlyRepairColumns, ", p.")
		sourceSQL = fmt.Sprintf(`(
			select e.id, e.%s
			from usage_events e
			where e.timestamp_ms >= ? and e.timestamp_ms < ?
				and e.id <= ?
			union all
			select p.event_id as id, p.%s
			from usage_archive_event_refs archived
			join %s p
				on p.event_id = archived.raw_event_id
				and archived.timestamp_ms = p.timestamp_ms
			where archived.raw_deleted_at_ms is not null
				and archived.timestamp_ms >= ? and archived.timestamp_ms < ?
				and p.event_id <= ?
				and not exists (
					select 1 from usage_events live
					where live.event_hash = archived.event_hash and live.id <= ?
				)
		)`, liveCols, projCols, usageprojection.EventTable)
		args = []any{
			bucketMS, nextBucketMS, coverageID,
			bucketMS, nextBucketMS, projectionUpper, coverageID,
		}
	} else {
		sourceSQL = `(
			select * from usage_events e
			where e.timestamp_ms >= ? and e.timestamp_ms < ?
				and e.id <= ?
		)`
		args = []any{bucketMS, nextBucketMS, coverageID}
	}

	query := fmt.Sprintf(`select
		timestamp_ms - (timestamp_ms %% %d) as bucket_ms,
		%s as model,
		coalesce(nullif(resolved_model, ''), %s) as billing_model,
		coalesce(service_tier, '') as service_tier,
		failed,
		count(*),
		coalesce(sum(coalesce(normalized_total_input_tokens, input_tokens, 0)), 0),
		coalesce(sum(output_tokens), 0),
		coalesce(sum(reasoning_tokens), 0),
		coalesce(sum(max(max(cached_tokens, cache_tokens) - max(cache_read_tokens, 0) - max(cache_creation_tokens, 0), 0)), 0),
		coalesce(sum(cache_read_tokens), 0),
		coalesce(sum(cache_creation_tokens), 0),
		coalesce(sum(case when coalesce(normalized_total_input_tokens, input_tokens, 0) > %d then coalesce(normalized_total_input_tokens, input_tokens, 0) else 0 end), 0),
		coalesce(sum(case when coalesce(normalized_total_input_tokens, input_tokens, 0) > %d then output_tokens else 0 end), 0),
		coalesce(sum(case when coalesce(normalized_total_input_tokens, input_tokens, 0) > %d then max(max(cached_tokens, cache_tokens) - max(cache_read_tokens, 0) - max(cache_creation_tokens, 0), 0) else 0 end), 0),
		coalesce(sum(case when coalesce(normalized_total_input_tokens, input_tokens, 0) > %d then cache_read_tokens else 0 end), 0),
		coalesce(sum(case when coalesce(normalized_total_input_tokens, input_tokens, 0) > %d then cache_creation_tokens else 0 end), 0),
		coalesce(sum(total_tokens), 0),
		coalesce(sum(case when latency_ms is not null and latency_ms != 0 then latency_ms else 0 end), 0),
		count(nullif(latency_ms, 0)),
		coalesce(sum(case when total_tokens = 0 and failed = 0 then 1 else 0 end), 0)
	from %s
	group by 1, 2, 3, 4, 5
	order by 1, 2, 3, 4, 5`,
		hourMS,
		analyticsModelExpression,
		analyticsModelExpression,
		usage.LongContextInputTokenThreshold,
		usage.LongContextInputTokenThreshold,
		usage.LongContextInputTokenThreshold,
		usage.LongContextInputTokenThreshold,
		usage.LongContextInputTokenThreshold,
		sourceSQL,
	)

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	grouped := make(map[rowKey]*Row)
	if err := scanAndMergeRows(rows, grouped); err != nil {
		return nil, err
	}
	return sortedRows(grouped), nil
}

func rowConservedTotals(row Row) conservedTotals {
	return conservedTotals{
		row.Calls,
		row.InputTokens,
		row.OutputTokens,
		row.ReasoningTokens,
		row.CachedTokens,
		row.CacheReadTokens,
		row.CacheCreationTokens,
		row.LongInputTokens,
		row.LongOutputTokens,
		row.LongCachedTokens,
		row.LongCacheReadTokens,
		row.LongCacheCreationTokens,
		row.TotalTokens,
		row.LatencySumMS,
		row.LatencySamples,
		row.ZeroTokenCalls,
	}
}

func rowsMatchConservedMetrics(a, b []Row) bool {
	groupedA := make(map[rowKey]conservedTotals, len(a))
	for _, row := range a {
		key := rowKey{
			bucketMS:     row.BucketMS,
			model:        row.Model,
			billingModel: row.BillingModel,
			serviceTier:  row.ServiceTier,
			failed:       row.Failed,
		}
		totals := groupedA[key]
		values := rowConservedTotals(row)
		for index, value := range values {
			totals[index] += value
		}
		groupedA[key] = totals
	}
	groupedB := make(map[rowKey]conservedTotals, len(b))
	for _, row := range b {
		key := rowKey{
			bucketMS:     row.BucketMS,
			model:        row.Model,
			billingModel: row.BillingModel,
			serviceTier:  row.ServiceTier,
			failed:       row.Failed,
		}
		totals := groupedB[key]
		values := rowConservedTotals(row)
		for index, value := range values {
			totals[index] += value
		}
		groupedB[key] = totals
	}
	if len(groupedA) != len(groupedB) {
		return false
	}
	for key, totalsA := range groupedA {
		totalsB, ok := groupedB[key]
		if !ok || totalsA != totalsB {
			return false
		}
	}
	return true
}

func sumCallsAndTokens(rows []Row) (calls int64, totalTokens int64) {
	for _, row := range rows {
		calls += row.Calls
		totalTokens += row.TotalTokens
	}
	return calls, totalTokens
}

func collectRowModelIdentities(rows []Row) []string {
	if len(rows) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(rows))
	models := make([]string, 0, len(rows))
	for _, row := range rows {
		label := formatModelIdentity(row.Model, row.BillingModel)
		if label == "" {
			continue
		}
		if _, ok := seen[label]; ok {
			continue
		}
		seen[label] = struct{}{}
		models = append(models, label)
	}
	sort.Strings(models)
	return models
}

func formatModelIdentity(model, billingModel string) string {
	trimmedModel := strings.TrimSpace(model)
	trimmedBilling := strings.TrimSpace(billingModel)
	switch {
	case trimmedModel != "" && trimmedBilling != "" && trimmedBilling != trimmedModel:
		return fmt.Sprintf("%s (billing=%s)", trimmedModel, trimmedBilling)
	case trimmedModel != "":
		return trimmedModel
	default:
		return trimmedBilling
	}
}
