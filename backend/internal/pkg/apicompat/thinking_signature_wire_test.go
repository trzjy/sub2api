package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// Thinking blocks must always carry a non-empty `signature` (Anthropic wire
// shape); strict clients such as Claude Code print the whole block as raw JSON
// when it is empty, and Grok Build fails with "missing field `signature`".
func TestAnthropicContentBlock_ThinkingAlwaysHasSignature(t *testing.T) {
	data, err := json.Marshal(AnthropicContentBlock{Type: "thinking", Thinking: "plan"})
	require.NoError(t, err)
	wantSig := placeholderThinkingSignature("plan")
	require.NotEmpty(t, wantSig)
	require.JSONEq(t, `{"type":"thinking","thinking":"plan","signature":"`+wantSig+`"}`, string(data))

	data, err = json.Marshal(AnthropicContentBlock{Type: "thinking", Signature: "sig"})
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"thinking","thinking":"","signature":"sig"}`, string(data))

	data, err = json.Marshal(AnthropicContentBlock{Type: "text", Text: "hi"})
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"text","text":"hi"}`, string(data))
}

// The placeholder must be non-empty, opaque, and stable for identical content
// so a thinking block never regresses to signature:"" between turns.
func TestPlaceholderThinkingSignature(t *testing.T) {
	sig := placeholderThinkingSignature("a deterministic thought")
	require.NotEmpty(t, sig)
	require.Len(t, sig, 22, "base64.RawURLEncoding of 16 bytes")
	require.Equal(t, sig, placeholderThinkingSignature("a deterministic thought"), "same content must yield the same signature")
	require.NotEqual(t, sig, placeholderThinkingSignature("different thought"), "different content must yield a different signature")
	require.NotContains(t, sig, "+")
	require.NotContains(t, sig, "/")
	require.NotContains(t, sig, "=")
}

// A thinking block with no upstream signature must still serialize with a
// non-empty signature so encoding agents render grey thinking text instead of
// dumping the raw JSON block.
func TestAnthropicContentBlock_EmptySignatureFilledWithPlaceholder(t *testing.T) {
	data, err := json.Marshal(AnthropicContentBlock{Type: "thinking", Thinking: "**My Analytical Reasoning Process**"})
	require.NoError(t, err)
	var wire struct {
		Type      string `json:"type"`
		Thinking  string `json:"thinking"`
		Signature string `json:"signature"`
	}
	require.NoError(t, json.Unmarshal(data, &wire))
	require.Equal(t, "thinking", wire.Type)
	require.Equal(t, "**My Analytical Reasoning Process**", wire.Thinking)
	require.NotEmpty(t, wire.Signature)
	require.Equal(t, placeholderThinkingSignature("**My Analytical Reasoning Process**"), wire.Signature)
}
