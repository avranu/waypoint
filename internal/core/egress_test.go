package core

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestEgressPolicy(t *testing.T) {
	def, strict, local := EgressPolicy{}, EgressPolicy{BlockPrivate: true}, EgressPolicy{AllowLoopback: true}
	for _, tc := range []struct {
		ip                 string
		def, strict, local bool
	}{
		{"8.8.8.8", true, true, true},
		{"10.9.0.5", true, false, true},
		{"192.168.1.10", true, false, true},
		{"100.81.30.79", true, false, true},
		{"fd00::1", true, false, true},
		{"127.0.0.1", false, false, true},
		{"::1", false, false, true},
		{"::ffff:127.0.0.1", false, false, true},
		{"169.254.169.254", false, false, false},
		{"fe80::1", false, false, false},
		{"0.0.0.0", false, false, false},
		{"224.0.0.1", false, false, false},
		{"64:ff9b::a9fe:a9fe", false, false, false},
		{"64:ff9b:1:a9fe:a9:fe00::", false, false, false},
		{"2002:a9fe:a9fe::1", false, false, false},
		{"64:ff9b::7f00:1", false, false, true},
		{"64:ff9b::a02:5", true, false, true},
		{"64:ff9b::808:808", true, true, true},
	} {
		ip := netip.MustParseAddr(tc.ip)
		if got := def.allowed(ip); got != tc.def {
			t.Errorf("default %s = %v", tc.ip, got)
		}
		if got := strict.allowed(ip); got != tc.strict {
			t.Errorf("block-private %s = %v", tc.ip, got)
		}
		if got := local.allowed(ip); got != tc.local {
			t.Errorf("allow-loopback %s = %v", tc.ip, got)
		}
	}
}

func TestWebhookDeliveryAndEgress(t *testing.T) {
	e := newEnv(t)
	p := e.project(e.admin, "Hooks", "")
	var gotSig, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotSig, gotBody = r.Header.Get("X-Waypoint-Signature"), string(b)
	}))
	defer srv.Close()
	redirect := httptest.NewServer(http.RedirectHandler(srv.URL, http.StatusFound))
	defer redirect.Close()
	secret := "s3cret"
	h, err := e.s.CreateWebhook(e.ctx, e.admin, p.Key, WebhookInput{URL: &srv.URL, Secret: &secret})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.TestWebhook(e.ctx, e.admin, h.ID); PublicError(err) != "that address is not allowed" {
		t.Fatalf("loopback webhook: %v (%q)", err, PublicError(err))
	}
	e.s.http = EgressPolicy{AllowLoopback: true}.client(0)
	if _, err := e.s.TestWebhook(e.ctx, e.admin, h.ID); err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(gotBody))
	if gotSig != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
		t.Errorf("signature %q", gotSig)
	}
	gotBody = ""
	if _, err := e.s.UpdateWebhook(e.ctx, e.admin, h.ID, WebhookInput{URL: &redirect.URL}); err != nil {
		t.Fatal(err)
	}
	if code, err := e.s.TestWebhook(e.ctx, e.admin, h.ID); code != http.StatusFound || err == nil || gotBody != "" {
		t.Errorf("redirect followed: code %d err %v body %q", code, err, gotBody)
	}
}

// A model's answer may stream for longer than any fixed limit: the stream
// client bounds the wait for the headers, and the request's context the
// rest, and checks addresses like the others.
func TestEgressStreamClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow-headers" {
			time.Sleep(1500 * time.Millisecond)
		}
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		for range 3 {
			time.Sleep(300 * time.Millisecond)
			io.WriteString(w, "chunk\n")
			w.(http.Flusher).Flush()
		}
	}))
	defer srv.Close()
	// Margins are wide so a loaded CI machine can't miss the immediate
	// headers: the body (900ms) outlasts the header limit (750ms), late
	// headers (1.5s) don't, and the context deadline (300ms) cuts the body.
	c := EgressPolicy{AllowLoopback: true}.streamClient(750 * time.Millisecond)
	if c.Timeout != 0 {
		t.Errorf("Timeout = %v, want none", c.Timeout)
	}
	get := func(ctx context.Context, path string) (string, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
		resp, err := c.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return string(b), err
	}
	if body, err := get(context.Background(), "/"); err != nil || body != "chunk\nchunk\nchunk\n" {
		t.Errorf("streamed body = %q, %v", body, err)
	}
	if _, err := get(context.Background(), "/slow-headers"); err == nil {
		t.Error("late headers were waited for")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := get(ctx, "/"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("past the deadline: %v", err)
	}
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	if _, err := (EgressPolicy{}).streamClient(time.Second).Do(req); !errors.Is(err, ErrEgressBlocked) {
		t.Errorf("loopback: %v", err)
	}
}

// pipeListener is an in-memory net.Listener backed by net.Pipe so synctest
// controls all timers and goroutines deterministically.
type pipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{ch: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443} }

func (l *pipeListener) dial(ctx context.Context) (net.Conn, net.Conn, error) {
	c1, c2 := net.Pipe()
	select {
	case l.ch <- c2:
		return c1, c2, nil
	case <-l.closed:
		c1.Close()
		c2.Close()
		return nil, nil, net.ErrClosed
	case <-ctx.Done():
		c1.Close()
		c2.Close()
		return nil, nil, ctx.Err()
	}
}

// blackholeConn forwards Read/Write to its underlying net.Conn until drop() is
// called, after which reads hang without FIN/RST and writes silently sink,
// simulating dropped router NAT/conntrack state.
type blackholeConn struct {
	net.Conn
	dropped  atomic.Bool
	dropCh   chan struct{}
	closedCh chan struct{}
	dropOnce sync.Once
	closeOne sync.Once
}

func newBlackholeConn(c net.Conn) *blackholeConn {
	return &blackholeConn{Conn: c, dropCh: make(chan struct{}), closedCh: make(chan struct{})}
}

func (b *blackholeConn) drop() {
	b.dropOnce.Do(func() {
		b.dropped.Store(true)
		close(b.dropCh)
	})
}

func (b *blackholeConn) Read(p []byte) (int, error) {
	if b.dropped.Load() {
		<-b.closedCh
		return 0, net.ErrClosed
	}
	type res struct {
		n   int
		err error
	}
	ch := make(chan res, 1)
	go func() {
		n, err := b.Conn.Read(p)
		ch <- res{n, err}
	}()
	select {
	case r := <-ch:
		return r.n, r.err
	case <-b.dropCh:
		<-b.closedCh
		_ = b.Conn.Close()
		<-ch
		return 0, net.ErrClosed
	case <-b.closedCh:
		_ = b.Conn.Close()
		<-ch
		return 0, net.ErrClosed
	}
}

func (b *blackholeConn) Write(p []byte) (int, error) {
	if b.dropped.Load() {
		select {
		case <-b.closedCh:
			return 0, net.ErrClosed
		default:
			return len(p), nil
		}
	}
	return b.Conn.Write(p)
}

func (b *blackholeConn) Close() error {
	b.closeOne.Do(func() { close(b.closedCh) })
	return b.Conn.Close()
}

// WP-2217: a half-open pooled HTTP/2 connection (dropped without TCP FIN/RST,
// as after a router VIP failover) must be evicted by HTTP/2 PING health checks
// within ~45s so subsequent requests dial a fresh socket and succeed instead
// of pinning for ~15m.
func TestEgressHTTP2BlackholeRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pl := newPipeListener()
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "ok")
		}))
		srv.Listener = pl
		srv.EnableHTTP2 = true
		srv.StartTLS()
		defer srv.Close()

		c := EgressPolicy{AllowLoopback: true}.client(2 * time.Second)
		tr := c.Transport.(*http.Transport)
		tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()

		var mu sync.Mutex
		var conns []*blackholeConn
		var serverConns []net.Conn
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			clientSide, serverSide, err := pl.dial(ctx)
			if err != nil {
				return nil, err
			}
			bh := newBlackholeConn(clientSide)
			mu.Lock()
			conns = append(conns, bh)
			serverConns = append(serverConns, serverSide)
			mu.Unlock()
			return bh, nil
		}
		defer func() {
			c.CloseIdleConnections()
			mu.Lock()
			for _, bh := range conns {
				_ = bh.Close()
			}
			for _, sc := range serverConns {
				_ = sc.Close()
			}
			mu.Unlock()
		}()

		get := func() (int, error) {
			resp, err := c.Get(srv.URL)
			if err != nil {
				return 0, err
			}
			defer resp.Body.Close()
			_, _ = io.ReadAll(resp.Body)
			return resp.ProtoMajor, nil
		}

		// First request establishes a pooled HTTP/2 connection.
		proto, err := get()
		if err != nil || proto != 2 {
			t.Fatalf("first request: proto=%d err=%v, want HTTP/2 success", proto, err)
		}
		mu.Lock()
		first := conns[0]
		mu.Unlock()

		// Blackhole conn 1 (no FIN/RST) while idle; HTTP/2 health checks must
		// detect the dead socket and replace it within 50s.
		first.drop()
		time.Sleep(50 * time.Second)

		proto, err = get()
		if err != nil || proto != 2 {
			t.Fatalf("after idle blackhole: proto=%d err=%v, want recovery on fresh HTTP/2 conn", proto, err)
		}
		mu.Lock()
		nConns := len(conns)
		second := conns[len(conns)-1]
		mu.Unlock()
		if nConns < 2 {
			t.Fatalf("dials = %d, want >= 2 after evicting blackholed conn", nConns)
		}

		// Also verify recovery when a request hits a freshly blackholed socket
		// before ReadIdleTimeout elapses: the in-flight call times out, then
		// the PING health check evicts the dead socket so later calls recover.
		second.drop()
		if _, err := get(); err == nil {
			t.Fatal("request on freshly blackholed conn unexpectedly succeeded")
		}
		time.Sleep(50 * time.Second)
		proto, err = get()
		if err != nil || proto != 2 {
			t.Fatalf("after active blackhole: proto=%d err=%v, want recovery on fresh HTTP/2 conn", proto, err)
		}
	})
}
