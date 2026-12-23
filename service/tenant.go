package service

import "github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/errcode"

// ErrTenantNotFound is returned when a requested tenant does not exist.
var ErrTenantNotFound = errcode.NewNotFound("TENANT_NOT_FOUND", "tenant not found")
