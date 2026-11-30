//go:build integration

package adapters

import (
	"bytes"
	"context"
	"errors"
	neturl "net/url"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/Fredrick-Kairu/vaspro-v4/internal/platform/testkit"
	"github.com/Fredrick-Kairu/vaspro-v4/tools/fakes/smsengine"
)

func allowedBases() []string {
	var out []string
	for _, q := range AllowedQueues() {
		out = append(out, string(q))
	}
	return out
}

// broker starts RabbitMQ and returns its URL and a connection for the
// fake engine and the test's own checks.
func broker(t *testing.T) (string, *amqp.Connection) {
	t.Helper()
	url := testkit.StartRabbitMQURL(t)
	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return url, conn
}

func startFake(t *testing.T, conn *amqp.Connection, opts ...smsengine.Option) *smsengine.Engine {
	t.Helper()
	fake, err := smsengine.Start(conn, allowedBases(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fake.Close() })
	return fake
}

func newEngine(t *testing.T, url string, change ...func(*EngineConfig)) *Engine {
	t.Helper()
	cfg := DefaultEngineConfig()
	cfg.URL, cfg.DLRURL, cfg.TimeZone = url, testDLRURL, nairobi
	cfg.PublishTimeout = 5 * time.Second
	for _, c := range change {
		c(&cfg)
	}
	e, err := NewEngine(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e
}

func waitFor(t *testing.T, fake *smsengine.Engine, n int) []smsengine.Delivery {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d, err := fake.WaitFor(ctx, n)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// TestNewEngine_RefusesAMissingTopology: v4 declares nothing on the
// engine's broker. With the topology missing it refuses to start, names
// what's missing, and leaves the broker as it was.
func TestNewEngine_RefusesAMissingTopology(t *testing.T) {
	url, conn := broker(t)
	// Everything but VASPRO_QUICK_7.
	var bases []string
	for _, b := range allowedBases() {
		if b != string(QueueQuick7) {
			bases = append(bases, b)
		}
	}
	if _, err := smsengine.Start(conn, bases); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultEngineConfig()
	cfg.URL, cfg.DLRURL, cfg.TimeZone = url, testDLRURL, nairobi
	_, err := NewEngine(context.Background(), cfg)
	if !errors.Is(err, ErrTopologyMissing) {
		t.Fatalf("NewEngine = %v, want ErrTopologyMissing", err)
	}
	for _, name := range []string{QueueQuick7.Exchange(), QueueQuick7.Queue()} {
		if !bytes.Contains([]byte(err.Error()), []byte(name)) {
			t.Errorf("the error doesn't name %s: %v", name, err)
		}
	}
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.ExchangeDeclarePassive(QueueQuick7.Exchange(), amqp.ExchangeDirect, true, false, false, false, nil); err == nil {
		t.Fatalf("%s exists after NewEngine: v4 must not declare anything", QueueQuick7.Exchange())
	}
}

// TestHandOffQuick_ReachesTheEngine: one message on the chosen queue's
// exchange and routing key, persistent, with exactly the body built.
func TestHandOffQuick_ReachesTheEngine(t *testing.T) {
	url, conn := broker(t)
	fake := startFake(t, conn)
	e := newEngine(t, url)

	h := quick(t)
	h.Correlator = correlator(t, 100_000_000_000_003) // slot 1
	q, err := e.HandOffQuick(context.Background(), h)
	if err != nil || q != QueueQuick1 {
		t.Fatalf("HandOffQuick = %s, %v", q, err)
	}
	d := waitFor(t, fake, 1)[0]
	want, err := quickBody(h, safaricom, testDLRURL, nairobi)
	if err != nil {
		t.Fatal(err)
	}
	if d.Base != string(QueueQuick1) || d.Exchange != QueueQuick1.Exchange() || d.RoutingKey != QueueQuick1.RoutingKey() {
		t.Fatalf("arrived on %s via %s/%s", d.Base, d.Exchange, d.RoutingKey)
	}
	if d.DeliveryMode != amqp.Persistent {
		t.Fatalf("delivery_mode %d, want 2", d.DeliveryMode)
	}
	if !bytes.Equal(d.Body, want) {
		t.Fatalf("body =\n%s\nwant\n%s", d.Body, want)
	}
}

// TestHandOffBatch_ReachesTheEngine: 1,201 items arrive as 3 messages on
// VASPRO_OUTBOX_API, in order.
func TestHandOffBatch_ReachesTheEngine(t *testing.T) {
	url, conn := broker(t)
	fake := startFake(t, conn)
	e := newEngine(t, url)

	items := batch(t, 1201)
	n, err := e.HandOffBatch(context.Background(), 7, items)
	if err != nil || n != 1201 {
		t.Fatalf("HandOffBatch = %d, %v", n, err)
	}
	got := waitFor(t, fake, 3)
	for i, chunk := range [][]BatchItem{items[:500], items[500:1000], items[1000:]} {
		want, err := outboxAPIBody(7, chunk, keRoutes(t), nairobi)
		if err != nil {
			t.Fatal(err)
		}
		if got[i].Base != string(QueueOutboxAPI) || got[i].RoutingKey != QueueOutboxAPI.RoutingKey() || !bytes.Equal(got[i].Body, want) {
			t.Fatalf("message %d: %s/%s, body equal=%v", i, got[i].Base, got[i].RoutingKey, bytes.Equal(got[i].Body, want))
		}
	}
}

// TestHandOff_UnroutedIsAFailure: on a broker with only v3's own
// empty-key binding, v3's publish silently vanished (findings §2). v4's
// is returned, and reported as a failed hand-off.
func TestHandOff_UnroutedIsAFailure(t *testing.T) {
	url, conn := broker(t)
	fake := startFake(t, conn, smsengine.WithoutRouteBinding(string(QueueQuick1)))
	e := newEngine(t, url)

	h := quick(t)
	h.Correlator = correlator(t, 100_000_000_000_003) // slot 1
	if _, err := e.HandOffQuick(context.Background(), h); !errors.Is(err, ErrNotRouted) {
		t.Fatalf("HandOffQuick = %v, want ErrNotRouted", err)
	}
	// The channel is still good: the next message, to a bound queue, goes.
	h.Correlator = correlator(t, 100_000_000_000_004) // slot 2
	if _, err := e.HandOffQuick(context.Background(), h); err != nil {
		t.Fatalf("the next hand-off: %v", err)
	}
	if d := waitFor(t, fake, 1); len(d) != 1 || d[0].Base != string(QueueQuick2) {
		t.Fatalf("deliveries = %+v", d)
	}
}

// TestHandOff_NackIsAFailure: a publish the broker refuses (here a full
// queue with reject-publish) is ErrNacked, not a success.
func TestHandOff_NackIsAFailure(t *testing.T) {
	url, conn := broker(t)
	startFake(t, conn, smsengine.WithQueueArgs(string(QueueOutboxAPI), amqp.Table{
		"x-max-length": int32(0),
		"x-overflow":   "reject-publish",
	}))
	e := newEngine(t, url)
	n, err := e.HandOffBatch(context.Background(), 7, batch(t, 3))
	if !errors.Is(err, ErrNacked) || n != 0 {
		t.Fatalf("HandOffBatch = %d, %v; want 0, ErrNacked", n, err)
	}
}

// TestHandOff_OneConnection: 400 hand-offs from 40 goroutines share one
// connection and at most the pool's channels (v3 opened a connection per
// message).
func TestHandOff_OneConnection(t *testing.T) {
	url, conn := broker(t)
	fake := startFake(t, conn)
	e := newEngine(t, url, func(c *EngineConfig) { c.Channels = 4 })
	pub := e.pub.(*amqpPublisher)

	var wg sync.WaitGroup
	errs := make(chan error, 400)
	for g := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 10 {
				h := quick(t)
				h.Correlator = correlator(t, 100_000_000_000_000+int64(g*10+i))
				if _, err := e.HandOffQuick(context.Background(), h); err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	waitFor(t, fake, 400)
	if d := pub.dials.Load(); d != 1 {
		t.Fatalf("%d connections dialled, want 1", d)
	}
	if c := pub.channelsOpened.Load(); c > 4 {
		t.Fatalf("%d channels opened, want at most the pool's 4", c)
	}
}

// TestHandOff_ReconnectsAfterALostConnection: the next hand-off after the
// connection drops dials again and goes through.
func TestHandOff_ReconnectsAfterALostConnection(t *testing.T) {
	url, conn := broker(t)
	fake := startFake(t, conn)
	e := newEngine(t, url)
	pub := e.pub.(*amqpPublisher)

	h := quick(t)
	if _, err := e.HandOffQuick(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	pub.mu.Lock()
	_ = pub.conn.Close()
	pub.mu.Unlock()

	h.Correlator = correlator(t, 100_000_000_000_043)
	if _, err := e.HandOffQuick(context.Background(), h); err != nil {
		t.Fatalf("after the connection dropped: %v", err)
	}
	waitFor(t, fake, 2)
	if d := pub.dials.Load(); d != 2 {
		t.Fatalf("%d dials, want 2", d)
	}
}

// TestHandOff_BrokerUnreachable: with the broker unreachable, a hand-off
// is ErrBrokerUnavailable (nothing was published), never ErrUnconfirmed;
// once it's back the next hand-off goes through.
func TestHandOff_BrokerUnreachable(t *testing.T) {
	url, conn := broker(t)
	fake := startFake(t, conn)
	u, err := neturl.Parse(url)
	if err != nil {
		t.Fatal(err)
	}
	proxy := testkit.NewProxy(t, u.Host)
	u.Host = proxy.Addr()
	e := newEngine(t, u.String())

	proxy.Cut()
	h := quick(t)
	_, err = e.HandOffQuick(context.Background(), h)
	if !errors.Is(err, ErrBrokerUnavailable) || errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("while cut: %v, want ErrBrokerUnavailable", err)
	}
	if _, err := e.HandOffBatch(context.Background(), 0, batch(t, 1)); !errors.Is(err, ErrBrokerUnavailable) {
		t.Fatalf("a batch while cut: %v, want ErrBrokerUnavailable", err)
	}
	proxy.Restore()
	if _, err := e.HandOffQuick(context.Background(), h); err != nil {
		t.Fatalf("after restoring: %v", err)
	}
	waitFor(t, fake, 1)
}
