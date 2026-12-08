// Package resource provides shared structural constraints for application
// resources, independent of their document format or persistence model.
package resource

import (
	"fmt"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/api/validate/content"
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

// ValidateLabelKey checks Kubernetes' label key syntax: a required name of up
// to 63 characters, optionally prefixed by a DNS subdomain and '/'. It neither
// normalizes the key nor checks whether the prefix resolves in DNS.
func ValidateLabelKey(key string) error {
	if messages := content.IsLabelKey(key); len(messages) > 0 {
		return fmt.Errorf("invalid label key %q: %s", key, strings.Join(messages, "; "))
	}
	return nil
}

// ValidateLabelValue checks Kubernetes' label value syntax: up to 63
// characters, with an empty value allowed. It never normalizes the value.
func ValidateLabelValue(value string) error {
	if messages := content.IsLabelValue(value); len(messages) > 0 {
		return fmt.Errorf("invalid label value %q: %s", value, strings.Join(messages, "; "))
	}
	return nil
}

// ValidateLabels checks each key and value, reporting the first error in key
// order. It does not impose a count or aggregate size limit.
func ValidateLabels(labels map[string]string) error {
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if err := ValidateLabelKey(key); err != nil {
			return err
		}
		if err := ValidateLabelValue(labels[key]); err != nil {
			return err
		}
	}
	return nil
}
