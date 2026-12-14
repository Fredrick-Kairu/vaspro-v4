//go:build contract

package contract

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// The tools `make staging-check` runs (task 8.7).
const (
	kustomizeImage   = "registry.k8s.io/kustomize/kustomize:v5.8.3"
	kubeconformImage = "ghcr.io/yannh/kubeconform:v0.8.0"
)

// stagingServices are the services the manifests run.
var stagingServices = []string{"identity", "accounts", "ledger", "payments", "webhooks", "contacts", "messaging", "billing", "applications", "gateway"}

// stagingWants are settings a service's code leaves optional that staging
// must still give: without them billing delivers no invoice (so none falls
// due), and the gateway and payments never reach billing or applications.
var stagingWants = map[string][]string{
	"billing": {"BILLING_GOTENBERG_URL", "BILLING_OBJECT_STORAGE_ENDPOINT", "BILLING_OBJECT_STORAGE_ACCESS_KEY",
		"BILLING_OBJECT_STORAGE_SECRET_KEY", "BILLING_DOCUMENTS_KMS_KEY"},
	"payments": {"PAYMENTS_BILLING_GRPC_ADDR"},
	"gateway":  {"GATEWAY_BILLING_BASE_URL", "GATEWAY_APPLICATIONS_BASE_URL"},
}

// TestStagingManifests (task 8.7, ADR 0016): the staging overlay builds
// and validates against Kubernetes 1.31; every service runs from GHCR,
// not as root, with a read-only filesystem and its readiness probe; no
// Secret is in the repo; every setting a service requires is in its
// ConfigMap or the keys its Secret holds; and the runbook names every one
// of those keys.
func TestStagingManifests(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	built := docker(t, nil, "run", "--rm", "--platform", "linux/amd64", "-v", root+"/deploy/k8s:/k8s:ro", kustomizeImage, "build", "/k8s/overlays/staging")
	summary := docker(t, built, "run", "--rm", "-i", kubeconformImage, "-strict", "-summary", "-kubernetes-version", "1.31.0", "-")
	if !strings.Contains(string(summary), "Invalid: 0, Errors: 0") {
		t.Fatalf("kubeconform:\n%s", summary)
	}

	objects := map[string]map[string]any{} // kind/name → object
	for _, doc := range strings.Split(string(built), "\n---\n") {
		var o map[string]any
		if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
			t.Fatal(err)
		}
		if o == nil {
			continue
		}
		meta, _ := o["metadata"].(map[string]any)
		objects[o["kind"].(string)+"/"+meta["name"].(string)] = o
		if o["kind"] == "Secret" {
			t.Errorf("a Secret is in the manifests: %s", meta["name"])
		}
	}
	runbook, err := os.ReadFile(filepath.Join(root, "docs/runbooks/staging.md"))
	if err != nil {
		t.Fatal(err)
	}
	required := regexp.MustCompile(`env:"([A-Z_]+),required"`)
	for _, svc := range stagingServices {
		dep := objects["Deployment/"+svc]
		if dep == nil {
			t.Errorf("no Deployment for %s", svc)
			continue
		}
		c := dig(dep, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)
		if img, _ := c["image"].(string); !strings.HasPrefix(img, "ghcr.io/fredrick-kairu/vaspro-"+svc+":") {
			t.Errorf("%s runs %q, not its GHCR image", svc, img)
		}
		sc, _ := c["securityContext"].(map[string]any)
		if sc["runAsNonRoot"] != true || sc["readOnlyRootFilesystem"] != true || sc["allowPrivilegeEscalation"] != false {
			t.Errorf("%s's security context %v", svc, sc)
		}
		if p, _ := dig(c, "readinessProbe", "httpGet", "path").(string); p != "/readyz" {
			t.Errorf("%s's readiness probe is %q", svc, p)
		}

		// What it's given: its ConfigMap's keys (by its generated name)
		// and the keys its Secret holds.
		given := map[string]bool{}
		for _, ef := range c["envFrom"].([]any) {
			if ref, ok := ef.(map[string]any)["configMapRef"].(map[string]any); ok {
				cm := objects["ConfigMap/"+ref["name"].(string)]
				if cm == nil {
					t.Fatalf("%s's ConfigMap %s isn't in the manifests", svc, ref["name"])
				}
				for k := range cm["data"].(map[string]any) {
					given[k] = true
				}
			}
		}
		keys, _ := dig(dep, "metadata", "annotations").(map[string]any)["vaspro.io/secret-keys"].(string)
		for _, k := range strings.Split(keys, ",") {
			if k == "" {
				continue
			}
			given[k] = true
			if !bytes.Contains(runbook, []byte("`"+k+"`")) {
				t.Errorf("the runbook doesn't name %s's secret key %s", svc, k)
			}
		}
		src, err := os.ReadFile(filepath.Join(root, "internal", svc, svc+".go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range required.FindAllSubmatch(src, -1) {
			if k := string(m[1]); !given[k] {
				t.Errorf("%s requires %s, which neither its ConfigMap nor its Secret gives", svc, k)
			}
		}
		for _, k := range stagingWants[svc] {
			if !given[k] {
				t.Errorf("staging's %s needs %s, which neither its ConfigMap nor its Secret gives", svc, k)
			}
		}
	}
	if objects["Job/migrate"] == nil {
		t.Error("no migrations Job")
	}
	for _, infra := range []string{"StatefulSet/postgres", "Deployment/redis", "StatefulSet/nats", "StatefulSet/clickhouse",
		"StatefulSet/object-storage", "Deployment/clamav", "Deployment/mailpit", "Deployment/gotenberg"} {
		if objects[infra] == nil {
			t.Errorf("staging has no %s", infra)
		}
	}
	if !slices.Contains(stagingServices, "gateway") || objects["Ingress/gateway"] == nil {
		t.Error("the gateway isn't reachable from outside")
	}
}

func docker(t *testing.T, stdin []byte, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("docker", args...) //nolint:gosec // the test's own tool images
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("docker %v: %v\n%s%s", args, err, out, stderr.Bytes())
	}
	return out
}

func dig(o any, path ...string) any {
	for _, p := range path {
		m, ok := o.(map[string]any)
		if !ok {
			return nil
		}
		o = m[p]
	}
	return o
}
