package azure

import (
	"strings"
	"testing"
)

func TestNewParametersRejectsInvalidRetrySettings(t *testing.T) {
	base := map[string]any{"accountname": "acc1", "container": "c1"}

	invalid := []map[string]any{
		{"max_retries": -2},
		{"max_retries": -100},
		{"retry_delay": "-100ms"},
		{"retry_delay": "-1s"},
	}
	for _, extra := range invalid {
		params := map[string]any{}
		for k, v := range base {
			params[k] = v
		}
		for k, v := range extra {
			params[k] = v
		}
		if _, err := NewParameters(params); err == nil {
			t.Fatalf("expected error for parameters %v, got none", params)
		}
	}

	// -1 is the documented "disable retries" value and a zero delay is
	// harmless, so both must keep working.
	valid := []map[string]any{
		{"max_retries": -1},
		{"max_retries": 3, "retry_delay": "0s"},
	}
	for _, extra := range valid {
		params := map[string]any{}
		for k, v := range base {
			params[k] = v
		}
		for k, v := range extra {
			params[k] = v
		}
		if _, err := NewParameters(params); err != nil {
			t.Fatalf("unexpected error for parameters %v: %v", params, err)
		}
	}
}

func TestNewRejectsInvalidRetrySettings(t *testing.T) {
	// Callers constructing DriverParameters directly bypass NewParameters,
	// so New must apply the same validation before touching Azure.
	for _, tc := range []struct {
		params *DriverParameters
		want   string
	}{
		{&DriverParameters{MaxRetries: -2, RetryDelay: "100ms"}, "max_retries"},
		{&DriverParameters{MaxRetries: 3, RetryDelay: "-100ms"}, "retry_delay"},
	} {
		_, err := New(t.Context(), tc.params)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("expected %s error for parameters %+v, got %v", tc.want, tc.params, err)
		}
	}
}
