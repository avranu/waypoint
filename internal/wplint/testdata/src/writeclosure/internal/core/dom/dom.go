// Package dom is a domain under internal/core: its Service writes through the
// kernel, and the rule follows it there.
package dom

import (
	"context"
	"net/http"

	"writeclosure/internal/core/email"
	"writeclosure/internal/core/kernel"
	"writeclosure/internal/core/sub"
)

type Service struct {
	k      *kernel.Kernel
	mailer *email.Mailer
}

func (s *Service) write(ctx context.Context, a *kernel.Actor, f func(t *kernel.Tx) error) error {
	return s.k.Write(ctx, a, f)
}

func (s *Service) notify(msg string) {}

func (s *Service) tell() { s.notify("x") }

func (s *Service) Bad(ctx context.Context, a *kernel.Actor) error { // want Bad:"effect:a notification\\(Bad->notify\\)" Bad:"nested_write\\(Bad->Service.write\\)"
	return s.write(ctx, a, func(t *kernel.Tx) error {
		s.notify("now")                           // want `a notification \(notify\) inside Service.write`
		s.tell()                                  // want `tell reaches a notification \(tell → notify\) inside Service.write`
		_, _ = http.Get("http://example.invalid") // want `an HTTP call \(Get\) inside Service.write`
		sub.SendNetDialer(ctx)                    // want `SendNetDialer reaches a network dial \(SendNetDialer → DialContext\) inside Service.write`
		sub.SendTLSDial(ctx)                      // want `SendTLSDial reaches a TLS dial \(SendTLSDial → DialContext\) inside Service.write`
		return nil
	})
}

// BadDirect writes through the kernel and not through a helper.
func (s *Service) BadDirect(ctx context.Context, a *kernel.Actor) error { // want BadDirect:"effect:a notification\\(BadDirect->notify\\)" BadDirect:"nested_write\\(BadDirect->Kernel.Write\\)"
	return s.k.Write(ctx, a, func(t *kernel.Tx) error {
		s.notify("now") // want `a notification \(notify\) inside Kernel.Write`
		return nil
	})
}

func (s *Service) BadSkip(ctx context.Context, a *kernel.Actor) error { // want BadSkip:"effect:a notification\\(BadSkip->notify\\)" BadSkip:"nested_write\\(BadSkip->Kernel.WriteSkip\\)"
	return s.k.WriteSkip(ctx, a, 1, func(t *kernel.Tx) error {
		s.notify("now") // want `a notification \(notify\) inside Kernel.WriteSkip`
		return nil
	})
}

// BadPart runs the call in a part of the transaction, still before the commit.
func (s *Service) BadPart(ctx context.Context, a *kernel.Actor) error { // want BadPart:"effect:a notification\\(BadPart->notify\\)" BadPart:"nested_write\\(BadPart->Service.write\\)"
	return s.write(ctx, a, func(t *kernel.Tx) error {
		return t.Part(ctx, func() error {
			s.notify("now") // want `a notification \(notify\) inside Service.write`
			return nil
		})
	})
}

func (s *Service) Good(ctx context.Context, a *kernel.Actor) error { // want Good:"effect:a notification\\(Good->notify\\)" Good:"nested_write\\(Good->Kernel.Write\\)"
	if err := s.k.Write(ctx, a, func(t *kernel.Tx) error { return nil }); err != nil {
		return err
	}
	s.notify("after the commit")
	return nil
}

// BadMail sends an email before the commit.
func (s *Service) BadMail(ctx context.Context, a *kernel.Actor) error { // want BadMail:"effect:an email\\(BadMail->Send\\)" BadMail:"nested_write\\(BadMail->Service.write\\)"
	return s.write(ctx, a, func(t *kernel.Tx) error {
		return s.mailer.Send(ctx, "a@example.invalid", "s", "b") // want `an email \(Send\) inside Service.write`
	})
}
