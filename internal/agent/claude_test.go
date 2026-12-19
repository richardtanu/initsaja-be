package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/richardtanu/initsaja-be/internal/db"
	"github.com/richardtanu/initsaja-be/internal/store"
)

// TestClaudeAnalyzerLoop runs the analyzer against a fake Messages API: the
// first reply asks for a tool, the second ends the turn with the report. It
// checks the request we send (model, effort, fallbacks, tools) and that tool
// errors go back to the model instead of failing the run.
func TestClaudeAnalyzerLoop(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		bodies = append(bodies, body)
		paths = append(paths, r.URL.Path+" beta="+r.Header.Get("anthropic-beta"))
		n := len(bodies)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5",
				"content":[{"type":"tool_use","id":"toolu_1","name":"describe_dataset","input":{"dataset_id":"not-a-uuid"}}],
				"stop_reason":"tool_use","usage":{"input_tokens":1000,"output_tokens":50,"cache_read_input_tokens":0,"cache_creation_input_tokens":200}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"msg_2","type":"message","role":"assistant","model":"claude-opus-5-5",
			"content":[{"type":"text","text":"# Report\n\nAll good."}],
			"stop_reason":"end_turn","usage":{"input_tokens":1500,"output_tokens":80,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}`)
	}))
	defer srv.Close()

	a := NewClaudeAnalyzer(ClaudeConfig{}, option.WithBaseURL(srv.URL), option.WithAPIKey("test"))
	tools := &Tools{Scope: db.Scope{}} // no tenant, so the tool call fails before touching the DB
	q := "Why did sales drop?"
	res, err := a.Analyze(context.Background(), tools, Request{Run: store.AgentRun{Trigger: store.TriggerOnDemand, Question: &q}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Report != "# Report\n\nAll good." || res.InputTokens != 2700 || res.OutputTokens != 130 {
		t.Fatalf("result: %+v", res)
	}
	if len(bodies) != 2 {
		t.Fatalf("want 2 requests, got %d (%v)", len(bodies), paths)
	}
	first := bodies[0]
	if first["model"] != "claude-opus-5-5" {
		t.Errorf("model = %v", first["model"])
	}
	if oc, _ := first["output_config"].(map[string]any); oc["effort"] != "high" {
		t.Errorf("output_config = %v", first["output_config"])
	}
	if first["fallbacks"] != "default" {
		t.Errorf("fallbacks = %v", first["fallbacks"])
	}
	if !strings.Contains(paths[0], "server-side-fallback-2026-07-01") {
		t.Errorf("beta header missing: %v", paths[0])
	}
	names := map[string]bool{}
	if tl, ok := first["tools"].([]any); ok {
		for _, x := range tl {
			names[x.(map[string]any)["name"].(string)] = true
		}
	}
	for _, n := range []string{"list_datasets", "describe_dataset", "query_dataset", "compare_periods", "save_finding"} {
		if !names[n] {
			t.Errorf("tool %s not sent (have %v)", n, names)
		}
	}
	// The second request must carry the tool error back as is_error.
	raw, _ := json.Marshal(bodies[1])
	if !strings.Contains(string(raw), `"is_error":true`) || !strings.Contains(string(raw), "tenant id is required") {
		t.Errorf("tool error not returned to the model: %s", raw)
	}
}
