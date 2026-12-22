package antigravity

import (
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/gatewayprompt"
	"github.com/stretchr/testify/require"
)

func TestSystemInstructionOnlyUsesClientOrNeutralText(t *testing.T) {
	for _, system := range []json.RawMessage{nil, json.RawMessage(`null`), json.RawMessage(`" "`), json.RawMessage(`[]`)} {
		result := buildSystemInstruction(system, "claude-sonnet-4-5", TransformOptions{
			EnableIdentityPatch: true, IdentityPatch: "platform identity", EnableMCPXML: true,
		}, []ClaudeTool{{Name: "mcp__example"}})
		require.Equal(t, []GeminiPart{{Text: gatewayprompt.NeutralInstructions}}, result.Parts)
	}
	client := "  You are an interactive CLI tool.\nInstructions from: my project  "
	raw, err := json.Marshal(client)
	require.NoError(t, err)
	result := buildSystemInstruction(raw, "gpt-6.2-sol", TransformOptions{
		EnableIdentityPatch: true, IdentityPatch: "platform identity", EnableMCPXML: true,
	}, []ClaudeTool{{Name: "mcp__example"}})
	require.Equal(t, []GeminiPart{{Text: client}}, result.Parts)

	result = buildSystemInstruction(json.RawMessage(`[{"type":"text","text":"First"},{"type":"text","text":"Second"}]`), "model", TransformOptions{}, nil)
	require.Equal(t, []GeminiPart{{Text: "First"}, {Text: "Second"}}, result.Parts)
}
