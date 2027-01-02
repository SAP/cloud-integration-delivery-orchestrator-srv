// Package resource provides shared structural constraints for application
// resources, independent of their document format or persistence model.
package resource

import (
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/api/validate/content"
	"k8s.io/apimachinery/pkg/util/validation"
)

// uuidLowerRegex enforces canonical lowercase RFC 4122 UUIDs (as issued by CF v3).
var uuidLowerRegex = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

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

// ValidateUUID checks that value is a canonical lowercase 36-character UUID.
// Consistent with ValidateName and ValidateLabels, it never trims or mutates input.
func ValidateUUID(field, value string) error {
	if value == "" {
		return fmt.Errorf("%s is required", field)
	}
	if !uuidLowerRegex.MatchString(value) {
		return fmt.Errorf("invalid %s %q: must be a lowercase canonical UUID", field, value)
	}
	return nil
}

// ValidateCfEndpoint validates a CF API endpoint URL (http/https scheme,
// non-empty host, no userinfo/query/fragment) and returns the canonical
// lowercase scheme+host without trailing slashes.
func ValidateCfEndpoint(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("cfApiEndpoint is required")
	}
	if strings.TrimSpace(raw) != raw {
		return "", fmt.Errorf("invalid cfApiEndpoint %q: leading or trailing whitespace is not allowed", raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid cfApiEndpoint %q: %w", raw, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", fmt.Errorf("invalid cfApiEndpoint %q: scheme must be https or http", raw)
	}
	if u.Host == "" {
		return "", fmt.Errorf("invalid cfApiEndpoint %q: host is required", raw)
	}
	if u.User != nil {
		return "", fmt.Errorf("invalid cfApiEndpoint %q: userinfo is not allowed", raw)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("invalid cfApiEndpoint %q: query and fragment are not allowed", raw)
	}
	u.Scheme = scheme
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	if u.Path != "" {
		return "", fmt.Errorf("invalid cfApiEndpoint %q: path is not allowed", raw)
	}
	return u.String(), nil
}
