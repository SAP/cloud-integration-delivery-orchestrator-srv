package service

import "errors"

// ErrTenantNotFound is returned when a requested tenant does not exist.
var ErrTenantNotFound = errors.New("tenant not found")
