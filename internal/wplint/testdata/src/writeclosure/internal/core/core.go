package core

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/smtp"
	"time"

	"writeclosure/internal/core/kernel"
	"writeclosure/internal/core/sub"
)

type Actor struct{}

// tx wraps the kernel's transaction, as core's does.
type tx struct{ *kernel.Tx }

type Service struct{ k *kernel.Kernel }

func (s *Service) write(ctx context.Context, a *Actor, f func(t *tx) error) error {
	if err := f(&tx{}); err != nil {
		return err
	}
	s.dispatch(ctx)
	return nil
}

func (s *Service) audit(ctx context.Context, a *Actor) {
	s.k.Audit(ctx, nil)
}

func (s *Service) dispatch(ctx context.Context) {}

func (s *Service) notify(msg string) {}

func (s *Service) goBG(f func()) { go f() }

func (s *Service) tell() { s.notify("x") }

// ensureGuarded writes on its own only when q is not already a *tx.
func (s *Service) ensureGuarded(ctx context.Context, q any) error {
	if _, ok := q.(*tx); ok {
		return nil
	}
	return s.write(ctx, nil, func(t *tx) error { return nil })
}

// ensureUnconditional always opens a write transaction.
func (s *Service) ensureUnconditional(ctx context.Context) error {
	return s.write(ctx, nil, func(t *tx) error { return nil })
}

func (s *Service) badMethodValue(t *kernel.Tx) error {
	s.notify("via method value")
	return nil
}

func (s *Service) goodMethodValue(t *kernel.Tx) error {
	t.Audit()
	return nil
}

func noteRead() {}

func (s *Service) Bad(ctx context.Context, a *Actor) error { // want Bad:"effect:a notification\\(Bad->notify\\)" Bad:"nested_write\\(Bad->Service.write\\)"
	return s.write(ctx, a, func(t *tx) error {
		s.notify("now")                                                       // want `a notification \(notify\) inside Service.write`
		s.tell()                                                              // want `tell reaches a notification \(tell → notify\)`
		_, _ = http.Get("http://example.invalid")                             // want `an HTTP call \(Get\) inside Service.write`
		s.goBG(func() { s.notify("later") })                                  // want `a notification \(notify\)`
		go s.notify("direct go")                                              // want `a notification \(notify\)`
		_, _ = net.Dial("tcp", "example.invalid:80")                          // want `a network dial \(Dial\) inside Service.write`
		_, _ = net.DialTimeout("tcp", "example.invalid:80", time.Second)      // want `a network dial \(DialTimeout\) inside Service.write`
		_, _ = (&net.Dialer{}).DialContext(ctx, "tcp", "example.invalid:80")  // want `a network dial \(DialContext\) inside Service.write`
		_, _ = (&tls.Dialer{}).DialContext(ctx, "tcp", "example.invalid:443") // want `a TLS dial \(DialContext\) inside Service.write`
		_, _ = smtp.Dial("example.invalid:25")                                // want `an SMTP call \(Dial\) inside Service.write`
		sub.SendNetDial()                                                     // want `SendNetDial reaches a network dial \(SendNetDial → Dial\) inside Service.write`
		sub.SendSMTP()                                                        // want `SendSMTP reaches an SMTP call \(SendSMTP → Dial\) inside Service.write`
		return nil
	})
}

func (s *Service) BadNested(ctx context.Context, a *Actor) error { // want BadNested:"nested_write\\(BadNested->Service.write\\)"
	return s.write(ctx, a, func(t *tx) error {
		_ = s.k.Write(ctx, nil, func(kt *kernel.Tx) error { return nil })        // want `nested write \(Kernel.Write\) inside Service.write`
		_ = s.k.WriteSkip(ctx, nil, 1, func(kt *kernel.Tx) error { return nil }) // want `nested write \(Kernel.WriteSkip\) inside Service.write`
		s.k.Audit(ctx, nil)                                                      // want `nested write \(Kernel.Audit\) inside Service.write`
		s.audit(ctx, a)                                                          // want `nested write \(Service.audit\) inside Service.write`
		_ = s.ensureUnconditional(ctx)                                           // want `ensureUnconditional opens a nested write \(ensureUnconditional → Service.write\) inside Service.write`
		_ = s.ensureGuarded(ctx, nil)                                            // want `ensureGuarded opens a nested write \(ensureGuarded → Service.write\) inside Service.write`
		_ = sub.WriteSub(ctx, s.k)                                               // want `WriteSub opens a nested write \(WriteSub → Kernel.Write\) inside Service.write`
		sub.AuditSub(ctx, s.k)                                                   // want `AuditSub opens a nested write \(AuditSub → Kernel.Audit\) inside Service.write`
		_ = sub.GuardedWrite(ctx, s.k, nil)                                      // want `GuardedWrite opens a nested write \(GuardedWrite → Kernel.Write\) inside Service.write`
		return nil
	})
}

func (s *Service) BadNonFuncLit(ctx context.Context, a *Actor) error { // want BadNonFuncLit:"effect:a notification\\(BadNonFuncLit->notify\\)" BadNonFuncLit:"nested_write\\(BadNonFuncLit->Kernel.Write\\)"
	_ = s.k.Write(ctx, nil, s.badMethodValue) // want `badMethodValue reaches a notification \(badMethodValue → notify\) inside Kernel.Write`
	_ = s.k.Write(ctx, nil, sub.BadCallback)  // want `BadCallback reaches an HTTP call \(BadCallback → Get\) inside Kernel.Write`
	fn := func(t *kernel.Tx) error {
		s.notify("via local var") // want `a notification \(notify\) inside Kernel.Write`
		return nil
	}
	_ = s.k.Write(ctx, nil, fn)
	var mv func(*kernel.Tx) error
	mv = s.badMethodValue
	_ = s.k.Write(ctx, nil, mv) // want `badMethodValue reaches a notification \(badMethodValue → notify\) inside Kernel.Write`
	return sub.WithTx(ctx, s.k, func(t *kernel.Tx) error {
		s.notify("via cross-pkg sink") // want `a notification \(notify\) inside WithTx`
		return nil
	})
}

func (s *Service) Good(ctx context.Context, a *Actor) error { // want Good:"effect:a notification\\(Good->notify\\)" Good:"nested_write\\(Good->Service.write\\)"
	if err := s.write(ctx, a, func(t *tx) error {
		if err := s.ensureGuarded(ctx, t); err != nil {
			return err
		}
		if err := sub.GuardedWrite(ctx, s.k, t.Tx); err != nil {
			return err
		}
		t.Audit()
		_ = sub.PureHelper()
		s.goBG(noteRead)
		s.goBG(func() { noteRead() })
		s.goBG(func() { _ = s.k.Write(ctx, nil, func(*kernel.Tx) error { return nil }) })
		go func() { _ = s.k.Write(ctx, nil, func(*kernel.Tx) error { return nil }) }()
		go func() { _ = sub.WriteSub(ctx, s.k) }()
		go sub.AuditSub(ctx, s.k)
		return nil
	}); err != nil {
		return err
	}
	if err := s.k.Write(ctx, nil, s.goodMethodValue); err != nil {
		return err
	}
	s.notify("after the commit")
	return nil
}

func (s *Service) Waived(ctx context.Context, a *Actor) error { // want Waived:"effect:a notification\\(Waived->notify\\)" Waived:"nested_write\\(Waived->Service.write\\)"
	return s.write(ctx, a, func(t *tx) error {
		//wplint:ignore writeclosure a test of the waiver
		s.notify("now")
		return nil
	})
}

// Wrapped reaches the kernel's Part through core's tx and Write through the
// kernel, as core does now.
func (s *Service) Wrapped(ctx context.Context, a *Actor) error { // want Wrapped:"effect:a notification\\(Wrapped->notify\\)" Wrapped:"nested_write\\(Wrapped->Kernel.Write\\)"
	return s.k.Write(ctx, nil, func(kt *kernel.Tx) error {
		t := &tx{Tx: kt}
		return t.Part(ctx, func() error {
			s.notify("now") // want `a notification \(notify\) inside Kernel.Write`
			return nil
		})
	})
}
