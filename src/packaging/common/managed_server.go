package common

import (
	"fmt"
	"net/url"
	"strings"
)

// ValidateManagedServer enforces https-only server URLs for MDM and Windows Group Policy
// enrollment, rejecting userinfo, queries, fragments, and plaintext http even on loopback.
func ValidateManagedServer(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("managed Server URL does not parse: %w", err)
	}
	switch {
	case u.Opaque != "":
		return fmt.Errorf("managed Server URL must be a hierarchical https URL")
	case !strings.EqualFold(u.Scheme, "https"):
		return fmt.Errorf("managed Server URL must use https")
	case u.Host == "", u.Hostname() == "":
		return fmt.Errorf("managed Server URL names no host")
	case u.User != nil:
		return fmt.Errorf("managed Server URL must not carry user information")
	case u.RawQuery != "", u.ForceQuery:
		return fmt.Errorf("managed Server URL must not carry a query string")
	case u.Fragment != "", u.RawFragment != "":
		return fmt.Errorf("managed Server URL must not carry a fragment")
	case strings.Contains(u.Hostname(), "*"):
		return fmt.Errorf("managed Server URL must not be a wildcard host")
	}
	return nil
}
