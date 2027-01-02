package db

import (
	"fmt"
	"os"
	"testing"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/internal/testpg"
	"gorm.io/gorm"
)

var (
	pgServer *testpg.Server
	testDB   *gorm.DB
)

func TestMain(m *testing.M) {
	var err error
	pgServer, err = testpg.Start()
	if err != nil {
		fmt.Printf("FATAL: %v\n", err)
		os.Exit(1)
	}

	testDB, err = pgServer.OpenDefault()
	if err != nil {
		pgServer.Stop()
		fmt.Printf("FATAL: failed to initialize gorm: %v\n", err)
		os.Exit(1)
	}

	if err := testDB.AutoMigrate(&VersionCompareSnapshot{}, &VersionCompareIncludedPackage{}); err != nil {
		pgServer.Stop()
		fmt.Printf("FATAL: failed to migrate: %v\n", err)
		os.Exit(1)
	}

	code := m.Run()
	pgServer.Stop()
	os.Exit(code)
}

// cleanSnapshotsByRuleIDs registers a t.Cleanup that deletes only snapshots with
// the given DeliveryRuleIDs, avoiding interference with other data in the shared DB.
func cleanSnapshotsByRuleIDs(t *testing.T, ruleIDs ...uint) {
	t.Helper()
	t.Cleanup(func() {
		testDB.Unscoped().Where("delivery_rule_id IN ?", ruleIDs).Delete(&VersionCompareSnapshot{})
	})
}
