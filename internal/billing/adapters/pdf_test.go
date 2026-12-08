package adapters_test

import (
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/billing/adapters"
)

// TestGotenberg_Request: the page goes as index.html to Chromium's HTML
// route, on A4, and the PDF comes back.
func TestGotenberg_Request(t *testing.T) {
	var path, file string
	fields := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		mr := multipart.NewReader(r.Body, params["boundary"])
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			b, _ := io.ReadAll(p)
			if p.FormName() == "files" {
				file = p.FileName() + ":" + string(b)
			} else {
				fields[p.FormName()] = string(b)
			}
		}
		_, _ = w.Write([]byte("%PDF-1.7 rendered"))
	}))
	defer srv.Close()
	pdf, err := adapters.NewGotenberg(srv.URL+"/", nil).Render(context.Background(), []byte("<p>hello</p>"))
	if err != nil || string(pdf) != "%PDF-1.7 rendered" {
		t.Fatalf("%q, %v", pdf, err)
	}
	if path != "/forms/chromium/convert/html" || file != "index.html:<p>hello</p>" || fields["paperWidth"] != "8.27" ||
		fields["paperHeight"] != "11.7" || fields["printBackground"] != "true" {
		t.Fatalf("sent %s %s %v", path, file, fields)
	}
}

// TestGotenberg_Failures: down, an error status, an answer that isn't a
// PDF, and too slow are all ErrRenderer.
func TestGotenberg_Failures(t *testing.T) {
	answer := func(status int, body string, delay time.Duration) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(delay)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	for name, url := range map[string]string{
		"down":           down.URL,
		"an error":       answer(http.StatusServiceUnavailable, "busy", 0),
		"not a PDF":      answer(http.StatusOK, "<html>oops</html>", 0),
		"a PDF with 500": answer(http.StatusInternalServerError, "%PDF-1.7", 0),
		"too slow":       answer(http.StatusOK, "%PDF-1.7", 300*time.Millisecond),
	} {
		g := adapters.NewGotenberg(url, &http.Client{Timeout: 100 * time.Millisecond})
		if _, err := g.Render(context.Background(), []byte("<p>x</p>")); !errors.Is(err, adapters.ErrRenderer) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
