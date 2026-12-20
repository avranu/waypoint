package core

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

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
	e.s.http = EgressPolicy{AllowLoopback: true}.Client(0)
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
