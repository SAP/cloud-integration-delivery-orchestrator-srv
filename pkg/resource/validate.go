// Package resource provides shared structural constraints for application
// resources, independent of their document format or persistence model.
package resource

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

// MaxNameLength is Kubernetes' RFC 1123 DNS subdomain name limit.
const MaxNameLength = validation.DNS1123SubdomainMaxLength

// ValidateName checks the common resource name contract: a lowercase RFC 1123
// DNS subdomain, as validated by Kubernetes. It never trims or normalizes input.
// Resource-specific constraints remain the responsibility of each caller.
func ValidateName(name string) error {
	if messages := validation.IsDNS1123Subdomain(name); len(messages) > 0 {
		return fmt.Errorf("invalid resource name %q: %s", name, strings.Join(messages, "; "))
	}
	return nil
}
