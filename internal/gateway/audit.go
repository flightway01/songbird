package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/flightway01/songbird/internal/audit"
	"github.com/flightway01/songbird/internal/config"
)

// AnchorInterval is how often the server logs the audit log's head hash.
const AnchorInterval = time.Hour

// startAudit opens the audit log, records the start with a hash of the
// effective config, and logs the head hash now and every AnchorInterval,
// so a server log shipped elsewhere holds anchors for the chain. A log that
// cannot be written is a start-up error.
func startAudit(ctx context.Context, cfg *config.Config, logger *slog.Logger) (*audit.Log, error) {
	al, err := audit.Open(cfg.AuditPath())
	if err != nil {
		return nil, fmt.Errorf("open the audit log: %w", err)
	}
	e, err := al.Append(audit.System(), audit.ServerStarted, audit.Target{Kind: "config", SHA256: ConfigHash(cfg), Detail: "effective_config"})
	if err != nil {
		return nil, fmt.Errorf("write the audit log: %w", err)
	}
	anchor := func() {
		if h, err := audit.HeadOf(al.Path()); err != nil {
			logger.Error("audit log head cannot be read", "error", err)
		} else {
			logger.Info("audit log head", "seq", h.Seq, "hash", h.Hash)
		}
	}
	logger.Info("audit log head", "seq", e.Seq, "hash", e.Hash)
	go func() {
		t := time.NewTicker(AnchorInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				anchor()
			}
		}
	}()
	return al, nil
}

// ConfigHash is the SHA-256 of the effective config (after defaults and
// environment overrides) as JSON. It changes when the config does; it says
// nothing about what the config holds.
func ConfigHash(cfg *config.Config) string {
	b, _ := json.Marshal(cfg)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
