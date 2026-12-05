package model

import (
	"net/http"
	"net/url"
	"strings"
	"time"
)

// externalHTTPClient freezes redirect behavior at Adapter construction. Agent
// credentials are scoped to the explicitly configured endpoint and are never
// replayed to a redirect target, even when a caller supplied its own client.
func externalHTTPClient(base *http.Client, timeout time.Duration) *http.Client {
	if base == nil {
		base = &http.Client{Timeout: timeout}
	}
	cloned := *base
	if cloned.Timeout <= 0 && timeout > 0 {
		cloned.Timeout = timeout
	}
	cloned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &cloned
}

func validExternalServiceOrigin(raw string) bool {
	value, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && value.Hostname() != "" && value.User == nil && value.RawQuery == "" && !value.ForceQuery && value.Fragment == "" &&
		(value.Path == "" || value.Path == "/") && (value.Scheme == "https" || value.Scheme == "http")
}

func validExternalEndpoint(raw string) bool {
	value, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && value.Hostname() != "" && value.User == nil && value.RawQuery == "" && !value.ForceQuery && value.Fragment == "" &&
		(value.Scheme == "https" || value.Scheme == "http")
}
