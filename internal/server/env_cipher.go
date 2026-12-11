package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/heyblueteam/cobalt/internal/server/encryption"
	"github.com/heyblueteam/cobalt/internal/server/store"
)

// configureEnvCipher reads the encryption key from disk, builds a
// Cipher, attaches it to the store, and runs the boot migration that
// rewrites any plaintext env_vars rows as ciphertext.
//
// Refuse-to-start semantics:
//
//   - If the key path is missing AND an encrypted-at-rest table has rows,
//     the daemon exits with a clear message — silently falling back
//     to plaintext on a previously-encrypted DB would let a stolen
//     backup mix freshly-decryptable rows with the stored ones.
//   - If the key path is missing AND env_vars is empty, we run in
//     plaintext mode and log a warning. Useful for local dev / tests
//     where running `cobalt init` (which generates the key) is
//     overkill.
func configureEnvCipher(ctx context.Context, db *store.DB, keyPath string, log *slog.Logger) error {
	if keyPath == "" {
		keyPath = encryption.DefaultKeyPath
	}
	keyBytes, err := encryption.ReadKeyFromSecret(keyPath)
	if errors.Is(err, encryption.ErrKeyMissing) {
		hasRows, herr := encryptedDataHasAnyRow(ctx, db)
		if herr != nil {
			return fmt.Errorf("env cipher: probe encrypted data: %w", herr)
		}
		if hasRows {
			return fmt.Errorf(
				"%s missing but encrypted-at-rest tables have rows; restore the key file or "+
					"run `cobalt admin reset-encryption` to drop encrypted rows",
				keyPath,
			)
		}
		log.Warn("env cipher: key file not found, running in PLAINTEXT mode",
			"path", keyPath,
			"hint", "set up the key with `cobalt init` for production deployments")
		return nil
	}
	if err != nil {
		return fmt.Errorf("env cipher: read key: %w", err)
	}

	cipher, err := encryption.New(keyBytes)
	if err != nil {
		return fmt.Errorf("env cipher: build cipher: %w", err)
	}
	db.SetCipher(cipher)
	log.Info("env cipher: ready", "path", keyPath)

	envMigrated, err := db.MigrateEnvVarsToEncrypted(ctx)
	if err != nil {
		return fmt.Errorf("env cipher: migrate env_vars: %w", err)
	}
	if envMigrated > 0 {
		log.Info("env cipher: migrated env_vars rows", "count", envMigrated)
	}

	appsMigrated, err := db.MigrateGithubAppsToEncrypted(ctx)
	if err != nil {
		return fmt.Errorf("env cipher: migrate github_apps: %w", err)
	}
	if appsMigrated > 0 {
		log.Info("env cipher: migrated github_apps rows", "count", appsMigrated)
	}
	routesMigrated, err := db.MigrateProjectRouteSecretsToEncrypted(ctx)
	if err != nil {
		return fmt.Errorf("env cipher: migrate project route secrets: %w", err)
	}
	if routesMigrated > 0 {
		log.Info("env cipher: migrated project route secret rows", "count", routesMigrated)
	}
	return nil
}

// encryptedDataHasAnyRow decides whether a missing key file is safe. Router
// credentials need the same refusal semantics as project environment values.
func encryptedDataHasAnyRow(ctx context.Context, db *store.DB) (bool, error) {
	resp, err := db.QuerySingle(ctx, `SELECT EXISTS(SELECT 1 FROM env_vars) OR EXISTS(SELECT 1 FROM project_routes)`)
	if err != nil {
		return false, err
	}
	if hasError, _, errMsg := resp.HasError(); hasError {
		return false, errors.New(errMsg)
	}
	results := resp.GetQueryResults()
	if len(results) == 0 {
		return false, nil
	}
	return len(results[0].Values) > 0 && toBool(results[0].Values[0][0]), nil
}

func toBool(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case float64:
		return typed != 0
	case int64:
		return typed != 0
	case string:
		return typed == "1" || typed == "true"
	default:
		return false
	}
}
