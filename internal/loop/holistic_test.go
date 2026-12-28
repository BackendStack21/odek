package loop

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/BackendStack21/odek/internal/budget"
	"github.com/BackendStack21/odek/internal/session"
	"github.com/BackendStack21/odek/internal/tool"
)

func TestPlanToolSchemaIncludesReplacement(t *testing.T) {
	pt := NewPlanTool(NewPlanStore(10, 20))
	schema, ok := pt.Schema().(map[string]any)
	if !ok {
		t.Fatalf("unexpected schema type %T", pt.Schema())
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("missing properties in schema: %+v", schema)
	}
	if _, exists := props["replacement"]; !exists {
		t.Fatal("PlanTool.Schema() omits 'replacement' property needed by check_replace")
	}
}

func TestRunLoopPreservesFinalAnswerWhenSideCallTripsBudget(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			fmt.Fprint(w, budgetFinalResponse("completed final answer", 100, 100))
			return
		}
		// Verify side call pushes total output tokens over MaxOutputTokens=150.
		fmt.Fprint(w, budgetFinalResponse(`{"pass":true,"issues":[]}`, 50, 100))
	}))
	defer server.Close()

	e := New(testChatClient(t, server.URL), tool.NewRegistry(nil), 3, "", nil, 0)
	e.SetLimits(budget.Limits{MaxOutputTokens: 150}, "test-model")
	e.SetVerify(VerifyConfig{Enabled: true, Mode: "always", MaxCycles: 1})

	ans, _, err := e.RunWithMessages(context.Background(), []session.Message{
		{Role: "user", Content: "hello"},
	})
	if _, isBudget := budget.As(err); !isBudget {
		t.Fatalf("expected budget error, got %v", err)
	}
	if ans != "completed final answer" {
		t.Fatalf("answer wiped to %q, want %q", ans, "completed final answer")
	}
}
