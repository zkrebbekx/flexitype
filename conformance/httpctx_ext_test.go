package conformance_test

import (
	"context"
	"net/http"
)

// httpGet sends a GET with a context, which a bare client.Get cannot carry.
func httpGet(c *http.Client, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, err
	}
	return c.Do(req)
}
