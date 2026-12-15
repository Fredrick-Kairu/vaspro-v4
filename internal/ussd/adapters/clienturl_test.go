package adapters_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/clock"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/egress"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/signing"
	"github.com/Fredrick-Kairu/vaspro-v4/internal/ussd/adapters"
)

var callAt = time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)

func clientURLs(insecure bool) *adapters.ClientURLs {
	return adapters.NewClientURLs(egress.Config{AllowInsecure: insecure}, clock.NewFake(callAt))
}

func answering(status int, body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
}

// TestClientURLs_Answers: an answer is CON or END and a screen; anything
// else is the URL failing (ErrAppFailed), which the caller treats as a
// miss: the failover, then the default message (task 11.5).
func TestClientURLs_Answers(t *testing.T) {
	c := clientURLs(true)
	for _, ok := range []struct {
		name, body string
		want       adapters.Answer
	}{
		{"continue", "CON Welcome\n1. Balance", adapters.Answer{Continue: true, Screen: "Welcome\n1. Balance"}},
		{"end", "END Thank you", adapters.Answer{Screen: "Thank you"}},
		{"end with nothing", "END", adapters.Answer{}},
		{"a trailing newline", "END Bye\n", adapters.Answer{Screen: "Bye"}},
		{"a long screen passes through", "CON " + strings.Repeat("a", 300), adapters.Answer{Continue: true, Screen: strings.Repeat("a", 300)}},
	} {
		srv := answering(200, ok.body)
		got, err := c.Call(context.Background(), adapters.AppRequest{URL: srv.URL, Body: []byte("x"), ContentType: "text/plain"})
		srv.Close()
		if err != nil || got != ok.want {
			t.Errorf("%s: %+v, %v; want %+v", ok.name, got, err, ok.want)
		}
	}
	for _, bad := range []struct {
		name   string
		status int
		body   string
	}{
		{"no marker", 200, "Welcome"},
		{"a lower-case marker", 200, "con Welcome"},
		{"CON with no screen", 200, "CON"},
		{"CON with only a space", 200, "CON "},
		{"empty", 200, ""},
		{"a server error", 500, "END Sorry"},
		{"not found", 404, "END Sorry"},
		{"a redirect, never followed", 302, ""},
		{"a redirect with a usable body", 302, "END Moved"},
		{"not modified", 304, "END cached"},
		{"over 4 KB", 200, "CON " + strings.Repeat("a", 4093)},
	} {
		srv := answering(bad.status, bad.body)
		_, err := c.Call(context.Background(), adapters.AppRequest{URL: srv.URL, Body: []byte("x"), ContentType: "text/plain"})
		srv.Close()
		if !errors.Is(err, adapters.ErrAppFailed) {
			t.Errorf("%s: %v, want ErrAppFailed", bad.name, err)
		}
	}
	srv := answering(200, "CON "+strings.Repeat("a", 4092))
	defer srv.Close()
	if _, err := c.Call(context.Background(), adapters.AppRequest{URL: srv.URL, Body: []byte("x"), ContentType: "text/plain"}); err != nil {
		t.Errorf("exactly 4 KB: %v", err)
	}
}

// TestClientURLs_Requests: the body passed as given; a callback signed
// (v1, the app's secret) so the client can check it came from VASPRO.
func TestClientURLs_Requests(t *testing.T) {
	type seen struct {
		method, ctype, ua, ts, sig string
		body                       []byte
	}
	got := make(chan seen, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- seen{r.Method, r.Header.Get("Content-Type"), r.Header.Get("User-Agent"),
			r.Header.Get(adapters.HeaderUSSDTimestamp), r.Header.Get(adapters.HeaderUSSDSignature), b}
		_, _ = io.WriteString(w, "END ok")
	}))
	defer srv.Close()
	c := clientURLs(true)

	body := []byte("sessionId=ATUid_1&serviceCode=%2A999%2A12%23&text=")
	if _, err := c.Call(context.Background(), adapters.AppRequest{URL: srv.URL, Body: body, ContentType: "application/x-www-form-urlencoded"}); err != nil {
		t.Fatal(err)
	}
	s := <-got
	if s.method != http.MethodPost || s.ctype != "application/x-www-form-urlencoded" || string(s.body) != string(body) || s.ts != "" || s.sig != "" || s.ua != adapters.USSDUserAgent {
		t.Fatalf("external: %+v", s)
	}

	secret := []byte("test-app-signing-secret-000000000000")
	if _, err := c.Call(context.Background(), adapters.AppRequest{URL: srv.URL, Body: body, ContentType: "application/x-www-form-urlencoded", Secret: secret}); err != nil {
		t.Fatal(err)
	}
	s = <-got
	if err := signing.VerifyV1(secret, s.ts, s.sig, s.body, callAt, 5*time.Minute); err != nil {
		t.Fatalf("callback's signature: %v (%+v)", err, s)
	}
	if err := signing.VerifyV1([]byte("another-secret-0000000000000000000"), s.ts, s.sig, s.body, callAt, 5*time.Minute); err == nil {
		t.Fatal("verified under another secret")
	}
}

func TestClientURLs_Refusals(t *testing.T) {
	srv := answering(200, "END hi")
	defer srv.Close()
	// Refused by the URL's check, before any address is dialled.
	if _, err := clientURLs(false).Call(context.Background(), adapters.AppRequest{URL: srv.URL, Body: []byte("x"), ContentType: "text/plain"}); !errors.Is(err, adapters.ErrAppFailed) || !strings.Contains(err.Error(), "https only") {
		t.Errorf("plain http in live: %v", err)
	}
	withCredentials := "https://user:pw@app.example.com/x" //nolint:gosec // G101: made-up credentials, to be refused
	if _, err := clientURLs(false).Call(context.Background(), adapters.AppRequest{URL: withCredentials, Body: []byte("x"), ContentType: "text/plain"}); !errors.Is(err, adapters.ErrAppFailed) || !strings.Contains(err.Error(), "no user name") {
		t.Errorf("credentials in the URL: %v", err)
	}
	if _, err := clientURLs(false).Call(context.Background(), adapters.AppRequest{URL: "https://localhost:1/x", Body: []byte("x"), ContentType: "text/plain"}); !errors.Is(err, adapters.ErrAppFailed) {
		t.Errorf("localhost: %v", err)
	}

	// The budget is the caller's deadline: a URL that misses it fails, and
	// the call returns at the deadline, not when the URL answers.
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer slow.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := clientURLs(true).Call(ctx, adapters.AppRequest{URL: slow.URL, Body: []byte("x"), ContentType: "text/plain"}); !errors.Is(err, adapters.ErrAppFailed) {
		t.Errorf("a URL past the deadline: %v", err)
	}
}

// TestClientURLs_APIAnswers: an api_call node's answer (task 11.4) is JSON:
// a branch, or a screen and whether it ends. Anything else fails, so the
// node's on_error (else the default message) follows.
func TestClientURLs_APIAnswers(t *testing.T) {
	c := clientURLs(true)
	for _, ok := range []struct {
		name, body string
		want       adapters.APIAnswer
	}{
		{"a branch", `{"branch":"ok"}`, adapters.APIAnswer{Branch: "ok"}},
		{"a screen that continues", `{"screen":"Your balance is 20","end":false}`, adapters.APIAnswer{Screen: "Your balance is 20", Continue: true}},
		{"a screen that ends", `{"screen":"Bye","end":true}`, adapters.APIAnswer{Screen: "Bye"}},
		{"an ending with no screen", `{"screen":"","end":true}`, adapters.APIAnswer{}},
		{"whitespace around it", " {\"branch\":\"ok\"}\n", adapters.APIAnswer{Branch: "ok"}},
	} {
		srv := answering(200, ok.body)
		got, err := c.CallAPI(context.Background(), adapters.AppRequest{URL: srv.URL, Body: []byte("{}"), ContentType: "application/json"})
		srv.Close()
		if err != nil || got != ok.want {
			t.Errorf("%s: %+v, %v; want %+v", ok.name, got, err, ok.want)
		}
	}
	for _, bad := range []struct {
		name   string
		status int
		body   string
	}{
		{"not JSON", 200, "CON Welcome"},
		{"both a branch and a screen", 200, `{"branch":"ok","screen":"x","end":true}`},
		{"neither", 200, `{}`},
		{"an empty branch", 200, `{"branch":""}`},
		{"a screen with no end", 200, `{"screen":"x"}`},
		{"a continuing screen with nothing on it", 200, `{"screen":"","end":false}`},
		{"an unknown field", 200, `{"branch":"ok","next":"x"}`},
		{"a branch not a string", 200, `{"branch":1}`},
		{"two objects", 200, `{"branch":"ok"}{"branch":"no"}`},
		{"null", 200, `null`},
		{"a server error", 500, `{"branch":"ok"}`},
		{"a redirect", 302, `{"branch":"ok"}`},
		{"over 4 KB", 200, `{"screen":"` + strings.Repeat("a", 4090) + `","end":true}`},
	} {
		srv := answering(bad.status, bad.body)
		_, err := c.CallAPI(context.Background(), adapters.AppRequest{URL: srv.URL, Body: []byte("{}"), ContentType: "application/json"})
		srv.Close()
		if !errors.Is(err, adapters.ErrAppFailed) {
			t.Errorf("%s: %v, want ErrAppFailed", bad.name, err)
		}
	}
	if _, err := clientURLs(false).CallAPI(context.Background(), adapters.AppRequest{URL: "https://localhost:1/x", Body: []byte("{}"), ContentType: "application/json"}); !errors.Is(err, adapters.ErrAppFailed) {
		t.Errorf("localhost: %v", err)
	}

	// Signed as a callback is: the body as sent, under the app's secret.
	got := make(chan [3]string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- [3]string{r.Header.Get(adapters.HeaderUSSDTimestamp), r.Header.Get(adapters.HeaderUSSDSignature), string(b)}
		_, _ = io.WriteString(w, `{"branch":"ok"}`)
	}))
	defer srv.Close()
	secret := []byte("test-app-signing-secret-000000000000")
	if _, err := c.CallAPI(context.Background(), adapters.AppRequest{URL: srv.URL, Body: []byte(`{"node":"balance"}`), ContentType: "application/json", Secret: secret}); err != nil {
		t.Fatal(err)
	}
	var s [3]string
	select {
	case s = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("the api_call never reached the URL")
	}
	if s[2] != `{"node":"balance"}` || signing.VerifyV1(secret, s[0], s[1], []byte(s[2]), callAt, 5*time.Minute) != nil {
		t.Fatalf("signature: %v", s)
	}
}
