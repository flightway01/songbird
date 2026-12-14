package gateway

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/flightway01/songbird/internal/audit"
	"github.com/flightway01/songbird/internal/config"
	"github.com/flightway01/songbird/internal/pool/coord"
	"github.com/flightway01/songbird/internal/store"
)

// startPool runs the pool coordinator when the config enables it and
// returns the transport `pool` backends send through.
func startPool(ctx context.Context, cfg *config.Config, st *store.SQLite, logger *slog.Logger, al *audit.Log) (http.RoundTripper, func(), error) {
	if !cfg.Pool.Enabled {
		return nil, func() {}, nil
	}
	c, err := coord.Start(ctx, coord.Options{Config: cfg.Pool, Store: st, DataDir: cfg.DataDir, Logger: logger, Audit: al})
	if err != nil {
		return nil, nil, err
	}
	return c, func() { c.Close() }, nil
}
