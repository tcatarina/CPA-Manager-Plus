package usagepricing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usageaggregate"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usageprojection"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usageidentity"
)

const (
	usageCacheAccountingMigrationName        = "usage_cache_accounting_v2"
	usageCacheAccountingAggregateRevisionKey = "usage_cache_accounting_v2_aggregate_revision"
	usageCacheAccountingCompletedStatus      = "completed"
	statsRollupName                          = "stats_v1"
	statsSchemaVersion                       = 1
)

// CheckAndAdvanceUnusedPriceStructureChangeTx verifies whether a structural
// model-price mutation (added/deleted model IDs or changed context-tier
// thresholds) touches any model with historical usage.
//
// If zero historical usage is proven under the active database state (raw
// intact, retained projection complete, or retained projection incomplete with
// ready core/pricing/stats coverage), it atomically re-stamps pricing_v1 and
// stats_v1 structure revisions in place so saving succeeds without a full
// rollup rebuild.
//
// If raw history was deleted without complete retained projection and either
// preconditions fail or any historical usage is found, it fails closed with
// ErrRetainedPricingHistoryIncomplete (preserving raw SQL/system errors).
func CheckAndAdvanceUnusedPriceStructureChangeTx(
	ctx context.Context,
	tx *sql.Tx,
	beforeRevision string,
	afterRevision string,
	changedKeys []string,
	nowMS int64,
) error {
	targetKeys := sortedUniqueStrings(changedKeys)
	if len(targetKeys) == 0 || beforeRevision == afterRevision {
		return nil
	}
	beforeFullRev := usageidentity.PricingStructureRevision(beforeRevision)
	afterFullRev := usageidentity.PricingStructureRevision(afterRevision)
	if beforeFullRev == afterFullRev {
		return nil
	}
	if nowMS <= 0 {
		nowMS = time.Now().UnixMilli()
	}

	encodedTargetsBytes, err := json.Marshal(targetKeys)
	if err != nil {
		return err
	}
	encodedTargets := string(encodedTargetsBytes)

	deletedRuns, err := deletedArchivedRunsTx(ctx, tx)
	if err != nil {
		return err
	}

	// State A: no historical raw deletion.
	if len(deletedRuns) == 0 {
		hasUsage, err := usageEventsHaveAnyTargetModelTx(ctx, tx, encodedTargets)
		if err != nil {
			return err
		}
		if hasUsage {
			return nil
		}
		return restampActiveRollupRevisionsInPlaceTx(ctx, tx, beforeFullRev, afterFullRev, nowMS)
	}

	// Raw deleted: inspect retained projection completeness.
	coverageID, verifyErr := verifyRetainedPricingRebuildSourceForRunsTx(ctx, tx, deletedRuns)
	if verifyErr == nil {
		// State B: raw deleted and retained projection complete.
		hasUsage, err := retainedSourceHasAnyTargetModelTx(ctx, tx, coverageID, encodedTargets)
		if err != nil {
			return err
		}
		if hasUsage {
			return nil
		}
		return restampActiveRollupRevisionsInPlaceTx(ctx, tx, beforeFullRev, afterFullRev, nowMS)
	}

	// Preserve non-incomplete system/SQL errors rather than wrapping them as archive conflicts.
	if !errors.Is(verifyErr, ErrRetainedPricingHistoryIncomplete) {
		return verifyErr
	}

	// State C: raw deleted and retained projection incomplete. Fail closed unless
	// every precondition proves zero historical usage across ready derived tables
	// and live/projection rows.
	ok, reason, err := canBypassIncompleteRetainedHistoryTx(
		ctx,
		tx,
		deletedRuns,
		beforeFullRev,
		targetKeys,
		encodedTargets,
	)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w (%s)", verifyErr, reason)
	}
	return restampActiveRollupRevisionsInPlaceTx(ctx, tx, beforeFullRev, afterFullRev, nowMS)
}

func usageEventsHaveAnyTargetModelTx(ctx context.Context, tx *sql.Tx, encodedTargets string) (bool, error) {
	requestedExpr := usageidentity.SQLEffectiveRequestedModelExpression("e.model", "e.requested_model")
	analyticsExpr := usageidentity.SQLRequestAnalyticsModelExpression("e.model", "e.requested_model")
	billingExpr := fmt.Sprintf("coalesce(nullif(e.resolved_model, ''), %s)", analyticsExpr)
	query := fmt.Sprintf(`select exists (
		select 1
		from usage_events e
		where %s in (select value from json_each(?))
			or %s in (select value from json_each(?))
			or %s in (select value from json_each(?))
		limit 1
	)`, billingExpr, analyticsExpr, requestedExpr)
	var found bool
	if err := tx.QueryRowContext(ctx, query, encodedTargets, encodedTargets, encodedTargets).Scan(&found); err != nil {
		return false, err
	}
	return found, nil
}

func retainedSourceHasAnyTargetModelTx(
	ctx context.Context,
	tx *sql.Tx,
	coverageID int64,
	encodedTargets string,
) (bool, error) {
	foundInRaw, err := usageEventsHaveAnyTargetModelTx(ctx, tx, encodedTargets)
	if err != nil || foundInRaw {
		return foundInRaw, err
	}
	requestedExpr := usageidentity.SQLEffectiveRequestedModelExpression("p.model", "p.requested_model")
	analyticsExpr := usageidentity.SQLRequestAnalyticsModelExpression("p.model", "p.requested_model")
	billingExpr := fmt.Sprintf("coalesce(nullif(p.resolved_model, ''), %s)", analyticsExpr)
	query := fmt.Sprintf(`select exists (
		select 1
		from %s p
		where p.event_id <= ?
			and (
				%s in (select value from json_each(?))
				or %s in (select value from json_each(?))
				or %s in (select value from json_each(?))
			)
			and exists (
				select 1
				from usage_archive_event_refs archived
				where archived.timestamp_ms = p.timestamp_ms
					and archived.raw_event_id = p.event_id
					and archived.raw_deleted_at_ms is not null
					and not exists (
						select 1 from usage_events live where live.event_hash = archived.event_hash
					)
			)
		limit 1
	)`, usageprojection.EventTable, billingExpr, analyticsExpr, requestedExpr)
	var foundInProjection bool
	if err := tx.QueryRowContext(
		ctx,
		query,
		coverageID,
		encodedTargets,
		encodedTargets,
		encodedTargets,
	).Scan(&foundInProjection); err != nil {
		return false, err
	}
	return foundInProjection, nil
}

func canBypassIncompleteRetainedHistoryTx(
	ctx context.Context,
	tx *sql.Tx,
	deletedRuns []string,
	beforeFullRev string,
	targetKeys []string,
	encodedTargets string,
) (bool, string, error) {
	maxDeletedRefEventID, err := maxDeletedArchiveRefEventIDTx(ctx, tx, deletedRuns)
	if err != nil {
		return false, "", err
	}

	// 1. Verify hourly_core readiness, revision, migration state, and coverage.
	var hourlySchemaVersion int
	var hourlyRevision, hourlyStatus string
	var hourlyCoverage int64
	err = tx.QueryRowContext(ctx, `select
		schema_version, structure_revision, status, coverage_event_id
		from usage_hourly_aggregate_state
		where aggregate_name = ?`, usageaggregate.AggregateName).Scan(
		&hourlySchemaVersion,
		&hourlyRevision,
		&hourlyStatus,
		&hourlyCoverage,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "hourly_core state is missing", nil
	}
	if err != nil {
		return false, "", err
	}

	var migStatus string
	var startedAtMS, targetEventID sql.NullInt64
	var aggregateRevision sql.NullString
	err = tx.QueryRowContext(ctx, `select
		m.status, m.started_at_ms, m.target_event_id,
		(select value from settings where key = ?)
		from usage_data_migrations m
		where m.name = ?`,
		usageCacheAccountingAggregateRevisionKey,
		usageCacheAccountingMigrationName,
	).Scan(&migStatus, &startedAtMS, &targetEventID, &aggregateRevision)
	var migration usageaggregate.CacheAccountingMigrationContext
	switch {
	case errors.Is(err, sql.ErrNoRows):
		migration = usageaggregate.CacheAccountingMigrationContext{}
	case err != nil:
		return false, "", err
	default:
		migration = usageaggregate.CacheAccountingMigrationContext{
			Completed:                  migStatus == usageCacheAccountingCompletedStatus,
			PersistedAggregateRevision: aggregateRevision.String,
			StartedAtMS:                startedAtMS.Int64,
			TargetEventID:              targetEventID.Int64,
		}
	}

	if hourlySchemaVersion != usageaggregate.SchemaVersion ||
		hourlyStatus != "ready" ||
		hourlyCoverage < maxDeletedRefEventID ||
		!usageaggregate.IsCurrentStructureRevisionWithMigration(hourlyRevision, migration) {
		return false, "hourly_core does not cover deleted archive history", nil
	}

	// 2. Verify pricing_v1 readiness, revision, and coverage.
	var pricingSchemaVersion int
	var pricingRevision, pricingStatus string
	var pricingCoverage int64
	err = tx.QueryRowContext(ctx, `select
		schema_version, structure_revision, status, coverage_event_id
		from usage_pricing_rollup_state
		where rollup_name = ?`, RollupName).Scan(
		&pricingSchemaVersion,
		&pricingRevision,
		&pricingStatus,
		&pricingCoverage,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "pricing_v1 state is missing", nil
	}
	if err != nil {
		return false, "", err
	}
	if pricingSchemaVersion != SchemaVersion ||
		pricingStatus != "ready" ||
		pricingRevision != beforeFullRev ||
		pricingCoverage < maxDeletedRefEventID {
		return false, "pricing_v1 does not cover deleted archive history", nil
	}

	// 7. Verify stats_v1 readiness, revision, and coverage (stats_v1 reads only
	// usage_events and cannot rebuild deleted rows without raw history).
	var statsVer int
	var statsRevision, statsStatus string
	var statsCoverage int64
	err = tx.QueryRowContext(ctx, `select
		schema_version, structure_revision, status, coverage_event_id
		from usage_monitoring_rollup_state
		where rollup_name = ?`, statsRollupName).Scan(
		&statsVer,
		&statsRevision,
		&statsStatus,
		&statsCoverage,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "stats_v1 state is missing", nil
	}
	if err != nil {
		return false, "", err
	}
	if statsVer != statsSchemaVersion ||
		statsStatus != "ready" ||
		statsRevision != beforeFullRev ||
		statsCoverage < maxDeletedRefEventID {
		return false, "stats_v1 does not cover deleted archive history", nil
	}

	// Conservative closure S = changedKeys ∪ {AnalyticsModel(k) | k in changedKeys}.
	closureSet := make(map[string]struct{}, len(targetKeys)*2)
	for _, key := range targetKeys {
		closureSet[key] = struct{}{}
		closureSet[usageidentity.AnalyticsModel(key)] = struct{}{}
	}
	closureKeys := make([]string, 0, len(closureSet))
	for key := range closureSet {
		closureKeys = append(closureKeys, key)
	}
	sort.Strings(closureKeys)
	encodedClosureBytes, err := json.Marshal(closureKeys)
	if err != nil {
		return false, "", err
	}
	encodedClosure := string(encodedClosureBytes)

	// 3. Check usage_hourly_aggregate_v1 for any match in S.
	var foundInHourlyCore bool
	if err := tx.QueryRowContext(ctx, `select exists (
		select 1
		from usage_hourly_aggregate_v1
		where model in (select value from json_each(?))
			or billing_model in (select value from json_each(?))
		limit 1
	)`, encodedClosure, encodedClosure).Scan(&foundInHourlyCore); err != nil {
		return false, "", err
	}
	if foundInHourlyCore {
		return false, "changed model has historical usage in usage_hourly_aggregate_v1", nil
	}

	// 4. Check pricing_v1 and stats_v1 rollup tables at beforeFullRev for any match in S.
	for _, table := range []string{
		"usage_pricing_hourly_rollups_v1",
		"usage_pricing_account_rollups_v1",
		"usage_monitoring_account_daily_rollups_v1",
		"usage_monitoring_api_key_daily_rollups_v1",
	} {
		var foundInRollup bool
		query := fmt.Sprintf(`select exists (
			select 1
			from %s
			where structure_revision = ?
				and (
					model in (select value from json_each(?))
					or billing_model in (select value from json_each(?))
					or pricing_model in (select value from json_each(?))
				)
			limit 1
		)`, table)
		if err := tx.QueryRowContext(
			ctx,
			query,
			beforeFullRev,
			encodedClosure,
			encodedClosure,
			encodedClosure,
		).Scan(&foundInRollup); err != nil {
			return false, "", err
		}
		if foundInRollup {
			return false, fmt.Sprintf("changed model has historical usage in %s", table), nil
		}
	}

	// 5. Check all live usage_events using exact 3-arm matching.
	foundInLive, err := usageEventsHaveAnyTargetModelTx(ctx, tx, encodedTargets)
	if err != nil {
		return false, "", err
	}
	if foundInLive {
		return false, "changed model has usage in usage_events", nil
	}

	// 6. Check usage_monitoring_event_projection_v1 (if present) using exact 3-arm matching.
	foundInProjection, err := projectionRowsHaveAnyTargetModelTx(ctx, tx, encodedTargets)
	if err != nil {
		return false, "", err
	}
	if foundInProjection {
		return false, "changed model has usage in usage_monitoring_event_projection_v1", nil
	}

	return true, "", nil
}

func maxDeletedArchiveRefEventIDTx(ctx context.Context, tx *sql.Tx, deletedRuns []string) (int64, error) {
	var maxID int64
	for _, runID := range deletedRuns {
		var runMaxID int64
		err := tx.QueryRowContext(ctx, `select raw_event_id
			from usage_archive_event_refs
			where run_id = ? and raw_deleted_at_ms is not null
			order by raw_event_id desc
			limit 1`, runID).Scan(&runMaxID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if runMaxID > maxID {
			maxID = runMaxID
		}
	}
	return maxID, nil
}

func projectionRowsHaveAnyTargetModelTx(ctx context.Context, tx *sql.Tx, encodedTargets string) (bool, error) {
	var tableExists bool
	if err := tx.QueryRowContext(ctx, `select exists (
		select 1 from sqlite_master where type = 'table' and name = ?
	)`, usageprojection.EventTable).Scan(&tableExists); err != nil {
		return false, err
	}
	if !tableExists {
		return false, nil
	}
	requestedExpr := usageidentity.SQLEffectiveRequestedModelExpression("p.model", "p.requested_model")
	analyticsExpr := usageidentity.SQLRequestAnalyticsModelExpression("p.model", "p.requested_model")
	billingExpr := fmt.Sprintf("coalesce(nullif(p.resolved_model, ''), %s)", analyticsExpr)
	query := fmt.Sprintf(`select exists (
		select 1
		from %s p
		where %s in (select value from json_each(?))
			or %s in (select value from json_each(?))
			or %s in (select value from json_each(?))
			or p.analytics_model in (select value from json_each(?))
		limit 1
	)`, usageprojection.EventTable, billingExpr, analyticsExpr, requestedExpr)
	var found bool
	if err := tx.QueryRowContext(
		ctx,
		query,
		encodedTargets,
		encodedTargets,
		encodedTargets,
		encodedTargets,
	).Scan(&found); err != nil {
		return false, err
	}
	return found, nil
}

func restampActiveRollupRevisionsInPlaceTx(
	ctx context.Context,
	tx *sql.Tx,
	beforeFullRev string,
	afterFullRev string,
	nowMS int64,
) error {
	if beforeFullRev == "" || afterFullRev == "" || beforeFullRev == afterFullRev {
		return nil
	}
	if err := restampPricingRollupRevisionInPlaceTx(ctx, tx, beforeFullRev, afterFullRev, nowMS); err != nil {
		return err
	}
	return restampMonitoringStatsRevisionInPlaceTx(ctx, tx, beforeFullRev, afterFullRev, nowMS)
}

func restampPricingRollupRevisionInPlaceTx(
	ctx context.Context,
	tx *sql.Tx,
	beforeFullRev string,
	afterFullRev string,
	nowMS int64,
) error {
	var schemaVersion int
	var status, structureRevision string
	err := tx.QueryRowContext(ctx, `select schema_version, status, structure_revision
		from usage_pricing_rollup_state
		where rollup_name = ?`, RollupName).Scan(&schemaVersion, &status, &structureRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if schemaVersion != SchemaVersion || structureRevision != beforeFullRev || status == "clearing" {
		return nil
	}
	for _, table := range []string{
		"usage_pricing_hourly_rollups_v1",
		"usage_pricing_account_rollups_v1",
	} {
		if _, err := tx.ExecContext(ctx, `delete from `+table+` where structure_revision = ?`, afterFullRev); err != nil {
			return err
		}
		if _, err := tx.ExecContext(
			ctx,
			`update `+table+` set structure_revision = ? where structure_revision = ?`,
			afterFullRev,
			beforeFullRev,
		); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `update usage_pricing_rollup_state
		set structure_revision = ?, updated_at_ms = ?
		where rollup_name = ? and structure_revision = ?`,
		afterFullRev, nowMS, RollupName, beforeFullRev)
	return err
}

func restampMonitoringStatsRevisionInPlaceTx(
	ctx context.Context,
	tx *sql.Tx,
	beforeFullRev string,
	afterFullRev string,
	nowMS int64,
) error {
	var schemaVersion int
	var status, structureRevision string
	err := tx.QueryRowContext(ctx, `select schema_version, status, structure_revision
		from usage_monitoring_rollup_state
		where rollup_name = ?`, statsRollupName).Scan(&schemaVersion, &status, &structureRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if schemaVersion != statsSchemaVersion || structureRevision != beforeFullRev || status == "clearing" {
		return nil
	}
	for _, table := range []string{
		"usage_monitoring_account_daily_rollups_v1",
		"usage_monitoring_api_key_daily_rollups_v1",
	} {
		if _, err := tx.ExecContext(ctx, `delete from `+table+` where structure_revision = ?`, afterFullRev); err != nil {
			return err
		}
		if _, err := tx.ExecContext(
			ctx,
			`update `+table+` set structure_revision = ? where structure_revision = ?`,
			afterFullRev,
			beforeFullRev,
		); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `update usage_monitoring_rollup_state
		set structure_revision = ?, updated_at_ms = ?
		where rollup_name = ? and structure_revision = ?`,
		afterFullRev, nowMS, statsRollupName, beforeFullRev)
	return err
}

func sortedUniqueStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		seen[value] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for value := range seen {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}
