package organization

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/HJSunDev/ownward/internal/boundedstore"
	"github.com/HJSunDev/ownward/internal/contract"
)

func TestConfiguredExecutorProtocols(t *testing.T) {
	for _, mode := range []string{"http", "command"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("OWNWARD_ORGANIZATION_MODEL", "fixture")
			t.Setenv("OWNWARD_ORGANIZATION_API_KEY", "")
			t.Setenv("OWNWARD_ORGANIZATION_ENDPOINT", "")
			t.Setenv("OWNWARD_ORGANIZATION_COMMAND", "")
			if none, e := FromEnvironment(); none != nil || e != nil {
				t.Fatal("default execution enabled", e)
			}
			if mode == "http" {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var input struct {
						Messages []struct{ Content string }
						Format   struct{ Type string } `json:"response_format"`
					}
					if e := json.NewDecoder(r.Body).Decode(&input); e != nil || input.Format.Type != "json_schema" || len(input.Messages) != 3 || !strings.Contains(input.Messages[1].Content, "synthetic-body") {
						t.Errorf("invalid structured request: %v", e)
					}
					io.WriteString(w, `{"choices":[{"message":{"content":"{\"status\":\"complete\",\"analysis\":{\"summary\":\"fixture\"}}"}}],"usage":{"total_tokens":16}}`)
				}))
				defer server.Close()
				t.Setenv("OWNWARD_ORGANIZATION_ENDPOINT", server.URL)
			} else {
				bin, e := os.Executable()
				if e != nil {
					t.Fatal(e)
				}
				args, _ := json.Marshal([]string{bin, "-test.run=^TestOrganizationFixtureProcess$", "--", "fixture-organization"})
				t.Setenv("OWNWARD_ORGANIZATION_COMMAND", string(args))
			}
			x, e := FromEnvironment()
			if e != nil {
				t.Fatal(e)
			}
			accepted := false
			usage, e := x.Execute(context.Background(), contract.OrganizationTask{Work: boundedstore.StringSource(`{"pages":[{"content":"synthetic-body"}]}`), MaxTokens: 32768, TokenBudget: 65536, Correction: "Check paragraph 1."},
				func(ctx context.Context, p []byte) (bool, []byte, error) {
					accepted = json.Valid(p)
					return accepted, nil, nil
				}, func(contract.OrganizationUsage) error { return nil })
			if e != nil || !accepted || usage.TotalTokens != 16 {
				t.Fatal(accepted, usage, e)
			}
		})
	}
}

func TestOrganizationFixtureProcess(t *testing.T) {
	if os.Args[len(os.Args)-1] != "fixture-organization" {
		return
	}
	var request struct{ Work json.RawMessage }
	if e := json.NewDecoder(os.Stdin).Decode(&request); e != nil || !strings.Contains(string(request.Work), "synthetic-body") {
		os.Exit(2)
	}
	io.WriteString(os.Stdout, `{"submission":{"status":"complete","analysis":{"summary":"fixture"}},"usage":{"total_tokens":16}}`)
	os.Exit(0)
}
