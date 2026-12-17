package notifications

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

func TestEndpointFormatting(t *testing.T) {
	endpoint := &Endpoint{
		name: "test-webhook",
		url:  "https://example.com/webhook/url-secret",
		EndpointConfig: EndpointConfig{
			Headers: http.Header{"Authorization": {"Bearer header-secret"}},
		},
	}

	if got, want := fmt.Sprint(endpoint), "endpoint{test-webhook}"; got != want {
		t.Errorf("formatted endpoint = %q, want %q", got, want)
	}

	data, err := json.Marshal(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), `"endpoint{test-webhook}"`; got != want {
		t.Errorf("endpoint JSON = %s, want %s", got, want)
	}
}
