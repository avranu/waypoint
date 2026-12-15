package decide

import (
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DecisionsV1Config sets up an OpenAI/LiteLLM-style gateway's
// POST /v1/decisions endpoint, which takes the same typed questions as
// System One under the gateway's own path and key.
type DecisionsV1Config struct {
	Name    string
	BaseURL string
	// Path is the endpoint under BaseURL; "/v1/decisions" when empty (or
	// "/decisions" when BaseURL's path already ends in "/v1").
	Path            string
	APIKey          string
	DefaultModel    string
	Paid            bool
	FlattenCriteria bool
	AllowLoopback   bool
	MaxPerChunk     int
	Timeout         time.Duration
	HTTP            *http.Client
}

// DecisionsV1Adapter asks a /v1/decisions endpoint.
type DecisionsV1Adapter struct{ *httpDecider }

// NewDecisionsV1Adapter checks cfg's endpoint and returns the adapter.
func NewDecisionsV1Adapter(cfg DecisionsV1Config) (*DecisionsV1Adapter, error) {
	if cfg.Path == "" {
		cfg.Path = "/v1/decisions"
		if u, err := url.Parse(strings.TrimSpace(cfg.BaseURL)); err == nil {
			if strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/v1") {
				cfg.Path = "/decisions"
			}
		}
	}
	if cfg.Name == "" {
		cfg.Name = "decisions-v1"
	}
	d, err := newHTTPDecider(cfg.Name, cfg.BaseURL, cfg.Path, cfg.APIKey, cfg.DefaultModel, cfg.Paid, cfg.FlattenCriteria, cfg.AllowLoopback, cfg.MaxPerChunk, cfg.Timeout, cfg.HTTP)
	if err != nil {
		return nil, err
	}
	return &DecisionsV1Adapter{d}, nil
}
