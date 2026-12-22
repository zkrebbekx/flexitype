package httpapi

import (
	"context"
	"io"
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

// httpPost sends a POST with a context, which a bare client.Post cannot carry.
func httpPost(c *http.Client, url, contentType string, payload io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, payload)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	return c.Do(req)
}
