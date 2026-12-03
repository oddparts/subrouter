package proxy

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// Synthetic fixtures pin only the undocumented shapes the adapter recognizes.
// They contain no captured user request, local path, credential or session id.
func TestClaudeCodePinnedCompatibilityFixtures(t *testing.T) {
	raw, err := os.ReadFile("testdata/claude-code-" + claudeCodeTestedClientVersion + "/classifier.json")
	if err != nil {
		t.Fatal(err)
	}
	var req ccRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatal(err)
	}
	if !ccIsClassifier(req) {
		t.Fatal("pinned classifier request is no longer recognized")
	}
	if ccIsClassifier(ccDecode(t, `{"system":"An ordinary application prompt","messages":[]}`)) {
		t.Fatal("ordinary request recognized as classifier")
	}
	req["output_config"] = map[string]any{"format": map[string]any{"type": "json_schema"}}
	ccPrepareClassifier(req)
	cfg := req["output_config"].(map[string]any)
	if cfg["format"] == nil || req["stream"] != false || req["thinking"] != nil {
		t.Fatalf("classifier policy discarded output config: %v", req)
	}
	for _, name := range []string{"codex", "openai", "kimi", "qwen-token"} {
		id := claudeCodeAlias(name, "model-1")
		if !strings.Contains(strings.ToLower(id), "claude") {
			t.Fatalf("picker alias no longer satisfies pinned client filter: %s", id)
		}
	}
}

func TestClaudeCodeAliasesKeepDottedProviderIdentity(t *testing.T) {
	for _, name := range []string{"my.api", "openai.cloud", "codex.cloud"} {
		alias := claudeCodeAlias(name, "vendor/model.1")
		route, id, _ := parseClaudeCodeModel(alias)
		if route != name || id != "vendor/model.1" {
			t.Fatalf("alias=%s selected=%s/%s", alias, route, id)
		}
	}
}
