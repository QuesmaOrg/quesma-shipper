package common

import "testing"

func TestValidateManagedServerRequiresCleanHTTPS(t *testing.T) {
	valid := []string{
		"https://fleet.example",
		"https://fleet.example:8443",
		"https://fleet.example/api",
		"https://管理.example",
	}
	for _, raw := range valid {
		if err := ValidateManagedServer(raw); err != nil {
			t.Errorf("valid managed server %q rejected: %v", raw, err)
		}
	}

	invalid := []string{
		"",
		"http://fleet.example",
		"http://127.0.0.1:8099",
		"http://localhost:8099",
		"ftp://fleet.example",
		"https://user:pass@fleet.example",
		"https://fleet.example?grant=1",
		"https://fleet.example#frag",
		"https://*.fleet.example",
		"https:///only-path",
		"mailto:admin@example.com",
	}
	for _, raw := range invalid {
		if err := ValidateManagedServer(raw); err == nil {
			t.Errorf("invalid managed server %q was accepted", raw)
		}
	}
}
