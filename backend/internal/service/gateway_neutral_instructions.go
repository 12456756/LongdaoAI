package service

import (
	"fmt"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/gatewayprompt"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Only an empty upstream instructions field may receive this compatibility
// placeholder. It must never identify a model or add platform behavior rules.
const neutralGatewayInstructions = gatewayprompt.NeutralInstructions

func ensureNeutralInstructions(reqBody map[string]any) bool {
	if reqBody == nil {
		return false
	}
	value, exists := reqBody["instructions"]
	if exists && value != nil {
		text, ok := value.(string)
		if !ok || strings.TrimSpace(text) != "" {
			return false
		}
	}
	reqBody["instructions"] = neutralGatewayInstructions
	return true
}

// Use a surgical JSON edit so that populated client instructions and all other
// fields, including large message histories, retain their original bytes.
func ensureNeutralInstructionsBytes(body []byte) ([]byte, error) {
	value := gjson.GetBytes(body, "instructions")
	if value.Exists() && value.Type != gjson.Null &&
		(value.Type != gjson.String || strings.TrimSpace(value.String()) != "") {
		return body, nil
	}
	updated, err := sjson.SetBytes(body, "instructions", neutralGatewayInstructions)
	if err != nil {
		return nil, fmt.Errorf("set empty upstream instructions placeholder: %w", err)
	}
	return updated, nil
}

// Claude's native field is system. Preserve populated system blocks and the
// messages array; never move system instructions into invented chat messages.
func ensureNeutralClaudeSystem(body []byte) []byte {
	value := gjson.GetBytes(body, "system")
	if value.IsArray() {
		for _, block := range value.Array() {
			if block.Get("type").String() != "text" || strings.TrimSpace(block.Get("text").String()) != "" {
				return body
			}
		}
	} else if value.Exists() && value.Type != gjson.Null &&
		(value.Type != gjson.String || strings.TrimSpace(value.String()) != "") {
		return body
	}
	updated, err := sjson.SetBytes(body, "system", neutralGatewayInstructions)
	if err != nil {
		return body
	}
	return updated
}
