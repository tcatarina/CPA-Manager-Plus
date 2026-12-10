package usage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usageaggregate"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/store"
)

var (
	ErrHourlyIdentityRepairInvalidRequest    = usageaggregate.ErrHourlyIdentityRepairInvalidRequest
	ErrHourlyIdentityRepairSourceIncomplete  = usageaggregate.ErrHourlyIdentityRepairSourceIncomplete
	ErrHourlyIdentityRepairNotReady          = usageaggregate.ErrHourlyIdentityRepairNotReady
	ErrHourlyIdentityRepairMaintenanceLocked = usageaggregate.ErrHourlyIdentityRepairMaintenanceLocked
)

type HourlyIdentityRepairOptions = store.UsageHourlyIdentityRepairOptions
type HourlyIdentityRepairBucketResult = store.UsageHourlyIdentityRepairBucketResult
type HourlyIdentityRepairResult = store.UsageHourlyIdentityRepairResult

func (s *Service) RepairHourlyIdentity(
	ctx context.Context,
	options HourlyIdentityRepairOptions,
) (HourlyIdentityRepairResult, error) {
	validated, err := usageaggregate.ValidateHourlyIdentityRepairOptions(options)
	if err != nil {
		return HourlyIdentityRepairResult{}, err
	}
	if validated.NowMS <= 0 {
		validated.NowMS = time.Now().UnixMilli()
	}

	if !validated.DryRun {
		if !s.repairMu.TryLock() {
			return HourlyIdentityRepairResult{}, fmt.Errorf(
				"%w: %w",
				ErrHourlyIdentityRepairMaintenanceLocked,
				ErrArchiveMaintenanceLocked,
			)
		}
		defer s.repairMu.Unlock()
		if s.archive != nil {
			if !s.archive.mu.TryLock() {
				return HourlyIdentityRepairResult{}, fmt.Errorf(
					"%w: %w",
					ErrHourlyIdentityRepairMaintenanceLocked,
					ErrArchiveMaintenanceLocked,
				)
			}
			defer s.archive.mu.Unlock()
		}
	}

	result, err := s.store.RepairUsageHourlyAggregateIdentity(ctx, validated)
	if err != nil {
		if errors.Is(err, ErrHourlyIdentityRepairMaintenanceLocked) {
			return result, fmt.Errorf("%w: %w", ErrArchiveMaintenanceLocked, err)
		}
		return result, err
	}
	return result, nil
}
