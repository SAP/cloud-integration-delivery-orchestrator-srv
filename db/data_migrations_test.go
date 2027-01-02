package db

import (
	"testing"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"
)

func TestCpiTenant_IsOnboarded(t *testing.T) {
	tests := []struct {
		name   string
		tenant CpiTenant
		want   bool
	}{
		{"ready with dest", CpiTenant{LifecycleState: lifecycle.TenantReady, PirApiDestinationName: "CPIDELIVERY_PIR_1"}, true},
		{"ready no dest", CpiTenant{LifecycleState: lifecycle.TenantReady}, true},
		{"not ready with dest", CpiTenant{LifecycleState: lifecycle.TenantConfigured, PirApiDestinationName: "CPIDELIVERY_PIR_1"}, false},
		{"draft", CpiTenant{LifecycleState: lifecycle.TenantDraft}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.tenant.IsOnboarded(); got != tt.want {
				t.Errorf("IsOnboarded() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCpiTenant_IsTmsReady(t *testing.T) {
	tests := []struct {
		name   string
		tenant CpiTenant
		want   bool
	}{
		{"ready", CpiTenant{TmsExtensionState: lifecycle.TmsBootstrapped}, true},
		{"not started", CpiTenant{TmsExtensionState: lifecycle.TmsNotStarted}, false},
		{"confirmed", CpiTenant{TmsExtensionState: lifecycle.TmsNodeConfirmed}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.tenant.IsTmsReady(); got != tt.want {
				t.Errorf("IsTmsReady() = %v, want %v", got, tt.want)
			}
		})
	}
}
