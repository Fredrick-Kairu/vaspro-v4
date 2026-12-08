//go:build integration

package testkit

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// gotenbergImage renders billing's PDFs (task 9.10b), the same image as
// the compose stack.
const gotenbergImage = "gotenberg/gotenberg:8.40.0"

// StartGotenberg starts Gotenberg and returns its base URL once /health
// answers.
func StartGotenberg(t *testing.T) string {
	t.Helper()
	return startContainer(t, "gotenberg", func(ctx context.Context) (string, testcontainers.Container, error) {
		ctr, err := testcontainers.Run(ctx, gotenbergImage,
			testcontainers.WithExposedPorts("3000/tcp"),
			testcontainers.WithWaitStrategy(wait.ForListeningPort("3000/tcp").WithStartupTimeout(3*time.Minute)),
		)
		if err != nil {
			return "", ctr, fmt.Errorf("starting gotenberg: %w", err)
		}
		addr, err := ctr.PortEndpoint(ctx, "3000/tcp", "http")
		if err != nil {
			return "", ctr, fmt.Errorf("gotenberg endpoint: %w", err)
		}
		return addr, ctr, waitUntilReady(ctx, "gotenberg", 2*time.Minute, time.Second, func(ctx context.Context) error {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr+"/health", nil)
			if err != nil {
				return err
			}
			resp, err := http.DefaultClient.Do(req) //nolint:gosec // G704: the test's own container
			if err != nil {
				return err
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("gotenberg /health answered %d", resp.StatusCode)
			}
			return nil
		})
	})
}
