package backups

import (
	"maps"
	"slices"
	"strings"
)

const weeklyCalibrationMigration = "migrations/047_weekly_wallet_calibration.sql"
const weeklyWalletCycleResolutionMigration = "migrations/048_weekly_wallet_cycle_resolutions.sql"
const weeklyWalletCycleResolutionTable = "weekly_wallet_cycle_resolutions"

func schemaBeforeWeeklyCycleResolutions(shape schema) (schema, error) {
	if _, exists := shape.Migrations[weeklyWalletCycleResolutionMigration]; !exists {
		return shape, nil
	}
	previous := shape
	previous.Migrations = maps.Clone(shape.Migrations)
	delete(previous.Migrations, weeklyWalletCycleResolutionMigration)
	previous.Tables = maps.Clone(shape.Tables)
	delete(previous.Tables, weeklyWalletCycleResolutionTable)
	return withCatalogFingerprint(previous)
}

func schemaBeforeWeeklyCalibration(shape schema) (schema, error) {
	if _, exists := shape.Migrations[weeklyCalibrationMigration]; !exists {
		return shape, nil
	}
	previous := shape
	previous.Migrations = maps.Clone(shape.Migrations)
	delete(previous.Migrations, weeklyCalibrationMigration)
	previous.Tables = maps.Clone(shape.Tables)
	phases := previous.Tables["weekly_wallet_issuance_phases"]
	phases.Constraints = slices.Clone(phases.Constraints)
	for i, check := range phases.Constraints {
		if strings.HasPrefix(check, "weekly_wallet_issuance_phases_phase_check:") {
			phases.Constraints[i] = strings.Replace(check, ", 'reclaim'::text", "", 1)
		}
	}
	previous.Tables[phases.Name] = phases
	results := previous.Tables["wallet_application_results"]
	results.Constraints = slices.Clone(results.Constraints)
	for i, check := range results.Constraints {
		if strings.HasPrefix(check, "wallet_application_results_check:") {
			check = strings.Replace(check, "'^-?[0-9]", "'^[0-9]", 1)
			results.Constraints[i] = strings.Replace(check, "::numeric) <> 0::numeric", "::numeric) > 0::numeric", 1)
		}
	}
	previous.Tables[results.Name] = results
	return withCatalogFingerprint(previous)
}
