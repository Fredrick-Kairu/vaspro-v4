// Command publicspec builds the public API reference's spec (task 8.1,
// OQ-39): every operation in docs/api/*.yaml marked x-vaspro-public,
// merged into one OpenAPI document, docs/portal/openapi.public_gen.yaml.
// The site publishes it as openapi.public.yaml; the TypeScript client,
// the SDKs and Postman imports are generated from it.
//
// Operations marked "client" are what an API client calls with its
// token; "portal" ones are the dashboard's, grouped apart under "Account
// and portal: dashboard session only". Each operation's description
// starts with how it's authenticated. Components are copied as the
// operations reach them; one defined differently by two services is
// renamed with the service's name (MessagingProblem, PaymentsProblem).
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

func main() {
	in := flag.String("in", "docs/api", "the services' OpenAPI specs")
	out := flag.String("out", "docs/portal/openapi.public_gen.yaml", "the public spec to write")
	only := flag.String("only", "", `"client": only the API-key operations, for the SDKs (task 8.6)`)
	flag.Parse()
	var (
		b   []byte
		err error
	)
	switch *only {
	case "":
		b, err = Build(*in)
	case Client:
		b, err = BuildClient(*in)
	default:
		err = fmt.Errorf("-only is %q, want client or nothing", *only)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "publicspec:", err)
		os.Exit(1)
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o750); err != nil {
		fmt.Fprintln(os.Stderr, "publicspec:", err)
		os.Exit(1)
	}
	if err := os.WriteFile(*out, b, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "publicspec:", err)
		os.Exit(1)
	}
}

// The marker and its values.
const (
	Marker = "x-vaspro-public"
	Client = "client"
	Portal = "portal"
)

const portalGroup = "Account and portal: dashboard session only"

var methods = []string{"get", "put", "post", "patch", "delete"}

// service is one spec, by its file's name.
type service struct {
	name string // messaging
	doc  map[string]any
}

// tagFor is the reference section an operation goes in.
func tagFor(svc, kind, path string) string {
	if kind == Client {
		switch svc {
		case "identity":
			return "Authentication"
		case "messaging":
			if strings.Contains(path, "/campaigns") || strings.Contains(path, "/recipient-uploads") {
				return "Campaigns"
			}
			return "Messages"
		case "payments":
			return "Payments"
		case "applications":
			return "Sender IDs and codes"
		case "ussd":
			return "USSD apps"
		case "ledger":
			return "Wallets"
		}
		return strings.ToUpper(svc[:1]) + svc[1:]
	}
	switch svc {
	case "identity":
		if strings.Contains(path, "/api-clients") {
			return "Portal: API clients"
		}
		return "Portal: session and step-up"
	case "accounts":
		return "Portal: account"
	case "ledger":
		return "Portal: wallets and tokens"
	case "webhooks":
		return "Portal: webhooks"
	case "payments":
		return "Portal: top-ups"
	case "messaging":
		return "Portal: messaging limits"
	case "gateway":
		return "Portal: notices"
	case "applications":
		return "Portal: application notifications"
	}
	return "Portal: " + svc
}

var clientTags = []string{"Authentication", "Messages", "Campaigns", "Payments", "Sender IDs and codes", "USSD apps", "Wallets"}

// Build merges the marked operations of every spec in dir.
func Build(dir string) ([]byte, error) { return build(dir, false) }

// BuildClient is Build with only the API-key (client) operations: the
// SDKs' spec (task 8.6, OQ-43).
func BuildClient(dir string) ([]byte, error) { return build(dir, true) }

func build(dir string, clientOnly bool) ([]byte, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	var svcs []service
	for _, f := range files {
		if strings.HasSuffix(f, ".oapi-codegen.yaml") {
			continue
		}
		raw, err := os.ReadFile(f) //nolint:gosec // the repository's own specs
		if err != nil {
			return nil, err
		}
		var doc map[string]any
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		svcs = append(svcs, service{name: strings.TrimSuffix(filepath.Base(f), ".yaml"), doc: doc})
	}
	sort.Slice(svcs, func(i, j int) bool { return svcs[i].name < svcs[j].name })

	type picked struct {
		svc        service
		path, verb string
		kind       string
		op         map[string]any
		pathParams []any
	}
	var ops []picked
	scopes := map[string]any{}
	for _, s := range svcs {
		paths, _ := s.doc["paths"].(map[string]any)
		for _, p := range sortedKeys(paths) {
			item, _ := paths[p].(map[string]any)
			for _, m := range methods {
				op, ok := item[m].(map[string]any)
				if !ok {
					continue
				}
				kind, _ := op[Marker].(string)
				switch kind {
				case "":
					continue
				case Portal:
					if clientOnly {
						continue
					}
				case Client:
				default:
					return nil, fmt.Errorf("%s %s %s: %s is %q, want client or portal", s.name, m, p, Marker, kind)
				}
				params, _ := item["parameters"].([]any)
				ops = append(ops, picked{svc: s, path: p, verb: m, kind: kind, op: op, pathParams: params})
			}
		}
		maps.Copy(scopes, clientScopes(s.doc))
	}
	if len(ops) == 0 {
		return nil, errors.New("no operation is marked " + Marker)
	}

	// The components each service's public operations reach.
	reached := map[string]map[ref]any{} // service → component → its definition
	for _, o := range ops {
		set := reached[o.svc.name]
		if set == nil {
			set = map[ref]any{}
			reached[o.svc.name] = set
		}
		collect(o.svc.doc, o.op, set)
		collect(o.svc.doc, o.pathParams, set)
	}
	// One name per definition: the same name defined differently by two
	// services is renamed in each.
	names := map[string]map[ref]string{} // service → component → its public name
	byRef := map[ref]map[string]string{} // component → service → its definition as JSON
	for svc, set := range reached {
		for r, def := range set {
			if byRef[r] == nil {
				byRef[r] = map[string]string{}
			}
			byRef[r][svc] = canonical(def)
		}
	}
	for r, defs := range byRef {
		distinct := map[string]bool{}
		for _, d := range defs {
			distinct[d] = true
		}
		for svc := range defs {
			if names[svc] == nil {
				names[svc] = map[ref]string{}
			}
			if len(distinct) == 1 {
				names[svc][r] = r.name
			} else {
				names[svc][r] = title(svc) + r.name
			}
		}
	}

	components := map[string]any{}
	for svc, set := range reached {
		for r, def := range set {
			kindMap, _ := components[r.kind].(map[string]any)
			if kindMap == nil {
				kindMap = map[string]any{}
				components[r.kind] = kindMap
			}
			kindMap[names[svc][r]] = rewrite(deepCopy(def), names[svc])
		}
	}
	components["securitySchemes"] = map[string]any{
		"sessionBearer": map[string]any{
			"type": "http", "scheme": "bearer",
			"description": "A dashboard session token from sign-in (POST /v1/auth/sessions). Portal operations only.",
		},
		"clientToken": map[string]any{
			"type":        "oauth2",
			"description": "An API client's access token from POST /v1/oauth/token (client credentials). The token's client decides the environment: a sandbox client's calls run in the sandbox, a live client's live.",
			"flows": map[string]any{"clientCredentials": map[string]any{ //nolint:gosec // G101: the OAuth flow's name and token URL, not a credential
				"tokenUrl": "/v1/oauth/token",
				"scopes":   scopes,
			}},
		},
	}

	paths := map[string]any{}
	tagSet := map[string]string{} // tag → group
	for _, o := range ops {
		op := rewrite(deepCopy(o.op), names[o.svc.name]).(map[string]any)
		tag := tagFor(o.svc.name, o.kind, o.path)
		op["tags"] = []any{tag}
		group := "API key"
		if o.kind == Portal {
			group = portalGroup
		}
		tagSet[tag] = group
		if _, ok := op["security"]; !ok {
			if root, ok := o.svc.doc["security"]; ok {
				op["security"] = deepCopy(root)
			}
		}
		desc, _ := op["description"].(string)
		op["description"] = strings.TrimSpace(authLine(o.kind, op) + "\n\n" + desc)
		item, _ := paths[o.path].(map[string]any)
		if item == nil {
			item = map[string]any{}
			if len(o.pathParams) > 0 {
				item["parameters"] = rewrite(deepCopy(o.pathParams), names[o.svc.name])
			}
			paths[o.path] = item
		}
		if _, dup := item[o.verb]; dup {
			return nil, fmt.Errorf("%s %s is public in two specs", o.verb, o.path)
		}
		item[o.verb] = op
	}

	var tags []any
	groups := []map[string]any{{"name": "API key", "tags": []any{}}, {"name": portalGroup, "tags": []any{}}}
	for _, t := range clientTags {
		if _, ok := tagSet[t]; ok {
			tags = append(tags, map[string]any{"name": t})
			groups[0]["tags"] = append(groups[0]["tags"].([]any), t)
		}
	}
	for _, t := range sortedKeys(tagSet) {
		if tagSet[t] != portalGroup {
			if !slices.Contains(clientTags, t) {
				return nil, fmt.Errorf("client tag %q has no place in the reference", t)
			}
			continue
		}
		tags = append(tags, map[string]any{"name": t, "description": "Dashboard session only: these are what the portal calls for a signed-in user. An API client's token is refused."})
		groups[1]["tags"] = append(groups[1]["tags"].([]any), t)
	}

	out := map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":   "VASPRO API",
			"version": "1",
			"description": "VASPRO's public API: SMS, campaigns and top-ups for API clients, and the portal's account, credential, wallet " +
				"and webhook operations. Every call goes through the gateway at the same address; an API client's credential " +
				"decides whether it runs in the sandbox or live. Errors are application/problem+json with a VASPRO code. Every " +
				"write takes an Idempotency-Key. Generated from the services' specs by tools/publicspec: don't edit it.",
		},
		"servers":     []any{map[string]any{"url": "/"}},
		"paths":       paths,
		"components":  components,
		"tags":        tags,
		"x-tagGroups": []any{groups[0], groups[1]},
	}
	if clientOnly {
		delete(out, "x-tagGroups")
		out["info"].(map[string]any)["description"] = "VASPRO's API for API clients: SMS, campaigns and top-ups, and the token " +
			"exchange. Every call goes through the gateway; an API client's credential decides whether it runs in the sandbox " +
			"or live. Errors are application/problem+json with a VASPRO code. Every write takes an Idempotency-Key. Generated " +
			"from the services' specs by tools/publicspec for the SDKs: don't edit it."
	}
	b, err := yaml.Marshal(out)
	if err != nil {
		return nil, err
	}
	return append([]byte("# Generated by tools/publicspec from docs/api/*.yaml (make gen). Don't edit.\n"), b...), nil
}

// authLine says how an operation is called.
func authLine(kind string, op map[string]any) string {
	sec, _ := op["security"].([]any)
	var scopes []string
	session := false
	for _, req := range sec {
		m, _ := req.(map[string]any)
		if s, ok := m["clientToken"].([]any); ok {
			for _, v := range s {
				scopes = append(scopes, fmt.Sprintf("`%v`", v))
			}
		}
		if _, ok := m["sessionBearer"]; ok {
			session = true
		}
	}
	switch {
	case kind == Portal:
		return "**Auth:** dashboard session only."
	case len(scopes) > 0 && session:
		return "**Auth:** an API client token with " + strings.Join(scopes, ", ") + ", or a dashboard session."
	case len(scopes) > 0:
		return "**Auth:** an API client token with " + strings.Join(scopes, ", ") + "."
	default:
		return "**Auth:** an API client's ID and secret (OAuth 2.0 client credentials)."
	}
}

// clientScopes is a spec's clientToken scopes.
func clientScopes(doc map[string]any) map[string]any {
	c, _ := doc["components"].(map[string]any)
	ss, _ := c["securitySchemes"].(map[string]any)
	ct, _ := ss["clientToken"].(map[string]any)
	flows, _ := ct["flows"].(map[string]any)
	cc, _ := flows["clientCredentials"].(map[string]any)
	s, _ := cc["scopes"].(map[string]any)
	return s
}

// ref is a component: schemas/Problem.
type ref struct{ kind, name string }

func parseRef(s string) (ref, bool) {
	rest, ok := strings.CutPrefix(s, "#/components/")
	if !ok {
		return ref{}, false
	}
	kind, name, ok := strings.Cut(rest, "/")
	return ref{kind, name}, ok
}

// collect adds every component v reaches in doc, and theirs, to set.
func collect(doc map[string]any, v any, set map[ref]any) {
	switch t := v.(type) {
	case map[string]any:
		if s, ok := t["$ref"].(string); ok {
			if r, ok := parseRef(s); ok {
				if _, seen := set[r]; !seen {
					c, _ := doc["components"].(map[string]any)
					kindMap, _ := c[r.kind].(map[string]any)
					def, ok := kindMap[r.name]
					if !ok {
						return
					}
					set[r] = def
					collect(doc, def, set)
				}
			}
		}
		for _, k := range sortedKeys(t) {
			collect(doc, t[k], set)
		}
	case []any:
		for _, e := range t {
			collect(doc, e, set)
		}
	}
}

// rewrite points v's $refs at their public names.
func rewrite(v any, names map[ref]string) any {
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			if k == "$ref" {
				if s, ok := e.(string); ok {
					if r, ok := parseRef(s); ok {
						if n, ok := names[r]; ok {
							t[k] = "#/components/" + r.kind + "/" + n
						}
					}
				}
				continue
			}
			t[k] = rewrite(e, names)
		}
		return t
	case []any:
		for i, e := range t {
			t[i] = rewrite(e, names)
		}
		return t
	}
	return v
}

func deepCopy(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // a value decoded from YAML always encodes
	}
	var out any
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := d.Decode(&out); err != nil {
		panic(err)
	}
	return out
}

func canonical(v any) string {
	b, err := json.Marshal(v) // map keys sorted
	if err != nil {
		panic(err)
	}
	return string(b)
}

func title(svc string) string { return strings.ToUpper(svc[:1]) + svc[1:] }

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
