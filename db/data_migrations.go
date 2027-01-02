package db

import "time"

// DataMigration tracks which one-time data migrations have been applied.
// Migration execution logic lives in package migration so db/ remains pure GORM
// table definitions without circular dependencies on domain packages.
type DataMigration struct {
	Name      string    `gorm:"primaryKey"`
	AppliedAt time.Time `gorm:"not null"`
}
