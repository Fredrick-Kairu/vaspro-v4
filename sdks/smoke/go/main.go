// The Go SDK's smoke test (task 8.6): a token through the helper, an SMS
// to a reserved test number, and the message read back, against the mock
// at VASPRO_URL.
package main

import (
	"context"
	"fmt"
	"os"

	vaspro "github.com/vaspro/vaspro-go"
)

const tenant = "0192c3a1-7f00-7000-8000-0000000000a1"

func main() {
	cfg := vaspro.NewConfiguration()
	cfg.Servers = vaspro.ServerConfigurations{{URL: os.Getenv("VASPRO_URL")}}
	c := vaspro.NewAPIClient(cfg)
	ctx := context.WithValue(context.Background(), vaspro.ContextOAuth2, vaspro.NewTokenSource(c, "client-id", "client-secret", "sms:send sms:read"))
	sent, _, err := c.MessagesAPI.SendMessage(ctx, tenant).IdempotencyKey("smoke-1").
		SendMessageRequest(*vaspro.NewSendMessageRequest(vaspro.PURPOSE_TRANSACTIONAL, "VASPRO", "Hello from the Go SDK", "+254700000001")).Execute()
	if err != nil {
		fmt.Println("send:", err)
		os.Exit(1)
	}
	got, _, err := c.MessagesAPI.GetMessage(ctx, tenant, sent.Id).Execute()
	if err != nil || got.Id == "" {
		fmt.Println("read:", err)
		os.Exit(1)
	}
	fmt.Println("smoke ok", got.Id)
}
