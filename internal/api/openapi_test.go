package api

import (
	"os"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestOpenAPIMatchesRoutes keeps docs/openapi.yaml in step with Handler.
func TestOpenAPIMatchesRoutes(t *testing.T) {
	raw, err := os.ReadFile("../../docs/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	var documented []string
	for path, ops := range doc.Paths {
		for method := range ops {
			documented = append(documented, strings.ToUpper(method)+" "+path)
		}
	}
	routes := []string{
		"POST /sessions", "POST /sessions/{id}/messages", "GET /sessions/{id}", "GET /jobs/{id}",
		"GET /jobs/{id}/result", "POST /jobs/{id}/cancel", "GET /providers", "GET /permission-profiles",
		"GET /health", "GET /ready",
	}
	sort.Strings(documented)
	sort.Strings(routes)
	if strings.Join(documented, "\n") != strings.Join(routes, "\n") {
		t.Fatalf("openapi paths differ from routes:\n documented: %v\n routes:     %v", documented, routes)
	}
}
