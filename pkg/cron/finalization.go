package cron

import (
	"context"

	"go.uber.org/zap"
)

func (c *CronService) runFinalization(ctx context.Context) {
	c.logger.Info("cron.finalization.started")
	if c.finalizationService == nil {
		c.logger.Warn("cron.finalization.skipped", zap.String("reason", "no finalization service"))
		return
	}
	done, err := c.finalizationService.ProcessOne(ctx)
	if err != nil {
		c.logger.Error("cron.finalization.error", zap.Error(err))
		return
	}
	if done {
		c.logger.Info("cron.finalization.processed")
	}
}
