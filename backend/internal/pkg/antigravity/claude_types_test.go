package antigravity

import (
	"encoding/json"
	"testing"
)

func TestDefaultModels_ContainsNewAndLegacyImageModels(t *testing.T) {
	t.Parallel()

	models := DefaultModels()
	byID := make(map[string]ClaudeModel, len(models))
	for _, m := range models {
		byID[m.ID] = m
	}

	requiredIDs := []string{
		"claude-fable-5-1",
		"claude-fable-5",
		"claude-opus-4-8",
		"claude-opus-4-6-thinking",
		"gemini-2.5-flash-image",
		"gemini-2.5-flash-image-preview",
		"gemini-3.1-flash-image",
		"gemini-3.1-flash-image-preview",
		"gemini-3-pro-image", // legacy compatibility
		"gemini-3.6-flash",
		"gemini-3.6-flash-high",
		"gemini-3.6-flash-low",
		"gemini-3.6-flash-medium",
		"gemini-3.6-flash-tiered",
		"gemini-3.7-flash",
		"gemini-3.7-flash-high",
		"gemini-3.7-flash-low",
		"gemini-3.7-flash-medium",
		"gemini-3.7-flash-tiered",
		"gemini-3.8-flash",
		"gemini-3.8-flash-high",
		"gemini-3.8-flash-low",
		"gemini-3.8-flash-medium",
		"gemini-3.8-flash-tiered",
		"gemini-4-argon-high",
		"gemini-4-argon-low",
		"gemini-4-argon-medium",
		"claude-opus-5-5-high",
		"claude-opus-5-5-low",
		"claude-opus-5-5-medium",
		"claude-sonnet-5-5-high",
		"claude-sonnet-5-5-low",
		"claude-sonnet-5-5-medium",
	}

	for _, id := range requiredIDs {
		if _, ok := byID[id]; !ok {
			t.Fatalf("expected model %q to be exposed in DefaultModels", id)
		}
	}
}

func TestClaudeContentItem_ThinkingAlwaysHasSignature(t *testing.T) {
	t.Parallel()

	data, err := json.Marshal(ClaudeContentItem{Type: "thinking", Thinking: "plan"})
	if err != nil {
		t.Fatal(err)
	}
	wantSig := placeholderThinkingSignature("plan")
	if wantSig == "" {
		t.Fatal("placeholder signature must not be empty")
	}
	if got, want := string(data), `{"thinking":"plan","signature":"`+wantSig+`","type":"thinking"}`; got != want {
		t.Fatalf("thinking block = %s, want %s", got, want)
	}

	data, err = json.Marshal(ClaudeContentItem{Type: "text", Text: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), `{"type":"text","text":"hi"}`; got != want {
		t.Fatalf("text block = %s, want %s", got, want)
	}
}

func TestClaudeContentItem_ThinkingPlaceholderSignatureDeterministic(t *testing.T) {
	t.Parallel()

	sig := placeholderThinkingSignature("reasoning body")
	if sig == "" {
		t.Fatal("placeholder signature must not be empty")
	}
	if sig != placeholderThinkingSignature("reasoning body") {
		t.Fatal("identical thinking text must produce identical signatures")
	}
	if sig == placeholderThinkingSignature("other body") {
		t.Fatal("different thinking text must produce different signatures")
	}

	data, err := json.Marshal(ClaudeContentItem{Type: "thinking", Thinking: "reasoning body"})
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Signature string `json:"signature"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Signature != sig {
		t.Fatalf("thinking signature = %q, want placeholder %q", wire.Signature, sig)
	}
}

func TestIsGeminiReasoningModel_IncludesProAgent(t *testing.T) {
	t.Parallel()

	if !IsGeminiReasoningModel("gemini-pro-agent") {
		t.Fatal("expected gemini-pro-agent to be recognized as a Gemini reasoning model")
	}
	if !IsGeminiReasoningModel("gemini-3.8-flash-high") {
		t.Fatal("expected gemini-3.8-flash-high to be recognized as a Gemini reasoning model")
	}
	if !IsGeminiReasoningModel("gemini-4-argon") {
		t.Fatal("expected gemini-4-argon to be recognized as a Gemini reasoning model")
	}
	if !IsGeminiReasoningModel("gemini-4-argon-high") {
		t.Fatal("expected gemini-4-argon-high to be recognized as a Gemini reasoning model")
	}
	if IsGeminiReasoningModel("gemini-2.5-flash") {
		t.Fatal("did not expect gemini-2.5-flash to be recognized as a Gemini reasoning model")
	}
}
