package usagepricing

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usageidentity"
	_ "modernc.org/sqlite"
)

// retainedEventSourceFixture mirrors the production schema pieces the retained
// event sources depend on: the compatible projection state row and its indexes,
// the raw event table and the archive reference timestamp index.
func retainedEventSourceFixture(t *testing.T) (context.Context, *sql.Tx) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	columns := make([]string, 0, len(retainedPricingColumns)+2)
	columns = append(columns, "event_id integer primary key", "account_key text not null")
	for _, column := range retainedPricingColumns {
		columns = append(columns, column+" text")
	}
	rawColumns := make([]string, 0, len(retainedPricingColumns)+2)
	rawColumns = append(rawColumns, "id integer primary key", "event_hash text")
	for _, column := range retainedPricingColumns {
		rawColumns = append(rawColumns, column+" text")
	}
	for _, statement := range []string{
		"create table usage_monitoring_event_projection_v1 (" + strings.Join(columns, ",") + ")",
		"create table usage_events (" + strings.Join(rawColumns, ",") + ")",
		`create index idx_usage_events_event_hash on usage_events(event_hash)`,
		`create index idx_usage_events_timestamp on usage_events(timestamp_ms)`,
		`create table usage_archive_event_refs (
			raw_event_id integer not null,
			timestamp_ms integer not null,
			raw_deleted_at_ms integer,
			event_hash text not null
		)`,
		`create index idx_usage_archive_event_refs_timestamp_deleted
			on usage_archive_event_refs(timestamp_ms, raw_deleted_at_ms)`,
		`create index idx_usage_monitoring_event_projection_timestamp
			on usage_monitoring_event_projection_v1(timestamp_ms desc, event_id desc)`,
		`create index idx_usage_monitoring_event_projection_account_window
			on usage_monitoring_event_projection_v1(account_key, timestamp_ms, event_id)`,
		`create table usage_monitoring_rollup_state (
			rollup_name text primary key,
			schema_version integer not null,
			structure_revision text not null,
			status text not null,
			coverage_event_id integer not null
		)`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`insert into usage_monitoring_rollup_state(
		rollup_name, schema_version, structure_revision, status, coverage_event_id
	) values('projection_v1', 1, ?, 'ready', 100)`,
		usageidentity.MonitoringProjectionStructureRevision()); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return ctx, tx
}

func retainedEventSourcePlan(t *testing.T, ctx context.Context, tx *sql.Tx, query string, args ...any) string {
	t.Helper()
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(details, "\n")
}

func TestRetainedAccountEventSourceUsesProjectionAccountIndex(t *testing.T) {
	ctx, tx := retainedEventSourceFixture(t)
	source, args, err := retainedAccountEventSourceTx(ctx, tx, []string{"account-a", "account-b"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(source, "p.account_key in (?,?)") {
		t.Fatalf("retained account source is not account-scoped: %s", source)
	}

	plan := retainedEventSourcePlan(t, ctx, tx, "explain query plan select id from "+source+" retained", args...)
	if !strings.Contains(plan, "idx_usage_monitoring_event_projection_account_window") {
		t.Fatalf("retained account projection plan does not use account index: %s", plan)
	}
	if !strings.Contains(plan, "idx_usage_archive_event_refs_timestamp_deleted") {
		t.Fatalf("retained account archive check does not use the archive timestamp index: %s", plan)
	}
}

// The hourly source must drive archived projection rows from the archive
// timestamp index instead of scanning every retained archive reference.
func TestRetainedEventSourceUsesArchiveTimestampIndex(t *testing.T) {
	ctx, tx := retainedEventSourceFixture(t)
	source, err := retainedEventSourceTx(ctx, tx)
	if err != nil {
		t.Fatal(err)
	}
	plan := retainedEventSourcePlan(t, ctx, tx,
		"explain query plan select id from "+source+" e where e.timestamp_ms >= ? and e.timestamp_ms < ?",
		int64(1_000), int64(2_000))
	if strings.Contains(plan, "SCAN archived") {
		t.Fatalf("retained event source scans every archive reference: %s", plan)
	}
	if !strings.Contains(plan, "idx_usage_archive_event_refs_timestamp_deleted") {
		t.Fatalf("retained event source does not use the archive timestamp index: %s", plan)
	}
}

func TestRetainedPricingRebuildQueriesUseIndexesWithoutFullScans(t *testing.T) {
	db, err := sqliterepo.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `pragma foreign_keys = off`); err != nil {
		t.Fatalf("disable foreign keys: %v", err)
	}
	if _, err := db.ExecContext(ctx, `update usage_monitoring_rollup_state
		set schema_version = 1, structure_revision = ?, status = 'ready', coverage_event_id = 100
		where rollup_name = 'projection_v1'`,
		usageidentity.MonitoringProjectionStructureRevision()); err != nil {
		t.Fatalf("update projection state: %v", err)
	}
	if _, err := db.ExecContext(ctx, `insert into usage_archive_event_refs (
		event_hash, run_id, segment_sequence, raw_event_id, timestamp_ms, archived_at_ms, raw_deleted_at_ms
	) values ('h-1', 'run-1', 1, 1, 1000, 2000, 3000)`); err != nil {
		t.Fatalf("seed archive ref: %v", err)
	}

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })

	runsPlan := retainedEventSourcePlan(t, ctx, tx, `explain query plan
		with recursive runs(run_id) as (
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
	if strings.Contains(runsPlan, "SCAN usage_archive_event_refs") || strings.Contains(runsPlan, "SCAN archived") {
		t.Fatalf("deletedArchivedRunsTx must not scan usage_archive_event_refs: %s", runsPlan)
	}
	if !strings.Contains(runsPlan, "idx_usage_archive_event_refs_run_deleted") {
		t.Fatalf("deletedArchivedRunsTx does not use idx_usage_archive_event_refs_run_deleted: %s", runsPlan)
	}

	windowPlan := retainedEventSourcePlan(t, ctx, tx, `explain query plan
		select exists (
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
		)`, "run-1", int64(0), int64(1000), int64(100))
	if strings.Contains(windowPlan, "SCAN archived") || strings.Contains(windowPlan, "SCAN p") {
		t.Fatalf("per-batch window verification must not full-scan archive or projection: %s", windowPlan)
	}

	batchSourceSQL, batchSourceArgs := retainedPricingRebuildBatchSource(0, 1000, 100)
	batchCTEQuery := "explain query plan " + bandedEventsFromSourceCTE("1 = 1", batchSourceSQL) +
		" select count(*) from banded_events"
	batchPlan := retainedEventSourcePlan(t, ctx, tx, batchCTEQuery, batchSourceArgs...)
	if strings.Contains(batchPlan, "SCAN archived") ||
		strings.Contains(batchPlan, "SCAN p") ||
		strings.Contains(batchPlan, "SCAN usage_events") {
		t.Fatalf("bounded pricing rebuild batch CTE must use indexed range scans: %s", batchPlan)
	}
	if !strings.Contains(batchPlan, "SEARCH p USING INTEGER PRIMARY KEY") {
		t.Fatalf("bounded pricing rebuild batch CTE does not range-scan projection PK: %s", batchPlan)
	}
	if !strings.Contains(batchPlan, "idx_usage_archive_event_refs_timestamp_deleted") {
		t.Fatalf("bounded pricing rebuild batch CTE does not use archive timestamp index: %s", batchPlan)
	}
}

func TestRetainedPricingRebuildSourceEnforcesTimestampCoverageAndRawFirstDedupe(t *testing.T) {
	db, err := sqliterepo.Open(filepath.Join(t.TempDir(), "usage.sqlite"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `pragma foreign_keys = off`); err != nil {
		t.Fatalf("disable foreign keys: %v", err)
	}
	if _, err := db.ExecContext(ctx, `update usage_monitoring_rollup_state
		set schema_version = 1, structure_revision = ?, status = 'ready', coverage_event_id = 10
		where rollup_name = 'projection_v1'`,
		usageidentity.MonitoringProjectionStructureRevision()); err != nil {
		t.Fatalf("update projection state: %v", err)
	}

	insertProjectionRow := func(eventID, timestampMS int64) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `insert into usage_monitoring_event_projection_v1 (
			event_id, timestamp_ms, search_text, account_key, provider, executor_type,
			model, requested_model, analytics_model, resolved_model, auth_index, source,
			source_hash, api_key_hash, account_snapshot, auth_label_snapshot,
			auth_file_snapshot, auth_provider_snapshot, auth_account_id_snapshot,
			auth_project_id_snapshot, reasoning_effort, service_tier, failed,
			input_tokens, output_tokens, reasoning_tokens, cached_tokens, cache_tokens,
			cache_read_tokens, cache_creation_tokens, normalized_total_input_tokens, total_tokens,
			header_quota_plan_type, header_error_kind, header_error_code, header_trace_id, updated_at_ms
		) values (?, ?, '', 'acc', 'openai', '', 'gpt-4', 'gpt-4', 'gpt-4', 'gpt-4', 'a1', '', '', '',
			'acc', '', 'a.json', 'openai', '', '', '', '', 0, 10, 5, 0, 0, 0, 0, 0, 10, 15, '', '', '', '', ?)`,
			eventID, timestampMS, timestampMS); err != nil {
			t.Fatalf("insert projection row %d: %v", eventID, err)
		}
	}

	// Insert a deleted archive ref whose projection row has a mismatched timestamp.
	insertProjectionRow(1, 9999)
	if _, err := db.ExecContext(ctx, `insert into usage_archive_event_refs (
		event_hash, run_id, segment_sequence, raw_event_id, timestamp_ms, archived_at_ms, raw_deleted_at_ms
	) values ('h-mismatch', 'run-1', 1, 1, 1000, 2000, 3000)`); err != nil {
		t.Fatalf("insert archive ref: %v", err)
	}

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	if err := VerifyRetainedPricingRebuildSourceTx(ctx, tx); !errors.Is(err, ErrRetainedPricingHistoryIncomplete) {
		t.Fatalf("VerifyRetainedPricingRebuildSourceTx on timestamp mismatch = %v, want ErrRetainedPricingHistoryIncomplete", err)
	}
	// Even querying the batch source directly must exclude the timestamp-mismatched projection row.
	batchSQL, batchArgs := retainedPricingRebuildBatchSource(0, 10, 10)
	var mismatchedCount int
	if err := tx.QueryRowContext(ctx, "select count(*) from "+batchSQL+" e", batchArgs...).Scan(&mismatchedCount); err != nil {
		t.Fatalf("count batch source with mismatched timestamp: %v", err)
	}
	if mismatchedCount != 0 {
		t.Fatalf("batch source emitted %d rows for mismatched timestamp, want 0", mismatchedCount)
	}
	_ = tx.Rollback()

	// Fix timestamp_ms to match, add a second projection row beyond coverage_event_id (event_id=11),
	// and re-import h-mismatch into live usage_events to verify coverage cap + raw-first dedupe.
	if _, err := db.ExecContext(ctx, `update usage_monitoring_event_projection_v1 set timestamp_ms = 1000 where event_id = 1`); err != nil {
		t.Fatalf("fix timestamp: %v", err)
	}
	insertProjectionRow(11, 2000)
	if _, err := db.ExecContext(ctx, `insert into usage_archive_event_refs (
		event_hash, run_id, segment_sequence, raw_event_id, timestamp_ms, archived_at_ms, raw_deleted_at_ms
	) values ('h-over', 'run-1', 1, 11, 2000, 2500, 3000)`); err != nil {
		t.Fatalf("insert beyond-coverage archive ref: %v", err)
	}
	if _, err := db.ExecContext(ctx, `insert into usage_events (
		id, event_hash, timestamp_ms, timestamp, model, resolved_model, endpoint, method, path,
		input_tokens, output_tokens, total_tokens, created_at_ms
	) values (20, 'h-mismatch', 1000, '1970-01-01T00:00:01Z', 'gpt-4', 'gpt-4', 'POST /v1', 'POST', '/v1', 10, 5, 15, 1000)`); err != nil {
		t.Fatalf("re-import live event: %v", err)
	}

	tx2, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin tx2: %v", err)
	}
	defer func() { _ = tx2.Rollback() }()
	if err := VerifyRetainedPricingRebuildSourceTx(ctx, tx2); !errors.Is(err, ErrRetainedPricingHistoryIncomplete) {
		t.Fatalf("VerifyRetainedPricingRebuildSourceTx with raw_event_id > coverage = %v, want ErrRetainedPricingHistoryIncomplete", err)
	}
	// Batch source with coverage=10 must exclude event_id=11 (beyond coverage) and deduplicate event_id=1 (present live as id=20).
	batchSQL2, batchArgs2 := retainedPricingRebuildBatchSource(0, 20, 10)
	rows, err := tx2.QueryContext(ctx, "select id from "+batchSQL2+" e order by id", batchArgs2...)
	if err != nil {
		t.Fatalf("query batch source: %v", err)
	}
	defer rows.Close()
	var gotIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan id: %v", err)
		}
		gotIDs = append(gotIDs, id)
	}
	if len(gotIDs) != 1 || gotIDs[0] != 20 {
		t.Fatalf("batch source IDs = %v, want [20] (live authoritative, beyond-coverage excluded)", gotIDs)
	}
}
