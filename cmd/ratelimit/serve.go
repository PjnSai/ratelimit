package main

import (
	"log/slog"

	"github.com/PjnSai/ratelimit/internal/config"
)

func serve(logger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	logger.Info("config loaded",
		"env", cfg.Env,
		"rules_file", cfg.RulesFile,
		"rules", len(cfg.Settings.Rules),
	)
	return nil
}
