package usagepricing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usageprojection"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usageidentity"
)

var retainedPricingColumns = []string{
	"timestamp_ms", "model", "requested_model", "resolved_model", "service_tier", "failed",
	"input_tokens", "output_tokens", "reasoning_tokens", "cached_tokens", "cache_tokens",
	"cache_read_tokens", "cache_creation_tokens", "normalized_total_input_tokens", "total_tokens", "latency_ms",
	"provider", "auth_index", "source", "source_hash", "account_snapshot", "auth_label_snapshot",
	"auth_file_snapshot", "auth_provider_snapshot", "auth_project_id_snapshot", "auth_account_id_snapshot",
}

var ErrRetainedPricingHistoryIncomplete = errors.New("retained pricing history is incomplete")

// LoadHourlyRowsFromEventsTx bypasses a deficient pricing cache without writing
// to it. Intact raw events are authoritative; the compatible retained projection
// contributes only archive-deleted events up to its watermark.
// The caller must compare the result with the permanent core snapshot before
// treating it as complete. A projection watermark alone is not proof of data.
func (r *repository) LoadHourlyRowsFromEventsTx(ctx context.Context, tx *sql.Tx, filter HourlyFilter) ([]HourlyRow, error) {
	source, err := retainedEventSourceTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	query, args := hourlyStatementFromEvents(filter, filter.FromMS, filter.ToMS, 0, false, source)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	grouped := map[hourlyKey]*HourlyRow{}
	if err := scanAndMergeHourlyRows(rows, grouped); err != nil {
		return nil, err
	}
	return sortedHourlyRows(grouped), nil
}

// LoadAccountRowsFromEventsTx uses the same retained event source and exact
// pricing bands as hourly recovery. The retained projection arm is scoped by
// account_key before entering the pricing CTE so degraded account-history reads
// can use the projection's account index instead of scanning retained history.
// The caller must verify core coverage.
func (r *repository) LoadAccountRowsFromEventsTx(ctx context.Context, tx *sql.Tx, accountKeys []string) ([]AccountRow, error) {
	keys := normalizeValues(accountKeys)
	if len(keys) == 0 {
		return []AccountRow{}, nil
	}
	source, sourceArgs, err := retainedAccountEventSourceTx(ctx, tx, keys)
	if err != nil {
		return nil, err
	}
	grouped := map[accountKey]*AccountRow{}
	if err := mergeAccountRowsFromSourceArgs(ctx, tx, 0, keys, grouped, source, sourceArgs); err != nil {
		return nil, err
	}
	return sortedAccountRows(grouped), nil
}

// VerifyRetainedPricingRebuildSourceTx proves that every raw event removed by
// the supported archive flow is still available from the compatible monitoring
// projection with matching timestamps. Structural model-price mutations call
// this before commit so an unrecoverable pricing revision can never become
// active.
func VerifyRetainedPricingRebuildSourceTx(ctx context.Context, tx *sql.Tx) error {
	deletedRuns, err := deletedArchivedRunsTx(ctx, tx)
	if err != nil || len(deletedRuns) == 0 {
		return err
	}
	_, err = verifyRetainedPricingRebuildSourceForRunsTx(ctx, tx, deletedRuns)
	return err
}

func verifyRetainedPricingRebuildSourceForRunsTx(ctx context.Context, tx *sql.Tx, deletedRuns []string) (int64, error) {
	coverageID, err := validateRetainedProjectionCoverageTx(ctx, tx)
	if err != nil {
		return 0, err
	}
	if err := verifyRetainedPricingRebuildRunsTx(ctx, tx, deletedRuns, coverageID); err != nil {
		return 0, err
	}
	return coverageID, nil
}

// retainedPricingRebuildBatchSource pushes the narrow batch ID range directly
// into both UNION ALL arms so SQLite uses primary-key range scans on
// usage_events and usage_monitoring_event_projection_v1 even inside CTEs.
func retainedPricingRebuildBatchSource(afterID, throughID, coverageID int64) (string, []any) {
	projectionUpper := throughID
	if coverageID < projectionUpper {
		projectionUpper = coverageID
	}
	source := fmt.Sprintf(`(select e.id, e.%s from usage_events e
		where e.id > ? and e.id <= ?
		union all
		select p.event_id as id, p.%s
		from %s p
		where p.event_id > ? and p.event_id <= ?
			and exists (
				select 1 from usage_archive_event_refs archived
				where archived.timestamp_ms = p.timestamp_ms
					and archived.raw_event_id = p.event_id
					and archived.raw_deleted_at_ms is not null
					and not exists (
						select 1 from usage_events live where live.event_hash = archived.event_hash
					)
			))`,
		strings.Join(retainedPricingColumns, ", e."),
		strings.Join(retainedPricingColumns, ", p."),
		usageprojection.EventTable,
	)
	return source, []any{afterID, throughID, afterID, projectionUpper}
}

// deletedArchivedRunsTx discovers archive run IDs that have at least one
// deleted raw event via a loose index scan over (run_id, raw_event_id) and
// (run_id, raw_deleted_at_ms, raw_event_id), avoiding full-table scans when
// archive refs are empty or not yet deleted.
func deletedArchivedRunsTx(ctx context.Context, tx *sql.Tx) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `with recursive runs(run_id) as (
		select min(run_id) from usage_archive_event_refs
		union all
		select (select min(run_id) from usage_archive_event_refs where run_id > runs.run_id)
		from runs
		where run_id is not null
	)
	select run_id from runs
	where run_id is not null
		and exists (
			select 1 from usage_archive_event_refs archived
			where archived.run_id = runs.run_id
				and archived.raw_deleted_at_ms is not null
		)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []string
	for rows.Next() {
		var runID string
		if err := rows.Scan(&runID); err != nil {
			return nil, err
		}
		runs = append(runs, runID)
	}
	return runs, rows.Err()
}

func hasDeletedArchivedRawEventsTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	var hasDeleted bool
	err := tx.QueryRowContext(ctx, `with recursive runs(run_id) as (
		select min(run_id) from usage_archive_event_refs
		union all
		select (select min(run_id) from usage_archive_event_refs where run_id > runs.run_id)
		from runs
		where run_id is not null
	)
	select exists (
		select 1 from runs
		where run_id is not null
			and exists (
				select 1 from usage_archive_event_refs archived
				where archived.run_id = runs.run_id
					and archived.raw_deleted_at_ms is not null
			)
	)`).Scan(&hasDeleted)
	return hasDeleted, err
}

func validateRetainedProjectionCoverageTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	var schemaVersion int
	var revision, status string
	var coverageID int64
	if err := tx.QueryRowContext(ctx, `select schema_version, structure_revision, status, coverage_event_id
		from usage_monitoring_rollup_state where rollup_name = 'projection_v1'`).Scan(
		&schemaVersion, &revision, &status, &coverageID,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("%w: retained usage projection state is unavailable", ErrRetainedPricingHistoryIncomplete)
		}
		return 0, err
	}
	if schemaVersion != 1 ||
		revision != usageidentity.MonitoringProjectionStructureRevision() ||
		status == "clearing" {
		return 0, fmt.Errorf("%w: retained usage projection is incompatible or rebuilding", ErrRetainedPricingHistoryIncomplete)
	}
	return coverageID, nil
}

func verifyRetainedPricingRebuildRunsTx(ctx context.Context, tx *sql.Tx, deletedRuns []string, coverageID int64) error {
	for _, runID := range deletedRuns {
		var incomplete bool
		if err := tx.QueryRowContext(ctx, `select exists (
			select 1
			from usage_archive_event_refs archived
			left join usage_monitoring_event_projection_v1 p
				on p.event_id = archived.raw_event_id
			where archived.run_id = ?
				and archived.raw_deleted_at_ms is not null
				and case
					when archived.raw_event_id > ?
						or p.event_id is null
						or p.timestamp_ms is null
						or p.timestamp_ms <> archived.timestamp_ms
					then not exists (
						select 1 from usage_events live where live.event_hash = archived.event_hash
					)
					else 0
				end
		)`, runID, coverageID).Scan(&incomplete); err != nil {
			return err
		}
		if incomplete {
			return fmt.Errorf("%w: retained usage projection is missing or mismatched for a deleted pricing event", ErrRetainedPricingHistoryIncomplete)
		}
	}
	return nil
}

func verifyRetainedPricingRebuildWindowTx(ctx context.Context, tx *sql.Tx, deletedRuns []string, coverageID, afterID, throughID int64) error {
	if throughID <= afterID {
		return nil
	}
	for _, runID := range deletedRuns {
		var incomplete bool
		if err := tx.QueryRowContext(ctx, `select exists (
			select 1
			from usage_archive_event_refs archived
			left join usage_monitoring_event_projection_v1 p
				on p.event_id = archived.raw_event_id
			where archived.run_id = ?
				and archived.raw_event_id > ?
				and archived.raw_event_id <= ?
				and archived.raw_deleted_at_ms is not null
				and case
					when archived.raw_event_id > ?
						or p.event_id is null
						or p.timestamp_ms is null
						or p.timestamp_ms <> archived.timestamp_ms
					then not exists (
						select 1 from usage_events live where live.event_hash = archived.event_hash
					)
					else 0
				end
		)`, runID, afterID, throughID, coverageID).Scan(&incomplete); err != nil {
			return err
		}
		if incomplete {
			return fmt.Errorf("%w: retained usage projection is missing or mismatched for a deleted pricing event", ErrRetainedPricingHistoryIncomplete)
		}
	}
	return nil
}

func latestRetainedEventIDTx(ctx context.Context, tx *sql.Tx, deletedRuns []string) (int64, error) {
	maxID, err := latestEventID(ctx, tx)
	if err != nil {
		return 0, err
	}
	for _, runID := range deletedRuns {
		var runMaxID int64
		err := tx.QueryRowContext(ctx, `select archived.raw_event_id
			from usage_archive_event_refs archived
			where archived.run_id = ?
				and archived.raw_event_id > ?
				and archived.raw_deleted_at_ms is not null
				and not exists (
					select 1 from usage_events live where live.event_hash = archived.event_hash
				)
			order by archived.raw_event_id desc
			limit 1`, runID, maxID).Scan(&runMaxID)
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

func retainedRebuildBatchIDsTx(ctx context.Context, tx *sql.Tx, deletedRuns []string, afterID, targetEventID int64, limit int) ([]int64, bool, error) {
	if targetEventID <= afterID || limit <= 0 {
		return []int64{}, false, nil
	}
	liveIDs, err := liveEventIDsThrough(ctx, tx, afterID, targetEventID, limit)
	if err != nil {
		return nil, false, err
	}
	archivedUpper := targetEventID
	if len(liveIDs) == limit {
		archivedUpper = liveIDs[limit-1]
	}

	var archivedIDs []int64
	for _, runID := range deletedRuns {
		if archivedUpper <= afterID {
			break
		}
		rows, err := tx.QueryContext(ctx, `select archived.raw_event_id
			from usage_archive_event_refs archived
			where archived.run_id = ?
				and archived.raw_event_id > ?
				and archived.raw_event_id <= ?
				and archived.raw_deleted_at_ms is not null
				and not exists (
					select 1 from usage_events live where live.event_hash = archived.event_hash
				)
			order by archived.raw_event_id
			limit ?`, runID, afterID, archivedUpper, limit)
		if err != nil {
			return nil, false, err
		}
		var runIDs []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, false, err
			}
			runIDs = append(runIDs, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, false, err
		}
		rows.Close()
		if len(runIDs) == 0 {
			continue
		}
		archivedIDs = mergeUniqueSortedIDs(archivedIDs, runIDs, limit)
		combined := mergeUniqueSortedIDs(liveIDs, archivedIDs, limit)
		if len(combined) == limit && combined[limit-1] < archivedUpper {
			archivedUpper = combined[limit-1]
		}
	}

	ids := mergeUniqueSortedIDs(liveIDs, archivedIDs, limit)
	if len(ids) == 0 {
		return ids, false, nil
	}
	lastID := ids[len(ids)-1]
	hasArchived := len(archivedIDs) > 0 && archivedIDs[0] <= lastID
	return ids, hasArchived, nil
}

func mergeUniqueSortedIDs(a, b []int64, limit int) []int64 {
	if limit <= 0 || (len(a) == 0 && len(b) == 0) {
		return []int64{}
	}
	out := make([]int64, 0, min(len(a)+len(b), limit))
	i, j := 0, 0
	for len(out) < limit && (i < len(a) || j < len(b)) {
		var next int64
		switch {
		case i >= len(a):
			next = b[j]
			j++
		case j >= len(b):
			next = a[i]
			i++
		case a[i] < b[j]:
			next = a[i]
			i++
		case b[j] < a[i]:
			next = b[j]
			j++
		default:
			next = a[i]
			i++
			j++
		}
		if len(out) == 0 || out[len(out)-1] != next {
			out = append(out, next)
		}
	}
	return out
}

// retainedEventSourceTx prefers the original raw event whenever it still exists.
// Only genuinely deleted archive records may use a compatible retained projection.
// This avoids losing an intact raw event when its projection is missing or stale.
func retainedEventSourceTx(ctx context.Context, tx *sql.Tx) (string, error) {
	coverageID, compatible, err := retainedProjectionCoverageTx(ctx, tx)
	if err != nil {
		return "", err
	}
	if !compatible || coverageID <= 0 {
		return "usage_events", nil
	}
	return fmt.Sprintf(`(select e.id, e.%s from usage_events e
		union all
		select p.event_id as id, p.%s
		from usage_archive_event_refs archived
		join %s p on p.event_id = archived.raw_event_id
			and archived.timestamp_ms = p.timestamp_ms
		where archived.raw_deleted_at_ms is not null
			and p.event_id <= %d
			and not exists (
				select 1 from usage_events live where live.event_hash = archived.event_hash
			))`,
		strings.Join(retainedPricingColumns, ", e."),
		strings.Join(retainedPricingColumns, ", p."), usageprojection.EventTable, coverageID,
	), nil
}

func retainedAccountEventSourceTx(ctx context.Context, tx *sql.Tx, accountKeys []string) (string, []any, error) {
	coverageID, compatible, err := retainedProjectionCoverageTx(ctx, tx)
	if err != nil {
		return "", nil, err
	}
	if !compatible || coverageID <= 0 {
		return "usage_events", nil, nil
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", len(accountKeys)), ",")
	args := make([]any, 0, len(accountKeys))
	for _, key := range accountKeys {
		args = append(args, key)
	}
	// Drive archived candidates from the account index. The archive timestamp
	// index verifies actual deletion without scanning every archived credential.
	return fmt.Sprintf(`(select e.id, e.%s from usage_events e
		union all
		select p.event_id as id, p.%s
		from %s p
		where p.account_key in (%s)
			and p.event_id <= %d
			and exists (
				select 1 from usage_archive_event_refs archived
				where archived.timestamp_ms = p.timestamp_ms
					and archived.raw_event_id = p.event_id
					and archived.raw_deleted_at_ms is not null
					and not exists (
						select 1 from usage_events live where live.event_hash = archived.event_hash
					)
			))`,
		strings.Join(retainedPricingColumns, ", e."),
		strings.Join(retainedPricingColumns, ", p."), usageprojection.EventTable, placeholders, coverageID,
	), args, nil
}

func retainedProjectionCoverageTx(ctx context.Context, tx *sql.Tx) (int64, bool, error) {
	var schemaVersion int
	var revision, status string
	var coverageID int64
	err := tx.QueryRowContext(ctx, `select schema_version, structure_revision, status, coverage_event_id
		from usage_monitoring_rollup_state where rollup_name = 'projection_v1'`).Scan(
		&schemaVersion, &revision, &status, &coverageID,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}
		return 0, false, err
	}
	compatible := schemaVersion == 1 &&
		revision == usageidentity.MonitoringProjectionStructureRevision() &&
		status != "clearing"
	return coverageID, compatible, nil
}
