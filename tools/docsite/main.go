// Command docsite builds the developer site's pages (task 8.1, OQ-39):
// the guides and the changelog from Markdown, a page per error code from
// the catalogue, the webhook verification snippets, and the public spec
// as a download (openapi.public.yaml). The API reference itself
// (reference.html) is rendered from that spec by Redocly CLI, which
// `make docs` runs in Docker after this. The output is plain static
// files.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"sigs.k8s.io/yaml"
)

func main() {
	var o Options
	flag.StringVar(&o.Portal, "portal", "docs/portal", "the guides, changelog and public spec")
	flag.StringVar(&o.Catalogue, "catalogue", "docs/errors/catalogue.yaml", "the error catalogue")
	flag.StringVar(&o.Verify, "verify", "docs/webhooks/verify", "the webhook verification snippets")
	flag.StringVar(&o.Out, "out", "dist/docs", "where to write the site")
	flag.Parse()
	if err := Build(o); err != nil {
		fmt.Fprintln(os.Stderr, "docsite:", err)
		os.Exit(1)
	}
}

// Options says where the sources are and where the site goes.
type Options struct {
	Portal, Catalogue, Verify, Out string
}

// SpecFile is the public spec's name on the site; ReferencePage is
// Redocly's output.
const (
	SpecFile      = "openapi.public.yaml"
	ReferencePage = "reference.html"
)

// guideOrder is the guides' order in the navigation; others follow by
// name.
var guideOrder = []string{"quickstart", "authentication", "sandbox", "webhooks", "errors", "idempotency", "rate-limits", "going-live"}

type page struct {
	Title, Root, Body string
	Nav               []navItem
}

type navItem struct{ Title, Href string }

type errorCode struct {
	Code      string `json:"code"`
	Status    int    `json:"status"`
	Title     string `json:"title"`
	Cause     string `json:"cause"`
	Fix       string `json:"fix"`
	Retryable bool   `json:"retryable"`
	Billable  bool   `json:"billable"`
}

var md = goldmark.New(goldmark.WithExtensions(extension.GFM), goldmark.WithParserOptions(parser.WithAutoHeadingID()))

// mdLink is a link to another Markdown page, which becomes its page.
var mdLink = regexp.MustCompile(`href="([^":#]+)\.md(#[^"]*)?"`)

// Build writes the site to o.Out.
func Build(o Options) error {
	if err := os.MkdirAll(o.Out, 0o750); err != nil {
		return err
	}
	guides, err := filepath.Glob(filepath.Join(o.Portal, "guides", "*.md"))
	if err != nil {
		return err
	}
	sort.Slice(guides, func(i, j int) bool { return rank(guides[i]) < rank(guides[j]) })
	nav := []navItem{{"Home", "index.html"}}
	titles := map[string]string{}
	for _, g := range guides {
		name := strings.TrimSuffix(filepath.Base(g), ".md")
		t, err := titleOf(g)
		if err != nil {
			return err
		}
		titles[name] = t
		nav = append(nav, navItem{t, "guides/" + name + ".html"})
	}
	nav = append(nav, navItem{"API reference", ReferencePage}, navItem{"Changelog", "changelog.html"},
		navItem{"Versioning", "versioning.html"}, navItem{"Download the spec", SpecFile})

	codes, err := loadCatalogue(o.Catalogue)
	if err != nil {
		return err
	}
	for _, g := range guides {
		name := strings.TrimSuffix(filepath.Base(g), ".md")
		extra := ""
		if name == "errors" {
			extra = errorsTable(codes)
		}
		if err := renderFile(g, filepath.Join(o.Out, "guides", name+".html"), titles[name], "../", nav, extra); err != nil {
			return err
		}
	}
	for _, n := range []string{"changelog", "versioning"} {
		src := filepath.Join(o.Portal, n+".md")
		t, err := titleOf(src)
		if err != nil {
			return err
		}
		if err := renderFile(src, filepath.Join(o.Out, n+".html"), t, "", nav, ""); err != nil {
			return err
		}
	}
	for _, c := range codes {
		body := fmt.Sprintf("<h1>%s</h1><p><strong>%s</strong> · HTTP %d</p><h2>Why</h2><p>%s</p><h2>What to do</h2><p>%s</p><p>Retrying the same request %s. %s</p><p><a href=\"../guides/errors.html\">Every code</a></p>",
			template.HTMLEscapeString(c.Code), template.HTMLEscapeString(c.Title), c.Status,
			template.HTMLEscapeString(c.Cause), template.HTMLEscapeString(c.Fix),
			map[bool]string{true: "can succeed", false: "won't succeed without a change"}[c.Retryable],
			map[bool]string{true: "VASPRO charges for the attempt.", false: "It isn't charged."}[c.Billable])
		if err := writePage(filepath.Join(o.Out, "errors", c.Code+".html"), page{Title: c.Code, Root: "../", Body: body, Nav: nav}); err != nil {
			return err
		}
	}
	var index strings.Builder
	index.WriteString("<h1>VASPRO developers</h1><p>SMS, campaigns, top-ups and webhooks over one API, with a sandbox that behaves like live. Start with the quickstart: send an SMS and get its delivery report in ten minutes.</p><ul>")
	for _, n := range nav[1:] {
		fmt.Fprintf(&index, `<li><a href="%s">%s</a></li>`, n.Href, template.HTMLEscapeString(n.Title))
	}
	index.WriteString("</ul>")
	if err := writePage(filepath.Join(o.Out, "index.html"), page{Title: "VASPRO developers", Body: index.String(), Nav: nav}); err != nil {
		return err
	}
	spec, err := os.ReadFile(filepath.Join(o.Portal, "openapi.public_gen.yaml")) //nolint:gosec // the repository's own file
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(o.Out, SpecFile), spec, 0o600); err != nil { //nolint:gosec // G703: a fixed name under the output folder
		return err
	}
	return copyVerify(o.Verify, filepath.Join(o.Out, "webhooks", "verify"), nav)
}

func rank(path string) string {
	name := strings.TrimSuffix(filepath.Base(path), ".md")
	for i, g := range guideOrder {
		if g == name {
			return fmt.Sprintf("%02d", i)
		}
	}
	return "99" + name
}

// titleOf is a Markdown file's first heading.
func titleOf(path string) (string, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // the repository's own files
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if t, ok := strings.CutPrefix(line, "# "); ok {
			return strings.TrimSpace(t), nil
		}
	}
	return "", fmt.Errorf("%s has no # title", path)
}

func renderFile(src, dst, title, root string, nav []navItem, extra string) error {
	raw, err := os.ReadFile(src) //nolint:gosec // the repository's own files
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := md.Convert(raw, &buf); err != nil {
		return fmt.Errorf("%s: %w", src, err)
	}
	body := mdLink.ReplaceAllString(buf.String(), `href="$1.html$2"`) + extra
	return writePage(dst, page{Title: title, Root: root, Body: body, Nav: nav})
}

func errorsTable(codes []errorCode) string {
	var b strings.Builder
	b.WriteString(`<table><thead><tr><th>Code</th><th>HTTP</th><th>Title</th><th>Retry</th></tr></thead><tbody>`)
	for _, c := range codes {
		fmt.Fprintf(&b, `<tr id="%[1]s"><td><a href="../errors/%[1]s.html">%[1]s</a></td><td>%d</td><td>%s</td><td>%s</td></tr>`,
			template.HTMLEscapeString(c.Code), c.Status, template.HTMLEscapeString(c.Title), map[bool]string{true: "yes", false: "no"}[c.Retryable])
	}
	b.WriteString(`</tbody></table>`)
	return b.String()
}

func loadCatalogue(path string) ([]errorCode, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // the repository's own file
	if err != nil {
		return nil, err
	}
	var cat struct {
		Codes []errorCode `json:"codes"`
	}
	if err := yaml.Unmarshal(raw, &cat); err != nil {
		return nil, err
	}
	if len(cat.Codes) == 0 {
		return nil, errors.New("the error catalogue has no codes")
	}
	sort.Slice(cat.Codes, func(i, j int) bool { return cat.Codes[i].Code < cat.Codes[j].Code })
	return cat.Codes, nil
}

// copyVerify copies the snippets, rendering their README.
func copyVerify(src, dst string, nav []navItem) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" { // the snippets' own test vectors aren't for the site
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(dst, rel), 0o750)
		}
		if strings.HasSuffix(path, ".md") {
			depth := strings.Count(filepath.ToSlash(rel), "/") + 2 // webhooks/verify/...
			t, err := titleOf(path)
			if err != nil {
				return err
			}
			return renderFile(path, filepath.Join(dst, strings.TrimSuffix(rel, ".md")+".html"), t, strings.Repeat("../", depth), nav, "")
		}
		raw, err := os.ReadFile(path) //nolint:gosec // the repository's own files
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), raw, 0o600) //nolint:gosec // G703: the repository's own snippets, copied under the output folder
	})
}

var layout = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}} · VASPRO developers</title>
<style>
:root { --fg: #1c1e21; --bg: #fff; --muted: #5f6368; --line: #e3e5e8; --accent: #0b6bcb; --code: #f5f6f7; }
@media (prefers-color-scheme: dark) { :root { --fg: #e8eaed; --bg: #16181b; --muted: #9aa0a6; --line: #2e3136; --accent: #6ab0ff; --code: #22252a; } }
body { margin: 0; font: 16px/1.6 system-ui, sans-serif; color: var(--fg); background: var(--bg); }
.wrap { display: flex; max-width: 1100px; margin: 0 auto; }
nav { flex: 0 0 220px; padding: 24px 16px; border-right: 1px solid var(--line); }
nav a { display: block; padding: 4px 0; color: var(--muted); text-decoration: none; }
nav a:hover { color: var(--accent); }
main { flex: 1; min-width: 0; padding: 24px 32px; }
a { color: var(--accent); }
code, pre { background: var(--code); border-radius: 4px; font: 14px ui-monospace, monospace; }
code { padding: 1px 4px; }
pre { padding: 12px; overflow-x: auto; }
table { border-collapse: collapse; width: 100%; display: block; overflow-x: auto; }
th, td { border-bottom: 1px solid var(--line); padding: 6px 8px; text-align: left; vertical-align: top; }
@media (max-width: 720px) { .wrap { flex-direction: column; } nav { border-right: 0; border-bottom: 1px solid var(--line); } main { padding: 16px; } }
</style>
</head>
<body><div class="wrap">
<nav>{{range .Nav}}<a href="{{$.Root}}{{.Href}}">{{.Title}}</a>{{end}}</nav>
<main>{{.HTML}}</main>
</div></body>
</html>
`))

func writePage(dst string, p page) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	var buf bytes.Buffer
	err := layout.Execute(&buf, struct {
		page
		HTML template.HTML
	}{p, template.HTML(p.Body)}) //nolint:gosec // rendered from the repository's own Markdown, raw HTML off
	if err != nil {
		return err
	}
	return os.WriteFile(dst, buf.Bytes(), 0o600)
}
