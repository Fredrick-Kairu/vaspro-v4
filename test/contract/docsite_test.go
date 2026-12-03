//go:build contract

package contract

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"sigs.k8s.io/yaml"
)

// The developer site builds (task 8.1, OQ-39): tools/docsite's pages and
// Redocly's reference, as `make docs` makes them, every page there and
// every link inside the site leading somewhere.

// redoclyImage is the pinned Redocly CLI `make docs` uses.
const redoclyImage = "redocly/cli:1.34.5"

var linkAttr = regexp.MustCompile(`(?:href|src)="([^"]*)"`)

func TestDocsSite_Builds(t *testing.T) {
	ctx := context.Background()
	out := t.TempDir()
	cmd := exec.Command("go", "run", "./tools/docsite", "-out", out) //nolint:gosec // the repository's own tool
	cmd.Dir = "../.."
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("docsite: %v\n%s", err, b)
	}

	ctr, err := testcontainers.Run(ctx, redoclyImage,
		testcontainers.WithFiles(testcontainers.ContainerFile{HostFilePath: filepath.Join(out, "openapi.public.yaml"), ContainerFilePath: "/site/openapi.public.yaml", FileMode: 0o644}),
		testcontainers.WithCmd("build-docs", "/site/openapi.public.yaml", "-o", "/site/reference.html"),
		testcontainers.WithWaitStrategy(wait.ForExit().WithExitTimeout(4*time.Minute)),
	)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := ctr.State(ctx); err != nil || state.ExitCode != 0 {
		t.Fatalf("redocly exited %v (%v):\n%s", state, err, containerLogs(ctx, t, ctr))
	}
	rc, err := ctr.CopyFileFromContainer(ctx, "/site/reference.html")
	if err != nil {
		t.Fatal(err)
	}
	ref, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "reference.html"), ref, 0o600); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ref), "sendMessage") {
		t.Error("the reference doesn't document sendMessage")
	}

	// Every page the site promises.
	want := []string{"index.html", "reference.html", "openapi.public.yaml", "changelog.html", "versioning.html", "webhooks/verify/README.html"}
	guides, _ := filepath.Glob("../../docs/portal/guides/*.md")
	for _, g := range guides {
		want = append(want, "guides/"+strings.TrimSuffix(filepath.Base(g), ".md")+".html")
	}
	raw, err := os.ReadFile("../../docs/errors/catalogue.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var cat struct {
		Codes []struct {
			Code string `json:"code"`
		} `json:"codes"`
	}
	if err := yaml.Unmarshal(raw, &cat); err != nil {
		t.Fatal(err)
	}
	for _, c := range cat.Codes {
		want = append(want, "errors/"+c.Code+".html") // where every problem's type URL points
	}
	for _, w := range want {
		if _, err := os.Stat(filepath.Join(out, w)); err != nil {
			t.Errorf("the site has no %s", w)
		}
	}

	// Every link inside the site leads to a file.
	links := 0
	err = filepath.Walk(out, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".html") || filepath.Base(path) == "reference.html" {
			return err // Redoc's own page links within itself
		}
		b, err := os.ReadFile(path) //nolint:gosec // the test's own temp directory
		if err != nil {
			return err
		}
		for _, m := range linkAttr.FindAllStringSubmatch(string(b), -1) {
			href := m[1]
			if href == "" || strings.HasPrefix(href, "#") || strings.Contains(href, "://") || strings.HasPrefix(href, "mailto:") {
				continue
			}
			links++
			target := strings.SplitN(href, "#", 2)[0]
			if _, err := os.Stat(filepath.Join(filepath.Dir(path), target)); err != nil {
				rel, _ := filepath.Rel(out, path)
				t.Errorf("%s links to %s, which isn't on the site", rel, href)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if links < 50 {
		t.Fatalf("only %d links checked: is the walk broken?", links)
	}
}
