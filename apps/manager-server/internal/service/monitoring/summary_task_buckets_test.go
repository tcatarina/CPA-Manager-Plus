package monitoring

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usageevent"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/usage"
)

// Count calls while retaining the real repository and SQLite execution path.
type taskSummaryCountingRepository struct {
	usageevent.Repository
	buckets, summaries int
}

func (r *taskSummaryCountingRepository) TaskBucketsWithFilter(ctx context.Context, filter usageevent.AnalyticsFilter) ([]usageevent.TaskBucket, error) {
	r.buckets++
	return r.Repository.TaskBucketsWithFilter(ctx, filter)
}

func (r *taskSummaryCountingRepository) SummarizeTaskBucketsWithFilter(ctx context.Context, filter usageevent.AnalyticsFilter) (usageevent.TaskBucketSummary, error) {
	r.summaries++
	return r.Repository.SummarizeTaskBucketsWithFilter(ctx, filter)
}

func TestAnalyticsFullSummaryUsesOnlyNeededTaskQuery(t *testing.T) {
	db := newMonitoringTestStore(t)
	ctx := context.Background()
	from := int64(1767225600000)
	to := from + 86400000
	events := make([]usage.Event, 620)
	for i := range events {
		events[i] = monitoringEvent(fmt.Sprintf("summary-task-%d", i), from+int64(i)*1000,
			"model", "auth", "source", i < 100 || i%100 == 0, 100, 20, 0, 0, 120, nil)
	}
	if _, err := db.InsertEvents(ctx, events); err != nil {
		t.Fatal(err)
	}
	counting := &taskSummaryCountingRepository{Repository: db.UsageEvents}
	db.UsageEvents = counting
	service := New(db, false)
	includeFailed := true
	request := func(summary, tasks bool, profile string) Response {
		t.Helper()
		response, err := service.Analytics(ctx, Request{
			FromMS: from, ToMS: to, NowMS: to,
			Filters: Filters{IncludeFailed: &includeFailed},
			Include: Include{Summary: summary, TaskBuckets: tasks, SummaryProfile: profile},
		})
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	full := request(true, false, "")
	if counting.buckets != 0 || counting.summaries != 1 || len(full.TaskBuckets) != 0 {
		t.Fatalf("summary-only queries: buckets=%d summaries=%d response buckets=%d", counting.buckets, counting.summaries, len(full.TaskBuckets))
	}
	if full.Summary == nil || full.Summary.ApproxTasks != 500 || full.Summary.ApproxTaskFailures != 5 || full.Summary.ApproxTaskSuccessRate != 495.0/500 {
		t.Fatalf("latest-500 summary changed: %+v", full.Summary)
	}
	withTasks := request(true, true, "")
	if counting.buckets != 1 || counting.summaries != 1 || len(withTasks.TaskBuckets) != 500 {
		t.Fatalf("combined queries: buckets=%d summaries=%d response buckets=%d", counting.buckets, counting.summaries, len(withTasks.TaskBuckets))
	}
	if !reflect.DeepEqual(full.Summary, withTasks.Summary) {
		t.Fatalf("summary-only differs from combined response: only=%+v combined=%+v", full.Summary, withTasks.Summary)
	}
	request(false, true, "")
	if counting.buckets != 2 || counting.summaries != 1 {
		t.Fatalf("task-only queries: buckets=%d summaries=%d", counting.buckets, counting.summaries)
	}
	compact := request(true, false, "compact")
	if counting.buckets != 2 || counting.summaries != 1 || compact.Summary.ApproxTasks != 0 {
		t.Fatalf("compact queries: buckets=%d summaries=%d summary=%+v", counting.buckets, counting.summaries, compact.Summary)
	}
	compactWithTasks := request(true, true, "compact")
	if counting.buckets != 3 || counting.summaries != 1 || len(compactWithTasks.TaskBuckets) != 500 || compactWithTasks.Summary.ApproxTasks != 0 {
		t.Fatalf("compact with tasks: buckets=%d summaries=%d summary=%+v", counting.buckets, counting.summaries, compactWithTasks.Summary)
	}
	request(false, false, "")
	if counting.buckets != 3 || counting.summaries != 1 {
		t.Fatalf("unrequested queries: buckets=%d summaries=%d", counting.buckets, counting.summaries)
	}
}
