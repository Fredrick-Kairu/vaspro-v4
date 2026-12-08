package adapters

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"
)

// CardConfig configures a card provider's adapter (task 9.7b-2).
type CardConfig struct {
	// BaseURL is the provider's API (its live or sandbox host, by
	// deployment); required.
	BaseURL string
	// Rail is the provider's card rail in the pack (card_paystack ...),
	// whose active merchant account's credentials are used.
	Rail        string
	Credentials CardCredentialSource
	// HTTP is the client; nil is one with a 30s timeout.
	HTTP *http.Client
}

func (c CardConfig) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// maxCardResponse bounds what is read of a provider's answer.
const maxCardResponse = 1 << 20

// credentials reads the account's credentials and checks the kinds the
// provider needs are there.
func (c CardConfig) credentials(ctx context.Context, account uuid.UUID, kinds ...string) (CardCredentials, error) {
	if c.Credentials == nil {
		return nil, fmt.Errorf("adapters: no credentials for %s", c.Rail)
	}
	creds, err := c.Credentials.CardCredentials(ctx, c.Rail, account)
	if err != nil {
		return nil, fmt.Errorf("adapters: reading %s's credentials: %w", c.Rail, err)
	}
	for _, k := range kinds {
		if creds[k] == "" {
			return nil, fmt.Errorf("adapters: %s's merchant account has no %s", c.Rail, k)
		}
	}
	return creds, nil
}

// send makes one call and returns the status and body. A transport
// error or a 5xx is ErrCardProvider; the caller reads everything else.
func (c CardConfig) send(ctx context.Context, method, path, contentType string, body []byte, header map[string]string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, fmt.Errorf("adapters: building a %s request: %w", c.Rail, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", contentType)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := c.client().Do(req) //nolint:gosec // G704: the provider's API, from operator configuration
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %s: %v", ErrCardProvider, c.Rail, unwrapURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(io.LimitReader(resp.Body, maxCardResponse))
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %s: reading the answer: %v", ErrCardProvider, c.Rail, err)
	}
	if resp.StatusCode >= 500 {
		return resp.StatusCode, out, fmt.Errorf("%w: %s answered %d", ErrCardProvider, c.Rail, resp.StatusCode)
	}
	return resp.StatusCode, out, nil
}

// unwrapURLError drops the URL from a transport error, so an error never
// carries a request's address or query.
func unwrapURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
