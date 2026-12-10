package usageidentity

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	HourlyCoreAggregateName         = "hourly_core"
	HourlyCoreSchemaVersion         = 3
	HourlyCoreStructureRevision     = "schema-3:model-1"
	cacheAccountingV2RevisionPrefix = ":cache-accounting-v2-"
)

type CacheAccountingMigrationContext struct {
	Completed                  bool
	PersistedAggregateRevision string
	StartedAtMS                int64
	TargetEventID              int64
}

func IsCurrentHourlyCoreStructureRevision(revision string) bool {
	if revision == HourlyCoreStructureRevision {
		return true
	}
	suffix, ok := strings.CutPrefix(revision, HourlyCoreStructureRevision+":rebuild-")
	if !ok || len(suffix) != 32 {
		return false
	}
	for _, value := range suffix {
		if (value < '0' || value > '9') &&
			(value < 'a' || value > 'f') &&
			(value < 'A' || value > 'F') {
			return false
		}
	}
	return true
}

func CacheAccountingV2RevisionMarker(startedAtMS, targetEventID int64) string {
	return fmt.Sprintf("%s%d-%d", cacheAccountingV2RevisionPrefix, startedAtMS, targetEventID)
}

func IsLegacyCacheAccountingV2StructureRevision(revision string, startedAtMS, targetEventID int64) bool {
	if startedAtMS <= 0 || targetEventID <= 0 {
		return false
	}
	base, ok := strings.CutSuffix(revision, CacheAccountingV2RevisionMarker(startedAtMS, targetEventID))
	return ok && IsCurrentHourlyCoreStructureRevision(base)
}

func IsCurrentHourlyCoreStructureRevisionWithMigration(
	revision string,
	migration CacheAccountingMigrationContext,
) bool {
	if IsCurrentHourlyCoreStructureRevision(revision) {
		return true
	}
	if !migration.Completed {
		return false
	}
	if migration.PersistedAggregateRevision != "" {
		return revision == migration.PersistedAggregateRevision &&
			isValidCacheAccountingV2RevisionChain(revision)
	}
	return IsLegacyCacheAccountingV2StructureRevision(
		revision,
		migration.StartedAtMS,
		migration.TargetEventID,
	)
}

func isValidCacheAccountingV2RevisionChain(revision string) bool {
	base := revision
	lastMarker := ""
	markerCount := 0
	for {
		trimmed, marker, ok := stripTrailingCacheAccountingV2Marker(base)
		if !ok {
			return markerCount > 0 && IsCurrentHourlyCoreStructureRevision(base)
		}
		if marker == lastMarker {
			return false
		}
		lastMarker = marker
		markerCount++
		base = trimmed
	}
}

func stripTrailingCacheAccountingV2Marker(revision string) (string, string, bool) {
	index := strings.LastIndex(revision, cacheAccountingV2RevisionPrefix)
	if index <= 0 {
		return "", "", false
	}
	marker := revision[index:]
	payload := revision[index+len(cacheAccountingV2RevisionPrefix):]
	startedStr, targetStr, ok := strings.Cut(payload, "-")
	if !ok || strings.Contains(targetStr, "-") {
		return "", "", false
	}
	if !isPositiveCanonicalInt64(startedStr) || !isPositiveCanonicalInt64(targetStr) {
		return "", "", false
	}
	return revision[:index], marker, true
}

func isPositiveCanonicalInt64(raw string) bool {
	if raw == "" || raw[0] < '1' || raw[0] > '9' {
		return false
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	return err == nil && value > 0
}
