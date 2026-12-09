package usageevent

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
)

// Keep the pre-optimization window query as a measured reference, not a second
// production path. Both candidates use the same driver and read transaction.
const windowLatencySummarySQL = `with samples(kind, value) as (
	select 'latency', latency_ms from usage_events %s and latency_ms > 0
	union all
	select 'ttft', ttft_ms from usage_events %s and ttft_ms > 0
), ranked as (
	select kind, value,
		row_number() over (partition by kind order by value) as sample_number,
		count(*) over (partition by kind) as sample_count
	from samples
)
select kind, value from ranked
where sample_number = ((sample_count * 95) + 99) / 100`

const offsetLatencySummarySQL = `with samples as materialized (
	select latency_ms, ttft_ms from usage_events %s
)
select 'latency', (
	select latency_ms from samples where latency_ms > 0
	order by latency_ms limit 1 offset (
		select max(0, ((count(*) * 95) + 99) / 100 - 1) from samples where latency_ms > 0
	)
)
union all
select 'ttft', (
	select ttft_ms from samples where ttft_ms > 0
	order by ttft_ms limit 1 offset (
		select max(0, ((count(*) * 95) + 99) / 100 - 1) from samples where ttft_ms > 0
	)
)`

func measuredLatencySummary(ctx context.Context, db *sql.DB, filter AnalyticsFilter, window bool) (LatencySummary, error) {
	where, args := analyticsWhere(filter)
	query := fmt.Sprintf(offsetLatencySummarySQL, where)
	if window {
		query = fmt.Sprintf(windowLatencySummarySQL, where, where)
		args = append(append([]any{}, args...), args...)
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return LatencySummary{}, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return LatencySummary{}, err
	}
	defer rows.Close()
	var summary LatencySummary
	for rows.Next() {
		var kind string
		var value sql.NullFloat64
		if err := rows.Scan(&kind, &value); err != nil {
			return LatencySummary{}, err
		}
		if kind == "latency" {
			summary.P95LatencyMS = value
		} else {
			summary.P95TTFTMS = value
		}
	}
	if err := rows.Err(); err != nil {
		return LatencySummary{}, err
	}
	return summary, tx.Commit()
}

func oldActiveDays(ctx context.Context, db *sql.DB, filter AnalyticsFilter, location *time.Location) (int64, error) {
	if location == nil {
		location = time.UTC
	}
	where, args := analyticsWhere(filter)
	rows, err := db.QueryContext(ctx, `select timestamp_ms from usage_events `+where, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	days := map[string]struct{}{}
	for rows.Next() {
		var timestamp int64
		if err := rows.Scan(&timestamp); err != nil {
			return 0, err
		}
		days[time.UnixMilli(timestamp).In(location).Format("2006-01-02")] = struct{}{}
	}
	return int64(len(days)), rows.Err()
}

func summaryPerformanceDB(tb testing.TB, count int) *sql.DB {
	tb.Helper()
	db, err := sqliterepo.Open(filepath.Join(tb.TempDir(), "summary.sqlite"))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	// Explicitly install the production covering index so the experiment does
	// not depend on asynchronous derived startup maintenance.
	if _, err := db.Exec(latencyCoverDDL); err != nil {
		tb.Fatal(err)
	}
	if count == 0 {
		return db
	}
	_, err = db.Exec(`with recursive ids(i) as (
	select 0 union all select i+1 from ids where i+1 < ?
)
insert into usage_events(event_hash, timestamp_ms, timestamp, model, requested_model,
	source_hash, auth_index, source, endpoint, input_tokens, output_tokens, total_tokens,
	latency_ms, ttft_ms, failed, raw_json, created_at_ms)
select printf('%064x',i+1), ? + ((i*7919) % ?) * 86400000 / ?,
	printf('task-%04d',i%700), 'model-'||(i%4), '',
	'source-'||(i%3), 'auth-'||(i%5), 'synthetic', '/v1/responses', 1000, 200, 1200,
	case when i%17=0 then null when i%19=0 then 0 when i%31=0 then -1 else 50+(i*37)%20000 end,
	case when i%23=0 then null when i%29=0 then 0 when i%37=0 then -1 else 10+(i*13)%5000 end,
	i%20=0, '{"synthetic":true}', 1 from ids`, count, latencyPerfBase, count, count)
	if err != nil {
		tb.Fatal(err)
	}
	return db
}

func summaryPerformanceFilters() []struct {
	name   string
	filter AnalyticsFilter
} {
	base := AnalyticsFilter{FromMS: latencyPerfBase, ToMS: latencyPerfBase + latencyPerfDay, IncludeFailed: true}
	model := base
	model.Models = []string{"model-1"}
	success := base
	success.IncludeFailed = false
	return []struct {
		name   string
		filter AnalyticsFilter
	}{{"24h_all", base}, {"24h_model", model}, {"24h_success", success}}
}

func BenchmarkSummaryQueries(b *testing.B) {
	ctx := context.Background()
	for _, count := range []int{50000, 200000} {
		b.Run(fmt.Sprintf("rows_%d", count), func(b *testing.B) {
			db := summaryPerformanceDB(b, count)
			repo := New(db)
			for _, scenario := range summaryPerformanceFilters() {
				b.Run(scenario.name, func(b *testing.B) {
					for _, name := range []string{"TaskBuckets", "TaskSummary", "ActiveDaysGo", "ActiveDaysSQL", "P95Window", "P95Offset"} {
						b.Run(name, func(b *testing.B) {
							b.ReportAllocs()
							for b.Loop() {
								var err error
								switch name {
								case "TaskBuckets":
									_, err = repo.TaskBucketsWithFilter(ctx, scenario.filter)
								case "TaskSummary":
									_, err = repo.SummarizeTaskBucketsWithFilter(ctx, scenario.filter)
								case "ActiveDaysGo":
									_, err = oldActiveDays(ctx, db, scenario.filter, time.UTC)
								case "ActiveDaysSQL":
									_, err = repo.ActiveDaysWithFilter(ctx, scenario.filter, time.UTC)
								case "P95Window":
									_, err = measuredLatencySummary(ctx, db, scenario.filter, true)
								case "P95Offset":
									_, err = measuredLatencySummary(ctx, db, scenario.filter, false)
								}
								if err != nil {
									b.Fatal(err)
								}
							}
						})
					}
				})
			}
		})
	}
}

func TestSummaryQueryPlans(t *testing.T) {
	if latencyPerfSQL(t, "LatencySummaryWithFilter") != offsetLatencySummarySQL {
		t.Fatal("measured OFFSET query must match the production SQL")
	}
	db := summaryPerformanceDB(t, 50000)
	var version string
	if err := db.QueryRow(`select sqlite_version()`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	t.Logf("SQLite %s", version)
	for _, scenario := range summaryPerformanceFilters() {
		where, args := analyticsWhere(scenario.filter)
		for _, window := range []bool{true, false} {
			query := fmt.Sprintf(offsetLatencySummarySQL, where)
			queryArgs := args
			name := "offset"
			if window {
				query = fmt.Sprintf(windowLatencySummarySQL, where, where)
				queryArgs = append(append([]any{}, args...), args...)
				name = "window"
			}
			plan := strings.Join(latencyPerfPlan(t, db, query, queryArgs), "\n")
			t.Logf("%s/%s:\n%s", scenario.name, name, plan)
		}
		query, queryArgs, ok := activeDaysSQL(scenario.filter, time.UTC)
		if !ok {
			t.Fatal("UTC must use SQL day counting")
		}
		plan := strings.Join(latencyPerfPlan(t, db, query, queryArgs), "\n")
		t.Logf("%s/active-days:\n%s", scenario.name, plan)
		if scenario.name == "24h_all" && !strings.Contains(plan, "USING COVERING INDEX") {
			t.Fatalf("unfiltered active days must use a covering scan: %s", plan)
		}
	}
}
