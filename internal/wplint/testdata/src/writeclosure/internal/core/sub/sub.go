// Package sub is a lower domain package under internal/core used to test
// cross-package fact propagation in writeclosure (WP-2042).
package sub

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/smtp"

	"writeclosure/internal/core/kernel"
)

func SendNetDial() { // want SendNetDial:"effect:a network dial\\(SendNetDial->Dial\\)"
	_, _ = net.Dial("tcp", "example.invalid:80")
}

func SendNetDialer(ctx context.Context) { // want SendNetDialer:"effect:a network dial\\(SendNetDialer->DialContext\\)"
	_, _ = (&net.Dialer{}).DialContext(ctx, "tcp", "example.invalid:80")
}

func SendTLSDial(ctx context.Context) { // want SendTLSDial:"effect:a TLS dial\\(SendTLSDial->DialContext\\)"
	_, _ = (&tls.Dialer{}).DialContext(ctx, "tcp", "example.invalid:443")
}

func SendSMTP() { // want SendSMTP:"effect:an SMTP call\\(SendSMTP->Dial\\)"
	_, _ = smtp.Dial("example.invalid:25")
}

func WriteSub(ctx context.Context, k *kernel.Kernel) error { // want WriteSub:"nested_write\\(WriteSub->Kernel.Write\\)"
	return k.Write(ctx, nil, func(t *kernel.Tx) error { return nil })
}

func AuditSub(ctx context.Context, k *kernel.Kernel) { // want AuditSub:"nested_write\\(AuditSub->Kernel.Audit\\)"
	k.Audit(ctx, nil)
}

func GuardedWrite(ctx context.Context, k *kernel.Kernel, q any) error { // want GuardedWrite:"nested_write\\(GuardedWrite->Kernel.Write;guard=2\\)"
	if _, ok := q.(*kernel.Tx); ok {
		return nil
	}
	return k.Write(ctx, nil, func(t *kernel.Tx) error { return nil })
}

func WithTx(ctx context.Context, k *kernel.Kernel, f func(*kernel.Tx) error) error { // want WithTx:"write_sink\\(2\\)"
	return k.Write(ctx, nil, f)
}

func BadCallback(t *kernel.Tx) error { // want BadCallback:"effect:an HTTP call\\(BadCallback->Get\\)"
	_, _ = http.Get("http://example.invalid")
	return nil
}

func PureHelper() int { return 42 }
