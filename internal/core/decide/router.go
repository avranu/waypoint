package decide

import (
	"context"
	"errors"
	"fmt"
	"reflect"
)

// ChainConfig sets what a chain may use.
type ChainConfig struct {
	// AllowPaid lets the chain call a backend whose Paid is true. Off, a
	// paid backend is skipped without a call.
	AllowPaid bool
}

// ChainDecider tries its backends in order and returns the first answer.
type ChainDecider struct {
	cfg      ChainConfig
	backends []Decider
}

// NewChainDecider chains backends, free ones first by the caller's order.
func NewChainDecider(cfg ChainConfig, backends ...Decider) *ChainDecider {
	return &ChainDecider{cfg: cfg, backends: backends}
}

func isNilDecider(b Decider) bool {
	if b == nil {
		return true
	}
	v := reflect.ValueOf(b)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func:
		return v.IsNil()
	}
	return false
}

func (c *ChainDecider) usable() []Decider {
	var out []Decider
	for _, b := range c.backends {
		if isNilDecider(b) || (b.Paid() && !c.cfg.AllowPaid) {
			continue
		}
		out = append(out, b)
	}
	return out
}

// Name is "chain".
func (c *ChainDecider) Name() string { return "chain" }

// Paid is whether a call may cost money: a paid backend is in the chain and allowed.
func (c *ChainDecider) Paid() bool {
	for _, b := range c.usable() {
		if b.Paid() {
			return true
		}
	}
	return false
}

// Decide asks each allowed backend in turn. ErrNoDecider when none is
// allowed; otherwise the backends' errors, joined, when all of them failed.
func (c *ChainDecider) Decide(ctx context.Context, req Request) (*Response, error) {
	u := c.usable()
	if len(u) == 0 {
		return nil, ErrNoDecider
	}
	var errs []error
	for _, b := range u {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		resp, err := b.Decide(ctx, req)
		if err == nil && resp == nil {
			err = errors.New("no response")
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", b.Name(), err))
			continue
		}
		resp.Backend = b.Name()
		resp.Paid = b.Paid()
		return resp, nil
	}
	return nil, errors.Join(errs...)
}
