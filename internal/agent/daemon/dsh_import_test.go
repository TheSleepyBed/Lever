package daemon

import "testing"

func TestParseDSHProfileYAML(t *testing.T) {
	y := "- insert:\n    - id: llm-pi-ai-x\n      config:\n        provider: strata\n        apiKeyEnv: STRATA_API_KEY\n        baseURL: https://ai.example.xyz/v1\n        models:\n          - id: qwen-x\n            contextWindow: 131072\n            input: [text, image]\n- id: agent-default-model\n  config:\n    provider: strata\n    model: qwen-x\n"
	c := ParseDSHProfileYAML(y)
	if c.BaseURL != "https://ai.example.xyz/v1" || c.Model != "qwen-x" || c.APIKeyEnv != "STRATA_API_KEY" || c.ContextWindow != 131072 || !c.Vision {
		t.Fatalf("%+v", c)
	}
}
