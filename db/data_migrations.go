package db

import (
	"fmt"
	"time"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/env"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// DataMigration tracks which one-time data migrations have been applied.
// Each migration is idempotent and runs in a single transaction.
type DataMigration struct {
	Name      string    `gorm:"primaryKey"`
	AppliedAt time.Time `gorm:"not null"`
}

type migrationEntry struct {
	Name string
	Fn   func(tx *gorm.DB) error
}

// registry lists all data migrations in execution order.
var registry = []migrationEntry{
	{"p0_tms_state_backfill", p0TmsStateBackfill},
	{"p0_job_layer_backfill", p0JobLayerBackfill},
	{"p2_drop_legacy_topology_columns", p2DropLegacyTopologyColumns},
	{"p5_drop_legacy_bootstrap_columns", p5DropLegacyBootstrapColumns},
}

// RunDataMigrations executes any pending data migrations.
// Must be called after AutoMigrate has created/updated all tables.
//
// Multi-instance safe (RFC 032 P0 L7 / P5): on PostgreSQL each migration
// serializes via pg_advisory_xact_lock and re-checks the DataMigration row
// inside the transaction; the insert also uses ON CONFLICT DO NOTHING so
// concurrent startups never collide on the primary key.
func RunDataMigrations(db *gorm.DB) error {
	for _, m := range registry {
		var existing DataMigration
		if err := db.Where("name = ?", m.Name).First(&existing).Error; err == nil {
			continue // already applied
		}
		applied := false
		if err := db.Transaction(func(tx *gorm.DB) error {
			if tx.Dialector.Name() == "postgres" {
				if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext(?))`, "data_migration:"+m.Name).Error; err != nil {
					return err
				}
			}
			var recheck DataMigration
			if err := tx.Where("name = ?", m.Name).First(&recheck).Error; err == nil {
				return nil // applied by another instance while waiting for lock
			}
			env.Logger().Infow("running data migration", "name", m.Name)
			if err := m.Fn(tx); err != nil {
				return err
			}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&DataMigration{
				Name:      m.Name,
				AppliedAt: time.Now(),
			}).Error; err != nil {
				return err
			}
			applied = true
			return nil
		}); err != nil {
			return fmt.Errorf("data migration %q failed: %w", m.Name, err)
		}
		if applied {
			env.Logger().Infow("data migration applied", "name", m.Name)
		}
	}
	return nil
}

// p0TmsStateBackfill populates TmsExtensionState from the legacy TmsNodeRegistrationStatus
// and merges not_ready → configured.
//
// Mapping (from RFC 032 06-p0 section 5.8):
//
//	LifecycleState=ready AND TmsNodeRegistrationStatus=ready  → TmsBootstrapped
//	TmsNodeRegistrationStatus=ready (lifecycle != ready)       → TmsNodeConfirmed
//	TmsNodeRegistrationStatus=registering                      → TmsNodeConfirmed
//	everything else                                            → TmsNotStarted (column default)
//	LifecycleState=not_ready                                   → configured
func p0TmsStateBackfill(tx *gorm.DB) error {
	// Steps 1–3 read the legacy tms_node_registration_status column, which was
	// removed from the CpiTenant struct in L19. On existing databases the column
	// still exists (AutoMigrate never drops columns); on fresh databases it was
	// never created. Skip steps 1–3 when the column is absent — a fresh DB has
	// no legacy data to backfill. Steps 5–7 (state merges) run unconditionally.
	if tx.Migrator().HasColumn(&CpiTenant{}, "tms_node_registration_status") {
		// 1. ready lifecycle + ready node → bootstrapped
		if err := tx.Model(&CpiTenant{}).
			Where("lifecycle_state = ? AND tms_node_registration_status = ?",
				lifecycle.TenantReady, lifecycle.PrereqReady).
			Update("tms_extension_state", lifecycle.TmsBootstrapped).Error; err != nil {
			return fmt.Errorf("backfill TmsBootstrapped: %w", err)
		}

		// 2. node ready but lifecycle not ready → node_confirmed
		if err := tx.Model(&CpiTenant{}).
			Where("lifecycle_state != ? AND tms_node_registration_status = ?",
				lifecycle.TenantReady, lifecycle.PrereqReady).
			Update("tms_extension_state", lifecycle.TmsNodeConfirmed).Error; err != nil {
			return fmt.Errorf("backfill TmsNodeConfirmed: %w", err)
		}

		// 3. node registering → node_confirmed (node_pending removed)
		if err := tx.Model(&CpiTenant{}).
			Where("tms_node_registration_status = ?", lifecycle.PrereqRegistering).
			Update("tms_extension_state", lifecycle.TmsNodeConfirmed).Error; err != nil {
			return fmt.Errorf("backfill TmsNodeConfirmed (registering): %w", err)
		}
	}

	// 4. everything else: column default is 'not_started', no action needed.

	// 5. Merge not_ready → configured (§2.1.1: state does not encode outcome).
	if err := tx.Model(&CpiTenant{}).
		Where("lifecycle_state = ?", "not_ready").
		Update("lifecycle_state", lifecycle.TenantConfigured).Error; err != nil {
		return fmt.Errorf("backfill merge not_ready: %w", err)
	}

	// 6. Merge bootstrap_failed → node_confirmed.
	if err := tx.Model(&CpiTenant{}).
		Where("tms_extension_state = ?", "bootstrap_failed").
		Update("tms_extension_state", lifecycle.TmsNodeConfirmed).Error; err != nil {
		return fmt.Errorf("backfill merge bootstrap_failed: %w", err)
	}

	// 7. Merge node_pending → node_confirmed.
	if err := tx.Model(&CpiTenant{}).
		Where("tms_extension_state = ?", "node_pending").
		Update("tms_extension_state", lifecycle.TmsNodeConfirmed).Error; err != nil {
		return fmt.Errorf("backfill merge node_pending: %w", err)
	}

	return nil
}

// p0JobLayerBackfill sets Layer=BASE on all legacy bootstrap jobs (Layer="").
// Pre-P0 jobs were combined BASE+TMS; going forward they map to BASE.
func p0JobLayerBackfill(tx *gorm.DB) error {
	if err := tx.Model(&TenantBootstrapJob{}).
		Where("layer = ? OR layer IS NULL", "").
		Update("layer", lifecycle.LayerBase).Error; err != nil {
		return fmt.Errorf("backfill job layer: %w", err)
	}
	return nil
}

// p2DropLegacyTopologyColumns removes legacy rule topology columns, the two
// tenant join tables, and cpi_tenants.group (RFC 032 P2 Decision 1, D33).
// Idempotent and safe on fresh databases where those columns/tables never existed.
//
// Uses standard ALTER TABLE ... DROP COLUMN (guarded by HasColumn) because the
// dropped columns are no longer declared on the Go structs, where GORM's
// schema-driven DropColumn can skip or fail on removed fields.
func p2DropLegacyTopologyColumns(tx *gorm.DB) error {
	m := tx.Migrator()
	if m.HasTable(&DeliveryRule{}) {
		for _, col := range []string{"source_tenant_id", "target_nodes", "target_routes"} {
			if m.HasColumn(&DeliveryRule{}, col) {
				if err := tx.Exec(fmt.Sprintf(`ALTER TABLE "delivery_rules" DROP COLUMN %q`, col)).Error; err != nil {
					return fmt.Errorf("drop delivery_rules.%s: %w", col, err)
				}
			}
		}
	}
	for _, table := range []string{"included_tenants", "excluded_tenants"} {
		if m.HasTable(table) {
			if err := m.DropTable(table); err != nil {
				return fmt.Errorf("drop table %s: %w", table, err)
			}
		}
	}
	if m.HasTable(&CpiTenant{}) && m.HasColumn(&CpiTenant{}, "group") {
		if err := tx.Exec(`ALTER TABLE "cpi_tenants" DROP COLUMN "group"`).Error; err != nil {
			return fmt.Errorf("drop cpi_tenants.group: %w", err)
		}
	}
	return nil
}

// p5DropLegacyBootstrapColumns removes orphan P0 bootstrap columns that are no
// longer declared on CpiTenant or TenantBootstrapJob (RFC 032 P5).
// Must run after p0_tms_state_backfill (which reads tms_node_registration_status).
// Idempotent and safe on fresh databases where those columns never existed.
func p5DropLegacyBootstrapColumns(tx *gorm.DB) error {
	m := tx.Migrator()
	if m.HasTable(&CpiTenant{}) {
		for _, col := range []string{"central_tms_context_id", "tms_node_registration_status"} {
			if m.HasColumn(&CpiTenant{}, col) {
				if err := tx.Exec(fmt.Sprintf(`ALTER TABLE "cpi_tenants" DROP COLUMN %q`, col)).Error; err != nil {
					return fmt.Errorf("drop cpi_tenants.%s: %w", col, err)
				}
			}
		}
	}
	if m.HasTable(&TenantBootstrapJob{}) {
		for _, col := range []string{"permission_findings", "central_registration"} {
			if m.HasColumn(&TenantBootstrapJob{}, col) {
				if err := tx.Exec(fmt.Sprintf(`ALTER TABLE "tenant_bootstrap_jobs" DROP COLUMN %q`, col)).Error; err != nil {
					return fmt.Errorf("drop tenant_bootstrap_jobs.%s: %w", col, err)
				}
			}
		}
	}
	return nil
}
