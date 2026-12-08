package adapters

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"time"
)

// ErrRenderer: the PDF renderer couldn't make the document (task 9.10b);
// delivery tries again on the next sweep.
var ErrRenderer = errors.New("adapters: the PDF renderer is unavailable")

// PDFRenderer turns a document's HTML into a PDF.
type PDFRenderer interface {
	Render(ctx context.Context, html []byte) ([]byte, error)
}

// Gotenberg renders HTML with Gotenberg's Chromium (task 9.10b): one
// self-contained page (styles inline, the QR code a data URI), A4.
type Gotenberg struct {
	base string
	http *http.Client
}

// NewGotenberg is the renderer at base.
func NewGotenberg(base string, client *http.Client) *Gotenberg {
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	return &Gotenberg{base: strings.TrimRight(base, "/"), http: client}
}

// Render posts the page to /forms/chromium/convert/html.
func (g *Gotenberg) Render(ctx context.Context, html []byte) ([]byte, error) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	part, err := w.CreateFormFile("files", "index.html")
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(html); err != nil {
		return nil, err
	}
	for k, v := range map[string]string{"paperWidth": "8.27", "paperHeight": "11.7", "marginTop": "0.6", "marginBottom": "0.6",
		"marginLeft": "0.6", "marginRight": "0.6", "printBackground": "true"} {
		if err := w.WriteField(k, v); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.base+"/forms/chromium/convert/html", &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := g.http.Do(req) //nolint:gosec // G704: the renderer, from operator configuration
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRenderer, err)
	}
	defer func() { _ = resp.Body.Close() }()
	pdf, err := io.ReadAll(io.LimitReader(resp.Body, 20<<20))
	if err != nil || resp.StatusCode != http.StatusOK || !bytes.HasPrefix(pdf, []byte("%PDF-")) {
		return nil, fmt.Errorf("%w: Gotenberg answered %d", ErrRenderer, resp.StatusCode)
	}
	return pdf, nil
}

// BlobStore is object storage: the platform's store, or a fake.
type BlobStore interface {
	Put(ctx context.Context, key string, data []byte) error
	Get(ctx context.Context, key string) ([]byte, error)
}

// Sealer seals and opens a blob (platform/crypto's Envelope).
type Sealer interface {
	Seal(ctx context.Context, keyID string, plaintext []byte) ([]byte, error)
	Open(ctx context.Context, keyID string, sealed []byte) ([]byte, error)
}

// Documents keeps billing's PDFs in object storage, sealed (task 9.10b):
// tax records, kept with no expiry.
type Documents struct {
	Store BlobStore
	Seal  Sealer
	KeyID string
}

// Put seals and stores a PDF.
func (d Documents) Put(ctx context.Context, key string, pdf []byte) error {
	sealed, err := d.Seal.Seal(ctx, d.KeyID, pdf)
	if err != nil {
		return fmt.Errorf("adapters: sealing a document: %w", err)
	}
	if err := d.Store.Put(ctx, key, sealed); err != nil {
		return fmt.Errorf("adapters: storing a document: %w", err)
	}
	return nil
}

// Get reads and opens a PDF.
func (d Documents) Get(ctx context.Context, key string) ([]byte, error) {
	sealed, err := d.Store.Get(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("adapters: reading a document: %w", err)
	}
	return d.Seal.Open(ctx, d.KeyID, sealed)
}
