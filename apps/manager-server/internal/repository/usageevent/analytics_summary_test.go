package usageevent

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"testing"
	"time"

	sqliterepo "github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/sqlite"
)

func TestTaskBucketSummaryMatchesLatest500Buckets(t *testing.T) {
	db := summaryPerformanceDB(t, 0)
	ctx := context.Background()
	_, err := db.Exec(`with recursive ids(i) as (select 0 union all select i+1 from ids where i<1239)
insert into usage_events(event_hash,timestamp_ms,timestamp,model,source_hash,auth_index,failed,created_at_ms)
select printf('%064x',i+1), ? + (i/2)*1000 + i%2, printf('task-%04d',619-i/2),
	'model-'||(i%2), 'source', 'auth', case when i/2<120 then 1 when i%11=0 then 2 else 0 end, 1 from ids`, latencyPerfBase)
	if err != nil {
		t.Fatal(err)
	}
	// These collapse in the string key but remain separate SQL groups because
	// the original GROUP BY also retains nullable source_hash/auth_index.
	_, err = db.Exec(`insert into usage_events(event_hash,timestamp_ms,timestamp,model,source_hash,auth_index,failed,created_at_ms)
values ('null-group',?+620000,'','model-1',null,null,1,1),
('empty-group',?+620000,'','model-1','','',0,1)`, latencyPerfBase, latencyPerfBase)
	if err != nil {
		t.Fatal(err)
	}
	base := AnalyticsFilter{FromMS: latencyPerfBase, ToMS: latencyPerfBase + latencyPerfDay, IncludeFailed: true}
	filters := []AnalyticsFilter{base, base, base, base, base, base, base}
	filters[1].Models = []string{"model-1"}
	filters[2].IncludeFailed = false
	filters[3].FailedOnly = true
	filters[4].SearchQuery = "source"
	filters[5].FromMS = latencyPerfBase + 400000
	filters[6].Models = []string{"missing"}
	repo := New(db)
	for i, filter := range filters {
		buckets, err := repo.TaskBucketsWithFilter(ctx, filter)
		if err != nil {
			t.Fatal(err)
		}
		want := TaskBucketSummary{ApproxTasks: int64(len(buckets))}
		for _, bucket := range buckets {
			if bucket.Failure > 0 {
				want.ApproxTaskFailures++
			}
		}
		got, err := repo.SummarizeTaskBucketsWithFilter(ctx, filter)
		if err != nil || got != want {
			t.Fatalf("filter %d: summary=%+v err=%v want=%+v", i, got, err, want)
		}
		if i == 0 && (got.ApproxTasks != 500 || got.ApproxTaskFailures != 1) {
			t.Fatalf("latest 500 must exclude old failures and ignore failed=2: %+v", got)
		}
	}
}

func TestActiveDaysSQLMatchesCalendarBoundaries(t *testing.T) {
	for _, offset := range []int{0, -480, 480, 345, -1} {
		t.Run(fmt.Sprint(offset), func(t *testing.T) {
			location := time.FixedZone("test", offset*60)
			db := summaryPerformanceDB(t, 0)
			var stamps []int64
			for _, midnight := range []int64{-2 * latencyPerfDay, -latencyPerfDay, 0, latencyPerfDay, 2 * latencyPerfDay} {
				for _, delta := range []int64{-1, 0, 1} {
					stamps = append(stamps, midnight-int64(offset)*60000+delta)
				}
			}
			seedDayTimestamps(t, db, stamps)
			filter := AnalyticsFilter{FromMS: -4 * latencyPerfDay, ToMS: 4 * latencyPerfDay, IncludeFailed: true}
			assertActiveDaysParity(t, db, filter, location, true)
			filter.FromMS = stamps[3]
			filter.ToMS = stamps[len(stamps)-2]
			assertActiveDaysParity(t, db, filter, location, true)
			filter.Models = []string{"model-1"}
			assertActiveDaysParity(t, db, filter, location, true)
			filter.IncludeFailed = false
			assertActiveDaysParity(t, db, filter, location, true)
		})
	}
	db := summaryPerformanceDB(t, 0)
	seedDayTimestamps(t, db, []int64{math.MinInt64, math.MinInt64 + 1, -1, 0, 1, math.MaxInt64 - 1})
	filter := AnalyticsFilter{FromMS: math.MinInt64, ToMS: math.MaxInt64, IncludeFailed: true}
	for _, location := range []*time.Location{nil, time.UTC, time.FixedZone("west", -480*60), time.FixedZone("east", 480*60)} {
		assertActiveDaysParity(t, db, filter, location, true)
	}
	filter.Models = []string{"missing"}
	assertActiveDaysParity(t, db, filter, time.UTC, true)
	nyLoc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	assertActiveDaysParity(t, db, AnalyticsFilter{FromMS: latencyPerfBase, ToMS: latencyPerfBase, IncludeFailed: true}, nyLoc, true)
	assertActiveDaysParity(t, db, AnalyticsFilter{FromMS: latencyPerfBase + 1000, ToMS: latencyPerfBase, IncludeFailed: true}, nyLoc, true)
}

func TestActiveDaysSQLMatchesIANATransitions(t *testing.T) {
	cases := []struct {
		zone, from, to string
		fallback       bool
	}{
		{"America/New_York", "2026-03-07T00:00:00Z", "2026-03-10T00:00:00Z", false},
		{"America/New_York", "2026-10-31T00:00:00Z", "2026-11-03T00:00:00Z", false},
		// Endpoint offsets match, but two transitions occur within the window.
		{"America/New_York", "2026-01-01T00:00:00Z", "2027-01-01T00:00:00Z", false},
		{"Asia/Kathmandu", "1985-12-30T00:00:00Z", "1986-01-03T00:00:00Z", false},
		// Historical offsets and transitions need not align to whole minutes.
		{"Africa/Monrovia", "1972-01-06T00:00:00Z", "1972-01-09T00:00:00Z", false},
		{"Pacific/Apia", "2011-12-28T00:00:00Z", "2012-01-02T00:00:00Z", false},
		{"America/New_York", "1950-01-01T00:00:00Z", "2050-01-01T00:00:00Z", true},
		{"America/New_York", "2040-12-30T00:00:00Z", "2041-01-02T00:00:00Z", true},
	}
	for _, tc := range cases {
		t.Run(tc.zone+tc.from, func(t *testing.T) {
			location, err := time.LoadLocation(tc.zone)
			if err != nil {
				t.Fatal(err)
			}
			from, err := time.Parse(time.RFC3339, tc.from)
			if err != nil {
				t.Fatal(err)
			}
			to, err := time.Parse(time.RFC3339, tc.to)
			if err != nil {
				t.Fatal(err)
			}
			var stamps []int64
			// Include local midnights and each transition at millisecond precision.
			for cursor := from.In(location); cursor.Before(to); {
				stamps = append(stamps, cursor.UnixMilli())
				_, next := cursor.ZoneBounds()
				if next.IsZero() || !next.Before(to) || !next.After(cursor) {
					break
				}
				stamps = append(stamps, next.UnixMilli()-1, next.UnixMilli(), next.UnixMilli()+1)
				cursor = next.In(location)
			}
			for cursor := from; cursor.Before(to); cursor = cursor.Add(6 * time.Hour) {
				local := cursor.In(location)
				midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, location).UnixMilli()
				stamps = append(stamps, midnight-1, midnight, midnight+1, cursor.UnixMilli())
				if tc.fallback {
					break // The transition samples already cover the long history.
				}
			}
			db := summaryPerformanceDB(t, 0)
			seedDayTimestamps(t, db, stamps)
			filter := AnalyticsFilter{FromMS: from.UnixMilli(), ToMS: to.UnixMilli(), IncludeFailed: true}
			assertActiveDaysParity(t, db, filter, location, !tc.fallback)
		})
	}
}

func seedDayTimestamps(t *testing.T, db *sql.DB, stamps []int64) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for i, stamp := range stamps {
		_, err = tx.Exec(`insert into usage_events(event_hash,timestamp_ms,timestamp,model,failed,created_at_ms) values (?,?,'',?,?,1)`,
			fmt.Sprintf("day-%d", i), stamp, fmt.Sprintf("model-%d", i%2), i%3 == 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func assertActiveDaysParity(t *testing.T, db *sql.DB, filter AnalyticsFilter, location *time.Location, sqlPath bool) {
	t.Helper()
	want, err := oldActiveDays(context.Background(), db, filter, location)
	if err != nil {
		t.Fatal(err)
	}
	got, err := New(db).ActiveDaysWithFilter(context.Background(), filter, location)
	if err != nil || got != want {
		t.Fatalf("location=%v filter=%+v days=%d err=%v want=%d", location, filter, got, err, want)
	}
	if location == nil {
		location = time.UTC
	}
	if _, _, ok := activeDaysSQL(filter, location); ok != sqlPath {
		t.Fatalf("location=%v SQL path=%v want=%v", location, ok, sqlPath)
	}
}

func TestLatencySummaryCandidatesExactNearestRank(t *testing.T) {
	for _, count := range []int{0, 1, 2, 19, 20, 21, 100} {
		for _, duplicates := range []bool{false, true} {
			t.Run(fmt.Sprintf("n%d/duplicates_%t", count, duplicates), func(t *testing.T) {
				db := summaryPerformanceDB(t, 0)
				for i := range count {
					value := i + 1
					if duplicates {
						value = 7
					}
					if _, err := db.Exec(`insert into usage_events(event_hash,timestamp_ms,timestamp,model,latency_ms,ttft_ms,failed,created_at_ms) values (?,?,'',?,?,?,0,1)`,
						fmt.Sprint(i), latencyPerfBase+int64(i), "model", value, value*10); err != nil {
						t.Fatal(err)
					}
				}
				// Missing and non-positive samples never contribute to the rank.
				for i, value := range []any{nil, 0, -1} {
					if _, err := db.Exec(`insert into usage_events(event_hash,timestamp_ms,timestamp,model,latency_ms,ttft_ms,failed,created_at_ms) values (?,?,'',?,?,?,0,1)`,
						fmt.Sprintf("missing-%d", i), latencyPerfBase, "model", value, value); err != nil {
						t.Fatal(err)
					}
				}
				filter := AnalyticsFilter{FromMS: latencyPerfBase, ToMS: latencyPerfBase + latencyPerfDay, IncludeFailed: true}
				want := LatencySummary{}
				if count > 0 {
					value := float64((count*95 + 99) / 100)
					if duplicates {
						value = 7
					}
					want = LatencySummary{sql.NullFloat64{Float64: value, Valid: true}, sql.NullFloat64{Float64: value * 10, Valid: true}}
				}
				for _, window := range []bool{true, false} {
					got, err := measuredLatencySummary(context.Background(), db, filter, window)
					if err != nil || got != want {
						t.Fatalf("window=%v got=%+v err=%v want=%+v", window, got, err, want)
					}
				}
				got, err := New(db).LatencySummaryWithFilter(context.Background(), filter)
				if err != nil || got != want {
					t.Fatalf("production got=%+v err=%v want=%+v", got, err, want)
				}
			})
		}
	}
}

func TestLatencySummaryAsymmetricOneSidedNull(t *testing.T) {
	cases := []struct {
		name      string
		latencyMS any
		ttftMS    any
		want      LatencySummary
	}{
		{
			name:      "latency_only",
			latencyMS: 42,
			ttftMS:    nil,
			want:      LatencySummary{P95LatencyMS: sql.NullFloat64{Float64: 42, Valid: true}},
		},
		{
			name:      "ttft_only",
			latencyMS: nil,
			ttftMS:    17,
			want:      LatencySummary{P95TTFTMS: sql.NullFloat64{Float64: 17, Valid: true}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := summaryPerformanceDB(t, 0)
			if _, err := db.Exec(`insert into usage_events(event_hash,timestamp_ms,timestamp,model,latency_ms,ttft_ms,failed,created_at_ms) values (?,?,'',?,?,?,0,1)`,
				tc.name, latencyPerfBase+1000, "model", tc.latencyMS, tc.ttftMS); err != nil {
				t.Fatal(err)
			}
			filter := AnalyticsFilter{FromMS: latencyPerfBase, ToMS: latencyPerfBase + latencyPerfDay, IncludeFailed: true}
			got, err := New(db).LatencySummaryWithFilter(context.Background(), filter)
			if err != nil || got != tc.want {
				t.Fatalf("production got=%+v err=%v want=%+v", got, err, tc.want)
			}
			for _, window := range []bool{true, false} {
				measured, err := measuredLatencySummary(context.Background(), db, filter, window)
				if err != nil || measured != tc.want {
					t.Fatalf("window=%v got=%+v err=%v want=%+v", window, measured, err, tc.want)
				}
			}
		})
	}
}

func TestLatencySummaryCandidatesMatchFilteredSamples(t *testing.T) {
	db := summaryPerformanceDB(t, 50000)
	for _, scenario := range summaryPerformanceFilters() {
		want, err := measuredLatencySummary(context.Background(), db, scenario.filter, true)
		if err != nil {
			t.Fatal(err)
		}
		got, err := measuredLatencySummary(context.Background(), db, scenario.filter, false)
		if err != nil || got != want {
			t.Fatalf("%s got=%+v err=%v want=%+v", scenario.name, got, err, want)
		}
	}
}

func TestLatencyReadOnlyTransactionKeepsSnapshotAndAllowsWriter(t *testing.T) {
	db, err := sqliterepo.Open(filepath.Join(t.TempDir(), "snapshot.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`insert into usage_events(event_hash,timestamp_ms,timestamp,model,latency_ms,ttft_ms,failed,created_at_ms) values ('snapshot',1,'','model',10,100,0,1)`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var latency, ttft int64
	if err := tx.QueryRowContext(ctx, `select latency_ms from usage_events`).Scan(&latency); err != nil {
		t.Fatal(err)
	}
	// The production DSN uses _txlock=immediate. ReadOnly must still permit
	// another connection to commit while this snapshot remains open.
	if _, err := db.ExecContext(ctx, `update usage_events set latency_ms=20,ttft_ms=200`); err != nil {
		t.Fatalf("writer blocked by read-only transaction: %v", err)
	}
	if err := tx.QueryRowContext(ctx, `select ttft_ms from usage_events`).Scan(&ttft); err != nil {
		t.Fatal(err)
	}
	if latency != 10 || ttft != 100 {
		t.Fatalf("snapshot changed: latency=%d ttft=%d", latency, ttft)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	writerDone := make(chan error, 1)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				writerDone <- nil
				return
			default:
			}
			value := 10 + i%2*10
			if _, err := db.ExecContext(ctx, `update usage_events set latency_ms=?,ttft_ms=?`, value, value*10); err != nil {
				writerDone <- err
				return
			}
		}
	}()
	defer func() {
		close(stop)
		if err := <-writerDone; err != nil {
			t.Error(err)
		}
	}()
	for range 100 {
		summary, err := New(db).LatencySummaryWithFilter(ctx, AnalyticsFilter{FromMS: 0, ToMS: 2, IncludeFailed: true})
		if err != nil {
			t.Fatal(err)
		}
		if !summary.P95LatencyMS.Valid || !summary.P95TTFTMS.Valid || summary.P95TTFTMS.Float64 != 10*summary.P95LatencyMS.Float64 {
			t.Fatalf("inconsistent percentile snapshot: %+v", summary)
		}
	}
}
