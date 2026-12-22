package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func requireOnlyNeutralInstructionsAdded(t *testing.T, original, forwarded []byte) {
	t.Helper()
	if value := gjson.GetBytes(original, "instructions"); value.Type == gjson.String && value.String() != "" {
		require.Equal(t, original, forwarded)
		return
	}
	require.Equal(t, neutralGatewayInstructions, gjson.GetBytes(forwarded, "instructions").String())
	originalWithoutInstructions, err := sjson.DeleteBytes(original, "instructions")
	require.NoError(t, err)
	forwardedWithoutInstructions, err := sjson.DeleteBytes(forwarded, "instructions")
	require.NoError(t, err)
	require.Equal(t, originalWithoutInstructions, forwardedWithoutInstructions)
}

func TestNeutralInstructionsOnlyFillEmptyValues(t *testing.T) {
	for _, test := range []struct {
		name, field string
		fill        bool
	}{
		{"missing", "", true},
		{"null", `,"instructions":null`, true},
		{"empty", `,"instructions":""`, true},
		{"whitespace", `,"instructions":" \n\t "`, true},
		{"client", `,"instructions":"  Client identity and rules.\n  "`, false},
		{"invalid number", `,"instructions":123`, false},
		{"invalid object", `,"instructions":{"text":"client"}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := []byte(`{"model":"gpt-6.2-sol","input":[{"role":"developer","content":"Original system"},{"role":"user","content":"hello","nonce":9007199254740993}],"temperature":0.7` + test.field + `}`)
			updated, err := ensureNeutralInstructionsBytes(body)
			require.NoError(t, err)
			if test.fill {
				require.Equal(t, neutralGatewayInstructions, gjson.GetBytes(updated, "instructions").String())
			} else {
				require.Equal(t, body, updated, "populated client instructions must retain their bytes")
			}
			for _, field := range []string{"model", "input", "temperature"} {
				require.Equal(t, gjson.GetBytes(body, field).Raw, gjson.GetBytes(updated, field).Raw)
			}
			var decoded map[string]any
			require.NoError(t, json.Unmarshal(body, &decoded))
			require.Equal(t, test.fill, ensureNeutralInstructions(decoded))
			if test.fill {
				require.Equal(t, neutralGatewayInstructions, decoded["instructions"])
			}
			require.False(t, ensureNeutralInstructions(decoded), "repeated processing must not append instructions")
		})
	}
}

func TestNeutralAntigravityGeminiSystemPreservesClientText(t *testing.T) {
	for _, field := range []string{"", `,"systemInstruction":null`, `,"systemInstruction":{"parts":[]}`} {
		body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]` + field + `}`)
		updated, err := injectIdentityPatchToGeminiRequest(body)
		require.NoError(t, err)
		require.Equal(t, neutralGatewayInstructions, gjson.GetBytes(updated, "systemInstruction.parts.0.text").String())
		require.Equal(t, gjson.GetBytes(body, "contents").Raw, gjson.GetBytes(updated, "contents").Raw)
	}
	body := []byte(`{"systemInstruction":{"parts":[{"text":"  Client instructions.  "}]},"contents":[]}`)
	updated, err := injectIdentityPatchToGeminiRequest(body)
	require.NoError(t, err)
	require.Equal(t, body, updated)
}

func TestNeutralClaudeSystemPreservesMessagesAndClientBlocks(t *testing.T) {
	for _, test := range []struct {
		name, field string
		fill        bool
	}{
		{"missing", "", true},
		{"null", `,"system":null`, true},
		{"empty", `,"system":" \n "`, true},
		{"empty array", `,"system":[]`, true},
		{"empty block", `,"system":[{"type":"text","text":" "}]`, true},
		{"client string", `,"system":"You are OpenCode, the best coding agent on the planet."`, false},
		{"client blocks", `,"system":[{"type":"text","text":"Project rules","cache_control":{"type":"ephemeral","ttl":"1h"}}]`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := []byte(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hello"}]` + test.field + `}`)
			updated := ensureNeutralClaudeSystem(body)
			if test.fill {
				require.Equal(t, neutralGatewayInstructions, gjson.GetBytes(updated, "system").String())
			} else {
				require.Equal(t, body, updated)
			}
			require.Equal(t, gjson.GetBytes(body, "messages").Raw, gjson.GetBytes(updated, "messages").Raw)
			require.Equal(t, updated, ensureNeutralClaudeSystem(updated))
			// The OAuth compatibility path must not restore identity or project
			// templates, including when their old settings were left enabled.
			svc := &GatewayService{}
			forwarded := svc.applyClaudeCodeOAuthMimicryToBody(context.Background(), nil,
				&Account{Type: AccountTypeOAuth}, body, nil, "claude-sonnet-4-5")
			require.Equal(t, gjson.GetBytes(updated, "system").Raw, gjson.GetBytes(forwarded, "system").Raw)
			require.Equal(t, gjson.GetBytes(body, "messages").Raw, gjson.GetBytes(forwarded, "messages").Raw)
		})
	}
}

func TestNeutralInstructionsHTTPForwardPaths(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, accountType := range []string{AccountTypeAPIKey, AccountTypeOAuth} {
		for _, passthrough := range []bool{false, true} {
			for _, field := range []string{"", `,"instructions":"  Keep my client instructions.  "`} {
				t.Run(accountType+"/"+map[bool]string{false: "normal", true: "passthrough"}[passthrough]+"/"+field, func(t *testing.T) {
					body := []byte(`{"model":"gpt-6.2-sol","input":[{"role":"user","content":"hello"}],"stream":false` + field + `}`)
					upstream := &httpUpstreamRecorder{resp: &http.Response{
						StatusCode: http.StatusBadRequest,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(bytes.NewBufferString(`{"error":{"type":"invalid_request_error","message":"mock upstream validation error"}}`)),
					}}
					svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
					account := &Account{ID: 1, Platform: PlatformOpenAI, Type: accountType, Concurrency: 1,
						Credentials: map[string]any{"api_key": "test", "access_token": "test", "chatgpt_account_id": "test"},
						Extra:       map[string]any{"use_responses_api": true, "openai_passthrough": passthrough}}
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
					_, err := svc.Forward(context.Background(), c, account, body)
					require.Error(t, err)
					require.NotNil(t, upstream.lastReq)
					want := "  Keep my client instructions.  "
					if field == "" {
						want = neutralGatewayInstructions
					}
					require.Equal(t, want, gjson.GetBytes(upstream.lastBody, "instructions").String())
					require.Equal(t, "gpt-6.2-sol", gjson.GetBytes(upstream.lastBody, "model").String())
					require.Equal(t, "hello", gjson.GetBytes(upstream.lastBody, "input.0.content").String())
					require.NotContains(t, string(upstream.lastBody), "based on GPT")
				})
			}
		}
	}
}
