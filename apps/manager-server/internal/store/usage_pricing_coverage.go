package store

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

var ErrUsagePricingCoverageIncomplete = errors.New("usage pricing coverage is incomplete")
var ErrUsagePricingRecoveryFailed = errors.New("usage pricing recovery failed")

type hourlyPricingCoverageKey struct {
	bucketMS     int64
	model        string
	billingModel string
	serviceTier  string
	failed       bool
}

type hourlyPricingCoverageTotals [16]int64

// Pricing bands may split one permanent core row into several price rows.
// Compare every conserved metric after removing only the pricing dimensions;
// global call counts alone cannot detect a missing model or an incorrect bucket.
func hourlyPricingCoverageMatches(core []UsageHourlyAggregateRow, prices []UsagePricingHourlyRow) bool {
	remaining := make(map[hourlyPricingCoverageKey]hourlyPricingCoverageTotals, len(core))
	for _, row := range core {
		key := hourlyPricingCoverageKey{row.BucketMS, row.Model, row.BillingModel, row.ServiceTier, row.Failed}
		totals := remaining[key]
		values := hourlyPricingCoverageTotals{
			row.Calls, row.InputTokens, row.OutputTokens, row.ReasoningTokens,
			row.CachedTokens, row.CacheReadTokens, row.CacheCreationTokens,
			row.LongInputTokens, row.LongOutputTokens, row.LongCachedTokens,
			row.LongCacheReadTokens, row.LongCacheCreationTokens, row.TotalTokens,
			row.LatencySumMS, row.LatencySamples, row.ZeroTokenCalls,
		}
		for index, value := range values {
			totals[index] += value
		}
		remaining[key] = totals
	}
	for _, row := range prices {
		key := hourlyPricingCoverageKey{row.BucketMS, row.Model, row.BillingModel, row.ServiceTier, row.Failed}
		totals, exists := remaining[key]
		if !exists {
			return false
		}
		values := hourlyPricingCoverageTotals{
			row.Calls, row.InputTokens, row.OutputTokens, row.ReasoningTokens,
			row.CachedTokens, row.CacheReadTokens, row.CacheCreationTokens,
			row.LongInputTokens, row.LongOutputTokens, row.LongCachedTokens,
			row.LongCacheReadTokens, row.LongCacheCreationTokens, row.TotalTokens,
			row.LatencySumMS, row.LatencySamples, row.ZeroTokenCalls,
		}
		for index, value := range values {
			totals[index] -= value
		}
		remaining[key] = totals
	}
	for _, totals := range remaining {
		if totals != (hourlyPricingCoverageTotals{}) {
			return false
		}
	}
	return true
}

type UsagePricingCoverageDiagnostic struct {
	Reason         string   `json:"reason,omitempty"`
	Detail         string   `json:"detail,omitempty"`
	AffectedFromMS int64    `json:"affected_from_ms,omitempty"`
	AffectedToMS   int64    `json:"affected_to_ms,omitempty"`
	AffectedModels []string `json:"affected_models,omitempty"`
}

const maxDiagnosticModels = 10

func diagnoseHourlyPricingCoverage(core []UsageHourlyAggregateRow, prices []UsagePricingHourlyRow) UsagePricingCoverageDiagnostic {
	const hourMS = int64(time.Hour / time.Millisecond)
	remaining := make(map[hourlyPricingCoverageKey]hourlyPricingCoverageTotals, len(core))
	for _, row := range core {
		key := hourlyPricingCoverageKey{row.BucketMS, row.Model, row.BillingModel, row.ServiceTier, row.Failed}
		totals := remaining[key]
		values := hourlyPricingCoverageTotals{
			row.Calls, row.InputTokens, row.OutputTokens, row.ReasoningTokens,
			row.CachedTokens, row.CacheReadTokens, row.CacheCreationTokens,
			row.LongInputTokens, row.LongOutputTokens, row.LongCachedTokens,
			row.LongCacheReadTokens, row.LongCacheCreationTokens, row.TotalTokens,
			row.LatencySumMS, row.LatencySamples, row.ZeroTokenCalls,
		}
		for index, value := range values {
			totals[index] += value
		}
		remaining[key] = totals
	}

	pricingOnlyModels := map[string]struct{}{}
	allAffectedModels := map[string]struct{}{}
	var minBucketMS, maxBucketMS int64
	recordBucket := func(bucketMS int64) {
		if bucketMS <= 0 {
			return
		}
		if minBucketMS == 0 || bucketMS < minBucketMS {
			minBucketMS = bucketMS
		}
		if bucketMS > maxBucketMS {
			maxBucketMS = bucketMS
		}
	}
	formatModelIdentity := func(model, billingModel string) string {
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
	recordModel := func(set map[string]struct{}, model, billingModel string) {
		if label := formatModelIdentity(model, billingModel); label != "" {
			if set != nil {
				set[label] = struct{}{}
			}
			allAffectedModels[label] = struct{}{}
		}
	}

	matchedPricingKeys := make(map[hourlyPricingCoverageKey]struct{}, len(prices))
	pricingOnlyCount := 0
	for _, row := range prices {
		key := hourlyPricingCoverageKey{row.BucketMS, row.Model, row.BillingModel, row.ServiceTier, row.Failed}
		totals, exists := remaining[key]
		if !exists {
			pricingOnlyCount++
			recordModel(pricingOnlyModels, row.Model, row.BillingModel)
			recordBucket(row.BucketMS)
			continue
		}
		matchedPricingKeys[key] = struct{}{}
		values := hourlyPricingCoverageTotals{
			row.Calls, row.InputTokens, row.OutputTokens, row.ReasoningTokens,
			row.CachedTokens, row.CacheReadTokens, row.CacheCreationTokens,
			row.LongInputTokens, row.LongOutputTokens, row.LongCachedTokens,
			row.LongCacheReadTokens, row.LongCacheCreationTokens, row.TotalTokens,
			row.LatencySumMS, row.LatencySamples, row.ZeroTokenCalls,
		}
		for index, value := range values {
			totals[index] -= value
		}
		remaining[key] = totals
	}

	coreOnlyModels := map[string]struct{}{}
	coreOnlyCount := 0
	totalsMismatchCount := 0
	for key, totals := range remaining {
		if totals == (hourlyPricingCoverageTotals{}) {
			continue
		}
		recordBucket(key.bucketMS)
		if _, hasMatchedPricingRow := matchedPricingKeys[key]; hasMatchedPricingRow {
			totalsMismatchCount++
			recordModel(nil, key.model, key.billingModel)
		} else {
			coreOnlyCount++
			recordModel(coreOnlyModels, key.model, key.billingModel)
		}
	}

	sortedCap := func(set map[string]struct{}) []string {
		if len(set) == 0 {
			return nil
		}
		out := make([]string, 0, len(set))
		for item := range set {
			out = append(out, item)
		}
		sort.Strings(out)
		if len(out) > maxDiagnosticModels {
			out = out[:maxDiagnosticModels]
		}
		return out
	}

	coreModels := sortedCap(coreOnlyModels)
	pricingModels := sortedCap(pricingOnlyModels)
	affectedModels := sortedCap(allAffectedModels)

	setsEqual := len(coreOnlyModels) == len(pricingOnlyModels)
	if setsEqual {
		for item := range coreOnlyModels {
			if _, ok := pricingOnlyModels[item]; !ok {
				setsEqual = false
				break
			}
		}
	}

	reason := "coverage_mismatch"
	detail := fmt.Sprintf(
		"core_rows=%d pricing_rows=%d unmatched_core=%d unmatched_pricing=%d totals_mismatch=%d",
		len(core), len(prices), coreOnlyCount, pricingOnlyCount, totalsMismatchCount,
	)
	switch {
	case coreOnlyCount > 0 && pricingOnlyCount > 0 && !setsEqual:
		reason = "model_identity_mismatch"
		detail = fmt.Sprintf(
			"core_models=[%s] pricing_models=[%s]",
			strings.Join(coreModels, ","),
			strings.Join(pricingModels, ","),
		)
		if totalsMismatchCount > 0 {
			detail = fmt.Sprintf("%s totals_mismatch=%d", detail, totalsMismatchCount)
		}
	case totalsMismatchCount > 0:
		reason = "metric_totals_mismatch"
	case coreOnlyCount > 0 && pricingOnlyCount == 0:
		reason = "pricing_rollup_incomplete"
	}

	var affectedFromMS, affectedToMS int64
	if minBucketMS > 0 {
		affectedFromMS = minBucketMS
		affectedToMS = maxBucketMS + hourMS
	}
	return UsagePricingCoverageDiagnostic{
		Reason:         reason,
		Detail:         detail,
		AffectedFromMS: affectedFromMS,
		AffectedToMS:   affectedToMS,
		AffectedModels: affectedModels,
	}
}

type accountPricingCoverageKey struct {
	accountKey   string
	model        string
	billingModel string
	serviceTier  string
}

type accountPricingCoverage struct {
	totals      [15]int64
	firstSeenMS int64
	lastSeenMS  int64
}

func addAccountPricingCoverage(grouped map[accountPricingCoverageKey]accountPricingCoverage, key accountPricingCoverageKey, values [15]int64, firstMS, lastMS int64) {
	entry, exists := grouped[key]
	for index, value := range values {
		entry.totals[index] += value
	}
	if !exists || firstMS < entry.firstSeenMS {
		entry.firstSeenMS = firstMS
	}
	entry.lastSeenMS = max(entry.lastSeenMS, lastMS)
	grouped[key] = entry
}

func accountPricingCoverageIncompleteKeys(core []AccountHistoryRollupRow, prices []UsagePricingAccountRow) map[string]struct{} {
	coreTotals := make(map[accountPricingCoverageKey]accountPricingCoverage, len(core))
	priceTotals := make(map[accountPricingCoverageKey]accountPricingCoverage, len(prices))
	for _, row := range core {
		addAccountPricingCoverage(coreTotals,
			accountPricingCoverageKey{row.AccountKey, row.Model, row.BillingModel, row.ServiceTier},
			[15]int64{
				row.Calls, row.SuccessCalls, row.FailureCalls,
				row.InputTokens, row.OutputTokens, row.ReasoningTokens, row.CachedTokens,
				row.CacheReadTokens, row.CacheCreationTokens,
				row.LongInputTokens, row.LongOutputTokens, row.LongCachedTokens,
				row.LongCacheReadTokens, row.LongCacheCreationTokens, row.TotalTokens,
			}, row.FirstSeenMS, row.LastSeenMS)
	}
	for _, row := range prices {
		addAccountPricingCoverage(priceTotals,
			accountPricingCoverageKey{row.AccountKey, row.Model, row.BillingModel, row.ServiceTier},
			[15]int64{
				row.Calls, row.SuccessCalls, row.FailureCalls,
				row.InputTokens, row.OutputTokens, row.ReasoningTokens, row.CachedTokens,
				row.CacheReadTokens, row.CacheCreationTokens,
				row.LongInputTokens, row.LongOutputTokens, row.LongCachedTokens,
				row.LongCacheReadTokens, row.LongCacheCreationTokens, row.TotalTokens,
			}, row.FirstSeenMS, row.LastSeenMS)
	}
	incomplete := make(map[string]struct{})
	for key, expected := range coreTotals {
		if actual, exists := priceTotals[key]; !exists || actual != expected {
			incomplete[key.accountKey] = struct{}{}
		}
	}
	for key := range priceTotals {
		if _, exists := coreTotals[key]; !exists {
			incomplete[key.accountKey] = struct{}{}
		}
	}
	return incomplete
}

func accountPricingCoverageMatches(core []AccountHistoryRollupRow, prices []UsagePricingAccountRow) bool {
	return len(accountPricingCoverageIncompleteKeys(core, prices)) == 0
}
