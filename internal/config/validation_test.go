package config

import "testing"

func TestPortValidation(t *testing.T) {
	for _, test := range []struct {
		value string
		valid bool
	}{
		{"1", true},
		{"22", true},
		{"65535", true},
		{"0", false},
		{"65536", false},
		{"22a", false},
		{"", false},
	} {
		if got := isValidPort(test.value); got != test.valid {
			t.Errorf("isValidPort(%q) = %v, want %v", test.value, got, test.valid)
		}
	}
}
