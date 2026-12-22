package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/secretseal"
)

// sealedSecretsUpgradeTimeout bounds the startup re-seal. The columns hold one
// value per user or webhook, so a normal run takes milliseconds; the bound
// only keeps a sick database from holding up the boot.
const sealedSecretsUpgradeTimeout = 30 * time.Second

// upgradeSealedSecrets re-seals TOTP, webhook and ListenBrainz secrets still
// stored without associated data, binding each to its row
// (internal/secretseal). It runs on every boot and finds nothing to do once a
// database is upgraded. A failure is logged and the boot goes on: legacy
// values still open, so nothing breaks, and the next start tries again.
func upgradeSealedSecrets(ctx context.Context, db secretseal.DB, enc *auth.Encryptor, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(ctx, sealedSecretsUpgradeTimeout)
	defer cancel()
	results, err := secretseal.UpgradeLegacy(ctx, db, enc)
	for _, r := range results {
		if r.Upgraded > 0 || r.Undecryptable > 0 || r.Raced > 0 {
			logger.InfoContext(ctx, "re-sealed legacy secrets bound to their row",
				"column", r.Column, "upgraded", r.Upgraded,
				"undecryptable", r.Undecryptable, "raced", r.Raced)
		}
		if r.Undecryptable > 0 {
			logger.WarnContext(ctx, "secrets that don't open with the current SECRET_KEY were left as they are; "+
				"if SECRET_KEY was changed, run rotate-key with the previous key (docs/key-rotation.md)",
				"column", r.Column, "count", r.Undecryptable)
		}
	}
	if err != nil {
		logger.WarnContext(ctx, "re-sealing legacy secrets failed; will retry at next start", "err", err)
	}
}
