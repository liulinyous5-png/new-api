package dto

import (
	"testing"

	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGeminiChatResponseUsageMetadataPresence(t *testing.T) {
	var missing GeminiChatResponse
	require.NoError(t, kitutil.Unmarshal([]byte(`{"candidates":[]}`), &missing))
	assert.False(t, missing.HasUsageMetadata)
	assert.Nil(t, missing.GetUsageMetadata())

	var empty GeminiChatResponse
	require.NoError(t, kitutil.Unmarshal([]byte(`{"candidates":[],"usageMetadata":{}}`), &empty))
	assert.True(t, empty.HasUsageMetadata)
	require.NotNil(t, empty.GetUsageMetadata())
	assert.False(t, HasGeminiUsageMetadataTokens(empty.GetUsageMetadata()))

	var populated GeminiChatResponse
	require.NoError(t, kitutil.Unmarshal([]byte(`{"candidates":[],"usageMetadata":{"promptTokenCount":3}}`), &populated))
	assert.True(t, populated.HasUsageMetadata)
	require.NotNil(t, populated.GetUsageMetadata())
	assert.True(t, HasGeminiUsageMetadataTokens(populated.GetUsageMetadata()))
}

func TestGeminiChatResponseMarshalKeepsUsageMetadataField(t *testing.T) {
	data, err := kitutil.Marshal(GeminiChatResponse{})
	require.NoError(t, err)
	assert.Contains(t, string(data), `"usageMetadata"`)
}

func TestGeminiUsageDetailsNeverMarshalNull(t *testing.T) {
	for _, details := range []string{"", `,"promptTokensDetails":null,"toolUsePromptTokensDetails":null,"candidatesTokensDetails":null`, `,"promptTokensDetails":[],"toolUsePromptTokensDetails":[],"candidatesTokensDetails":[]`, `,"promptTokensDetails":[{"modality":"TEXT","tokenCount":3}],"toolUsePromptTokensDetails":[{"modality":"TEXT","tokenCount":1}],"candidatesTokensDetails":[{"modality":"AUDIO","tokenCount":2}]`} {
		t.Run(details, func(t *testing.T) {
			var response GeminiChatResponse
			require.NoError(t, kitutil.Unmarshal([]byte(`{"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5`+details+`}}`), &response))
			originalUsage, err := kitutil.Marshal(response.UsageMetadata)
			require.NoError(t, err)
			data, err := kitutil.Marshal(response)
			require.NoError(t, err)
			var wire struct {
				Usage map[string]any `json:"usageMetadata"`
			}
			require.NoError(t, kitutil.Unmarshal(data, &wire))
			assert.Equal(t, float64(5), wire.Usage["totalTokenCount"])
			for _, field := range []string{"promptTokensDetails", "toolUsePromptTokensDetails", "candidatesTokensDetails"} {
				assert.IsType(t, []any{}, wire.Usage[field], field)
			}
			var decoded GeminiChatResponse
			require.NoError(t, kitutil.Unmarshal(data, &decoded))
			assert.Equal(t, append([]GeminiPromptTokensDetails{}, response.UsageMetadata.PromptTokensDetails...), decoded.UsageMetadata.PromptTokensDetails)
			assert.Equal(t, append([]GeminiPromptTokensDetails{}, response.UsageMetadata.CandidatesTokensDetails...), decoded.UsageMetadata.CandidatesTokensDetails)
			assert.Equal(t, append([]GeminiPromptTokensDetails{}, response.UsageMetadata.ToolUsePromptTokensDetails...), decoded.UsageMetadata.ToolUsePromptTokensDetails)
			afterUsage, err := kitutil.Marshal(response.UsageMetadata)
			require.NoError(t, err)
			assert.Equal(t, originalUsage, afterUsage, "Gemini serialization must not mutate shared usage snapshots")
		})
	}
}
