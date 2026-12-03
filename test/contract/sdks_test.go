//go:build contract

package contract

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

// The images the SDKs are smoke-tested in (task 8.6, OQ-43), and the mock
// they call: Prism serving the public spec, which refuses a request the
// spec doesn't allow.
const (
	prismImage = "stoplight/prism:5.15.10"
	smokeOK    = "smoke ok"
)

// TestSDKs_SmokeAgainstTheSpec generates the five SDKs and the portal's
// TypeScript client from the specs as they are now, then runs each one's
// smoke test in its language's official image: a token through the SDK's
// helper, an SMS to a reserved number, and the message read back (the
// TypeScript client: a portal operation and a send). Every request goes
// to Prism, which answers only what the spec allows.
func TestSDKs_SmokeAgainstTheSpec(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range [][]string{{"./sdks/generate.sh"}, {"make", "gen-ts"}} {
		cmd := exec.Command(step[0], step[1:]...) //nolint:gosec // the repository's own build steps
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", step, err, out)
		}
	}

	// The TypeScript client ships its types: index.d.ts imports schema.d.ts,
	// which tsc doesn't emit, so the build copies it.
	for _, f := range []string{"dist/ts/dist/index.d.ts", "dist/ts/dist/schema.d.ts"} {
		if _, err := os.Stat(filepath.Join(root, f)); err != nil {
			t.Fatalf("the TypeScript client is missing %s: %v", f, err)
		}
	}

	ctx := context.Background()
	nw, err := network.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nw.Remove(ctx) })
	prism, err := testcontainers.Run(ctx, prismImage,
		testcontainers.WithFiles(testcontainers.ContainerFile{
			HostFilePath: filepath.Join(root, "docs/portal/openapi.public_gen.yaml"), ContainerFilePath: "/spec/openapi.yaml", FileMode: 0o644,
		}),
		// One process: Prism 5.15's multi-process start fails in its own
		// image (cluster.isPrimary is undefined there).
		testcontainers.WithCmd("mock", "-m", "false", "-h", "0.0.0.0", "--errors", "/spec/openapi.yaml"),
		// Prism publishes amd64 only; elsewhere it runs emulated.
		testcontainers.WithImagePlatform("linux/amd64"),
		testcontainers.WithExposedPorts("4010/tcp"),
		network.WithNetwork([]string{"prism"}, nw),
		testcontainers.WithWaitStrategy(wait.ForListeningPort("4010/tcp").WithStartupTimeout(2*time.Minute)),
	)
	testcontainers.CleanupContainer(t, prism)
	if err != nil {
		t.Fatalf("starting Prism: %v", err)
	}
	mockRefuses(t, ctx, prism)

	sdk := func(lang string) string { return filepath.Join(root, "dist/sdks", lang) }
	smoke := func(lang string) string { return filepath.Join(root, "sdks/smoke", lang) }
	for _, l := range []struct {
		name, image string
		code        string // its generated code: copied in as /tmp/<its folder's name>
		cmd         string
	}{
		{"go", "golang:1.26.11-alpine", sdk("go"), "cd /mnt/go && go mod tidy && go run ."},
		{"php", "composer:2.11.1", sdk("php"), "cd /tmp/php && composer install -q --no-interaction && php /mnt/php/smoke.php"},
		{"node", "node:22.23.5-alpine", sdk("node"), "cd /tmp/node && npm install --silent --no-audit --no-fund && npm run --silent build && node /mnt/node/smoke.mjs"},
		{"python", "python:3.13.18-alpine", sdk("python"), "pip install -q --root-user-action=ignore /tmp/python && python /mnt/python/smoke.py"},
		{"java", "maven:3.9.16-eclipse-temurin-21", sdk("java"),
			"cd /tmp/java && mvn -q -B -DskipTests install && cd /mnt/java && mvn -q -B compile org.codehaus.mojo:exec-maven-plugin:3.5.0:java -Dexec.mainClass=smoke.Smoke"},
		{"ts", "node:22.23.5-alpine", filepath.Join(root, "dist/ts"), "node /mnt/ts/smoke.mjs"},
	} {
		t.Run(l.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
			defer cancel()
			if _, err := os.Stat(l.code); err != nil {
				t.Fatalf("%s wasn't generated: %v", l.code, err)
			}
			ctr, err := testcontainers.Run(ctx, l.image,
				testcontainers.WithFiles(
					// A folder is copied into the target's parent, which must
					// exist, under its own name: /tmp/<lang> and /mnt/<lang>.
					testcontainers.ContainerFile{HostFilePath: l.code, ContainerFilePath: "/tmp/" + filepath.Base(l.code), FileMode: 0o755},
					testcontainers.ContainerFile{HostFilePath: smoke(l.name), ContainerFilePath: "/mnt/" + l.name, FileMode: 0o755},
				),
				testcontainers.WithEnv(map[string]string{"VASPRO_URL": "http://prism:4010", "HOME": "/tmp", "PYTHONDONTWRITEBYTECODE": "1"}),
				testcontainers.WithCmd("sh", "-c", l.cmd),
				testcontainers.WithConfigModifier(func(c *container.Config) { c.WorkingDir = "/" }),
				network.WithNetwork(nil, nw),
				// Installing a language's dependencies can take minutes; the
				// default wait is a minute.
				testcontainers.WithWaitStrategyAndDeadline(14*time.Minute, wait.ForExit().WithExitTimeout(14*time.Minute)),
			)
			testcontainers.CleanupContainer(t, ctr)
			if err != nil {
				t.Fatalf("running %s: %v", l.image, err)
			}
			state, err := ctr.State(ctx)
			if err != nil {
				t.Fatal(err)
			}
			logs := containerLogs(ctx, t, ctr)
			if state.ExitCode != 0 || !strings.Contains(logs, smokeOK) {
				t.Fatalf("%s smoke test exited %d:\n%s", l.name, state.ExitCode, logs)
			}
		})
	}
}

// mockRefuses checks the mock is a fair test: a call with no token is
// refused, and so is one the spec doesn't allow. Otherwise an SDK that
// lost its token or sent the wrong shape would still pass.
func mockRefuses(t *testing.T, ctx context.Context, prism testcontainers.Container) {
	t.Helper()
	base, err := prism.PortEndpoint(ctx, "4010/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}
	send := func(token, key, body string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/messaging/tenants/0192c3a1-7f00-7000-8000-0000000000a1/messages", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		resp, err := http.DefaultClient.Do(req) //nolint:gosec // the test's own mock
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	good := `{"to":"+254700000001","sender_id":"VASPRO","text":"Hello","purpose":"transactional"}`
	if got := send("t", "k", good); got != http.StatusAccepted {
		t.Fatalf("the mock refused a good send: %d", got)
	}
	if got := send("", "k", good); got != http.StatusUnauthorized {
		t.Fatalf("the mock took a send with no token: %d", got)
	}
	if got := send("t", "k", `{"to":"+254700000001","sender_id":"VASPRO","text":"Hello","purpose":"bulk"}`); got != http.StatusUnprocessableEntity {
		t.Fatalf("the mock took a purpose the spec doesn't allow: %d", got)
	}
	if got := send("t", "", good); got != http.StatusUnprocessableEntity {
		t.Fatalf("the mock took a send with no Idempotency-Key: %d", got)
	}
}
