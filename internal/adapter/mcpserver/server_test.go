package mcpserver

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
	"github.com/HJSunDev/ownward/internal/core"
	"github.com/HJSunDev/ownward/internal/embedding"
	"github.com/HJSunDev/ownward/internal/informationcontrol"
	"github.com/HJSunDev/ownward/internal/resourcebudget"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestStreamingStorageExposesUnifiedCatalogAndLifecycleTools(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "data")
	scratch := filepath.Join(root, "scratch")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	budget, err := resourcebudget.New(20*resourcebudget.MiB, 4*resourcebudget.MiB)
	if err != nil {
		t.Fatal(err)
	}
	embedder := embedding.HashForTesting{Dimensions: 512}
	initState := contract.ControlState{Schema: contract.ControlStateSchema, Revision: 1, ActiveComposition: "test", ActiveKernelGeneration: "test"}
	store, err := boundedstore.OpenDeployment(ctx, root, boundedstore.DeploymentOptions{
		Options:     boundedstore.Options{Budget: budget},
		VectorSpace: embedder.Space().ID,
		Initialize: func(ctx context.Context, s *boundedstore.Store, _ string) error {
			if _, err := s.OpenControlAuthority(ctx, initState); err != nil {
				return err
			}
			return s.InitializeDeploymentSpace(ctx, embedder.Space().ID)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	a, err := store.OpenControlAuthority(ctx, initState)
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	c := informationcontrol.New(a)
	kernel := &core.StreamingAssets{Store: store, Budget: budget, Scratch: scratch, DiskBytes: 256 * resourcebudget.MiB, Embedder: embedder}
	product := informationcontrol.NewProduct(kernel, c)
	t.Cleanup(func() {
		product.Close()
		_ = kernel.Close()
		_ = store.Close()
	})

	server := NewStreamingStorage(kernel, "test", scratch, budget, 256*resourcebudget.MiB)
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.MCP().Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "catalog-test"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = clientSession.Close()
		_ = serverSession.Wait()
	}()

	toolsByName := make(map[string]*mcp.Tool, 17)
	for tool, err := range clientSession.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		toolsByName[tool.Name] = tool
		if tool.Annotations == nil || tool.Annotations.OpenWorldHint == nil || *tool.Annotations.OpenWorldHint {
			t.Fatalf("tool %s must declare closed-world boundary: %#v", tool.Name, tool.Annotations)
		}
	}
	if len(toolsByName) != 17 {
		t.Fatalf("unexpected tool count: %d", len(toolsByName))
	}
	for _, retired := range []string{"ownward_forget_request", "ownward_forget_status"} {
		if toolsByName[retired] != nil {
			t.Fatalf("retired tool %s still registered", retired)
		}
	}
	for _, name := range []string{"ownward_rules", "ownward_read", "ownward_check", "ownward_evidence_search", "ownward_evidence_read", "ownward_status", "ownward_search", "ownward_navigate"} {
		if tool := toolsByName[name]; tool == nil || !tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint {
			t.Fatalf("tool %s must be read-only and idempotent: %#v", name, tool)
		}
	}
	for _, additive := range []string{"ownward_create", "ownward_create_batch", "ownward_update", "ownward_curate"} {
		if tool := toolsByName[additive]; tool == nil || tool.Annotations.ReadOnlyHint || tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
			t.Fatalf("tool %s must be non-read-only and non-destructive: %#v", additive, tool)
		}
	}
	if tool := toolsByName["ownward_purge"]; tool == nil || tool.Annotations.ReadOnlyHint || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint || !tool.Annotations.IdempotentHint {
		t.Fatalf("ownward_purge must be declared destructive and idempotent: %#v", tool)
	}

	semanticSchema, err := json.Marshal(toolsByName["ownward_semantic_submit"].InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"ownward.semantic-submission/v1", "complete", "uncertain", "outgoing", "incoming"} {
		if !strings.Contains(string(semanticSchema), required) {
			t.Fatalf("semantic tool schema missing %q: %s", required, semanticSchema)
		}
	}
	assertRelationEnums(t, semanticSchema)
	semanticBatchSchema, err := json.Marshal(toolsByName["ownward_semantic_submit_batch"].InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	assertRelationEnums(t, semanticBatchSchema)
}

func assertRelationEnums(t *testing.T, encoded []byte) {
	t.Helper()
	var schema any
	if err := json.Unmarshal(encoded, &schema); err != nil {
		t.Fatal(err)
	}
	relation := findRelationSchema(schema)
	if relation == nil {
		t.Fatalf("semantic tool schema has no relation object: %s", encoded)
	}
	assertStringEnum(t, relation.properties, "type", []string{
		"same_as", "broader_than", "narrower_than", "part_of", "has_part", "supports", "contradicts", "derived_from", "applies_in", "related_to",
	})
	assertStringEnum(t, relation.properties, "direction", []string{"outgoing", "incoming"})
	assertRequiredProperties(t, relation.required, "type", "target_id", "confidence", "evidence", "direction")
}

type relationSchemaView struct {
	properties map[string]any
	required   map[string]struct{}
}

func assertRequiredProperties(t *testing.T, required map[string]struct{}, expected ...string) {
	t.Helper()
	for _, name := range expected {
		if _, exists := required[name]; !exists {
			t.Fatalf("relation property %q is not required: %#v", name, required)
		}
	}
}

func findRelationSchema(value any) *relationSchemaView {
	switch current := value.(type) {
	case map[string]any:
		if properties, ok := current["properties"].(map[string]any); ok {
			if _, hasTarget := properties["target_id"]; hasTarget {
				if _, hasDirection := properties["direction"]; hasDirection {
					required := make(map[string]struct{})
					if values, ok := current["required"].([]any); ok {
						for _, item := range values {
							if name, ok := item.(string); ok {
								required[name] = struct{}{}
							}
						}
					}
					return &relationSchemaView{properties: properties, required: required}
				}
			}
		}
		for _, child := range current {
			if found := findRelationSchema(child); found != nil {
				return found
			}
		}
	case []any:
		for _, child := range current {
			if found := findRelationSchema(child); found != nil {
				return found
			}
		}
	}
	return nil
}

func assertStringEnum(t *testing.T, properties map[string]any, name string, expected []string) {
	t.Helper()
	property, ok := properties[name].(map[string]any)
	if !ok {
		t.Fatalf("relation property %q is missing: %#v", name, properties)
	}
	values, ok := property["enum"].([]any)
	if !ok {
		t.Fatalf("relation property %q has no enum: %#v", name, property)
	}
	actual := make([]string, len(values))
	for index, value := range values {
		actual[index], ok = value.(string)
		if !ok {
			t.Fatalf("relation property %q contains a non-string enum: %#v", name, values)
		}
	}
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("relation property %q enum = %#v, want %#v", name, actual, expected)
	}
}
