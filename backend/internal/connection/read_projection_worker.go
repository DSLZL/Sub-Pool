package connection

import (
	"context"
	"time"
)

func (s *Service) processReadProjections(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	release, err := s.Runtime.Enter(ctx)
	if err != nil {
		return false, err
	}
	defer release()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	if err := lockCollectorGeneration(ctx, tx); err != nil {
		return false, err
	}
	worked, err := rebuildWeeklyCheckpoint(ctx, tx, time.Now().UTC())
	if !worked && err == nil {
		worked, err = backfillWeeklyProjection(ctx, tx)
	}
	if !worked && err == nil {
		worked, err = backfillUsageProjection(ctx, tx)
	}
	if !worked && err == nil {
		worked, err = buildUsageDaySummary(ctx, tx)
	}
	if err != nil {
		return false, err
	}
	return worked, tx.Commit(ctx)
}
