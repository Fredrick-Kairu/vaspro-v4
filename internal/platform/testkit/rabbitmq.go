//go:build integration

package testkit

import (
	"context"
	"fmt"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/testcontainers/testcontainers-go"
	rabbitmqcontainer "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
)

// StartRabbitMQ starts a RabbitMQ container and returns a connected AMQP
// client. Cleans itself up via t.Cleanup.
//
// No platform/amqp wrapper exists: messaging's SMS-engine hand-off
// (system design §5.2, ADR 0014) is RabbitMQ's only user and owns its
// connection, so this hands back the raw rabbitmq/amqp091-go connection
// the tech stack table (ROADMAP §6) names.
func StartRabbitMQ(t *testing.T) *amqp.Connection {
	t.Helper()
	conn, err := amqp.Dial(StartRabbitMQURL(t))
	if err != nil {
		t.Fatalf("testkit: failed to connect to rabbitmq: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// StartRabbitMQURL starts a RabbitMQ container and returns its AMQP URL,
// for code that dials its own connections (the SMS engine adapter).
// Each call starts its own broker.
func StartRabbitMQURL(t *testing.T) string {
	t.Helper()
	return startContainer(t, "rabbitmq", func(ctx context.Context) (string, testcontainers.Container, error) {
		ctr, err := rabbitmqcontainer.Run(ctx, "rabbitmq:3.12.11-management-alpine",
			rabbitmqcontainer.WithAdminUsername("vaspro"),
			rabbitmqcontainer.WithAdminPassword("vaspro"),
		)
		if err != nil {
			return "", ctr, fmt.Errorf("starting rabbitmq: %w", err)
		}
		url, err := ctr.AmqpURL(ctx)
		if err != nil {
			return "", ctr, fmt.Errorf("rabbitmq amqp url: %w", err)
		}
		return url, ctr, waitUntilReady(ctx, "rabbitmq", readyTimeout, 200*time.Millisecond, func(context.Context) error {
			conn, err := amqp.Dial(url)
			if err != nil {
				return err
			}
			return conn.Close()
		})
	})
}
