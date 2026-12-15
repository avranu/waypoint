package decide

import (
	"net/http"
	"time"
)

// SystemOneConfig sets up a System One (Jev) compatible decision endpoint.
type SystemOneConfig struct {
	Name    string
	BaseURL string
	// Path is the endpoint under BaseURL; "/systemone" when empty.
	Path         string
	APIKey       string
	DefaultModel string
	Paid         bool
	// FlattenCriteria sends a choice's criteria as plain strings ("" for no
	// gloss) instead of nullable ones, for servers (Ollama) that take no null.
	FlattenCriteria bool
	// AllowLoopback permits a local endpoint.
	AllowLoopback bool
	// MaxPerChunk is questions per request; MaxQuestionsPerCall when 0.
	MaxPerChunk int
	Timeout     time.Duration
	// HTTP is the client to send with, with the caller's egress guard; nil
	// for a plain one.
	HTTP *http.Client
}

// SystemOneAdapter asks a System One endpoint.
type SystemOneAdapter struct{ *httpDecider }

// NewSystemOneAdapter checks cfg's endpoint and returns the adapter.
func NewSystemOneAdapter(cfg SystemOneConfig) (*SystemOneAdapter, error) {
	if cfg.Path == "" {
		cfg.Path = "/systemone"
	}
	if cfg.Name == "" {
		cfg.Name = "systemone"
	}
	d, err := newHTTPDecider(cfg.Name, cfg.BaseURL, cfg.Path, cfg.APIKey, cfg.DefaultModel, cfg.Paid, cfg.FlattenCriteria, cfg.AllowLoopback, cfg.MaxPerChunk, cfg.Timeout, cfg.HTTP)
	if err != nil {
		return nil, err
	}
	return &SystemOneAdapter{d}, nil
}
