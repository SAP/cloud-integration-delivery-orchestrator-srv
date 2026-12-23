package handler

import (
	"fmt"
	"os"
	"testing"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/internal/testpg"
)

var pgServer *testpg.Server

func TestMain(m *testing.M) {
	var err error
	pgServer, err = testpg.Start()
	if err != nil {
		fmt.Printf("FATAL: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	pgServer.Stop()
	os.Exit(code)
}
