package qwenclient

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"
)

const (
	// DefaultPoolConcurrency keeps Basalt contention low while overlapping decode.
	DefaultPoolConcurrency = 2
	// MaxSafePoolConcurrency is the upper bound unless AllowHighConcurrency is set.
	MaxSafePoolConcurrency = 4
	// DefaultPoolMaxKVFraction pauses launches when KV utilization reaches 85%.
	DefaultPoolMaxKVFraction = 0.85
	// DefaultPoolMinFreeSlots requires at least 1 free Basalt slot before dispatch.
	DefaultPoolMinFreeSlots = 1
	// DefaultPrefillStagger separates concurrent launches so cold prefills do not
	// pile up and stall active decoders on eshu.
	DefaultPrefillStagger = 500 * time.Millisecond
	// DefaultBackpressureWaitMax caps how long Acquire waits for server headroom.
	DefaultBackpressureWaitMax = 30 * time.Second
	// DefaultBackpressurePollInterval is the initial backoff between /metrics checks.
	DefaultBackpressurePollInterval = 250 * time.Millisecond
	maxBackpressurePollInterval     = 2 * time.Second
)

// ErrBackpressureTimeout is returned when server slot/KV headroom does not
// recover within PoolConfig.BackpressureWaitMax.
var ErrBackpressureTimeout = errors.New("qwenclient: timed out waiting for server backpressure headroom")

// PoolConfig configures bounded concurrency, KV/slot backpressure gating, and
// prefill staggering for a Pool.
type PoolConfig struct {
	MaxConcurrency           int
	AllowHighConcurrency     bool
	MaxKVFraction            float64
	MinFreeSlots             int
	PrefillStagger           time.Duration
	DisablePrefillStagger    bool
	DisableBackpressure      bool
	BackpressureWaitMax      time.Duration
	BackpressurePollInterval time.Duration
}

// Pool wraps a *Client with bounded concurrency, prefill staggering, and
// optional /metrics backpressure checks before dispatching work.
type Pool struct {
	client *Client
	cfg    PoolConfig
	sem    chan struct{}

	staggerMu  sync.Mutex
	lastLaunch time.Time
}

// NewPool creates a backpressure-aware bounded concurrency pool around client.
func NewPool(client *Client, cfg PoolConfig) (*Pool, error) {
	if client == nil {
		return nil, fmt.Errorf("%w: pool client must not be nil", ErrInvalidConfig)
	}

	resolved := normalizePoolConfig(cfg)
	return &Pool{
		client: client,
		cfg:    resolved,
		sem:    make(chan struct{}, resolved.MaxConcurrency),
	}, nil
}

func normalizePoolConfig(cfg PoolConfig) PoolConfig {
	out := cfg
	if out.MaxConcurrency <= 0 {
		out.MaxConcurrency = DefaultPoolConcurrency
	}
	if !out.AllowHighConcurrency && out.MaxConcurrency > MaxSafePoolConcurrency {
		out.MaxConcurrency = MaxSafePoolConcurrency
	}
	if math.IsNaN(out.MaxKVFraction) || out.MaxKVFraction <= 0 || out.MaxKVFraction > 1 {
		out.MaxKVFraction = DefaultPoolMaxKVFraction
	}
	if out.MinFreeSlots <= 0 {
		out.MinFreeSlots = DefaultPoolMinFreeSlots
	}
	if out.DisablePrefillStagger {
		out.PrefillStagger = 0
	} else if out.PrefillStagger <= 0 {
		out.PrefillStagger = DefaultPrefillStagger
	}
	if out.BackpressureWaitMax <= 0 {
		out.BackpressureWaitMax = DefaultBackpressureWaitMax
	}
	if out.BackpressurePollInterval <= 0 {
		out.BackpressurePollInterval = DefaultBackpressurePollInterval
	}
	return out
}

// Client returns the underlying Qwen4 client.
func (p *Pool) Client() *Client { return p.client }

// Config returns the normalized PoolConfig.
func (p *Pool) Config() PoolConfig { return p.cfg }

// Acquire acquires a concurrency slot, waits for /metrics headroom (when
// enabled), and enforces prefill staggering before returning an idempotent
// release callback.
func (p *Pool) Acquire(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	select {
	case p.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	var once sync.Once
	release := func() {
		once.Do(func() {
			<-p.sem
		})
	}

	if !p.cfg.DisableBackpressure {
		if err := p.waitForHeadroom(ctx); err != nil {
			release()
			return nil, err
		}
	}

	if err := p.applyPrefillStagger(ctx); err != nil {
		release()
		return nil, err
	}

	return release, nil
}

func (p *Pool) waitForHeadroom(ctx context.Context) error {
	deadline := time.Now().Add(p.cfg.BackpressureWaitMax)
	backoff := p.cfg.BackpressurePollInterval
	var lastReason string
	var lastErr error

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		snap, err := p.client.Metrics(ctx)
		if err == nil {
			ok, reason := evaluateMetricsHeadroom(snap, p.cfg.MinFreeSlots, p.cfg.MaxKVFraction)
			if ok {
				return nil
			}
			lastReason = reason
			lastErr = nil
		} else {
			lastErr = err
			lastReason = err.Error()
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			if lastErr != nil {
				return fmt.Errorf("%w: last metrics error: %v", ErrBackpressureTimeout, lastErr)
			}
			return fmt.Errorf("%w: %s", ErrBackpressureTimeout, lastReason)
		}

		wait := backoff
		if wait > remaining {
			wait = remaining
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}

		backoff *= 2
		if backoff > maxBackpressurePollInterval {
			backoff = maxBackpressurePollInterval
		}
	}
}

func (p *Pool) applyPrefillStagger(ctx context.Context) error {
	if p.cfg.PrefillStagger <= 0 {
		return nil
	}

	p.staggerMu.Lock()
	defer p.staggerMu.Unlock()

	if !p.lastLaunch.IsZero() {
		wait := time.Until(p.lastLaunch.Add(p.cfg.PrefillStagger))
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	p.lastLaunch = time.Now()
	return nil
}

// FanOutResult pairs an input item with its output or error while preserving
// its original index in the FanOut input slice.
type FanOutResult[In any, Out any] struct {
	Index  int
	Input  In
	Output Out
	Err    error
}

// FanOut runs fn over items using pool's concurrency cap, backpressure gate,
// and prefill stagger. Results are always returned in the exact input order,
// respecting ctx cancellation and recovering from any individual item panics.
func FanOut[In any, Out any](
	ctx context.Context,
	pool *Pool,
	items []In,
	fn func(context.Context, *Client, In) (Out, error),
) []FanOutResult[In, Out] {
	results := make([]FanOutResult[In, Out], len(items))
	for i, item := range items {
		results[i] = FanOutResult[In, Out]{
			Index: i,
			Input: item,
		}
	}
	if len(items) == 0 {
		return results
	}
	if pool == nil {
		for i := range results {
			results[i].Err = fmt.Errorf("%w: pool must not be nil", ErrInvalidConfig)
		}
		return results
	}
	if fn == nil {
		for i := range results {
			results[i].Err = fmt.Errorf("%w: fan-out callback must not be nil", ErrInvalidConfig)
		}
		return results
	}

	var wg sync.WaitGroup
	for i, item := range items {
		if err := ctx.Err(); err != nil {
			results[i].Err = err
			continue
		}

		release, err := pool.Acquire(ctx)
		if err != nil {
			results[i].Err = err
			continue
		}

		wg.Add(1)
		go func(idx int, in In, done func()) {
			defer wg.Done()
			defer done()
			defer func() {
				if r := recover(); r != nil {
					results[idx].Err = fmt.Errorf("qwenclient: fan-out item %d panicked: %v", idx, r)
				}
			}()

			out, callErr := fn(ctx, pool.client, in)
			results[idx].Output = out
			results[idx].Err = callErr
		}(i, item, release)
	}
	wg.Wait()
	return results
}
