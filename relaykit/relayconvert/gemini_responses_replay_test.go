package relayconvert

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/convmeta"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Real wire items include fields the intermediate Chat protocol cannot carry.
// Keep their order, IDs, opaque ciphertext and unknown fields on the next turn.
const encryptedResponsesOutput = `[
	{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"opaque-EC-123+/=","vendor_field":{"counter":9007199254740993}},
	{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Let me check.","annotations":[]}]},
	{"type":"function_call","id":"fc_1","call_id":"call_1","name":"weather","arguments":"{\"city\":\"Paris\"}","status":"completed"},
	{"type":"function_call","id":"fc_2","call_id":"call_2","name":"weather","arguments":"{\"city\":\"Tokyo\"}","status":"completed"}
]`

func responsesReplayFixture(t *testing.T, output string) (*dto.OpenAIResponsesResponse, *convmeta.Values) {
	t.Helper()
	var response dto.OpenAIResponsesResponse
	data := []byte(`{"id":"resp_1","model":"gpt-test-version","status":"completed","output":` + output + `,"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15,"output_tokens_details":{"reasoning_tokens":2}}}`)
	require.NoError(t, kitutil.Unmarshal(data, &response))
	require.NoError(t, PreserveGeminiResponsesOutput(&response, data))
	return &response, &convmeta.Values{ChannelMetaAttached: true, UpstreamModelName: "gpt-test", OriginModelName: "client-alias"}
}

func TestResponsesRawReplayCaptureIsOptIn(t *testing.T) {
	body := []byte(`{"output":` + encryptedResponsesOutput + `}`)
	var native dto.OpenAIResponsesResponse
	require.NoError(t, kitutil.Unmarshal(body, &native))
	for _, item := range native.Output {
		assert.Nil(t, item.Raw, "ordinary OpenAI decoding must not retain a raw JSON copy")
		assert.Nil(t, item.EncryptedContent, "ordinary OpenAI decoding must not parse opaque EC")
	}
	require.NoError(t, PreserveGeminiResponsesOutput(&native, body))
	require.NotNil(t, native.Output[0].EncryptedContent)
	assert.Equal(t, "opaque-EC-123+/=", *native.Output[0].EncryptedContent)
	clear(body)
	assert.Contains(t, string(native.Output[0].Raw), "9007199254740993", "captured JSON must survive reuse of the input buffer")

	var items []json.RawMessage
	require.NoError(t, kitutil.Unmarshal([]byte(encryptedResponsesOutput), &items))
	for _, eventType := range []string{"response.output_item.added", "response.output_item.done", "response.created", "response.completed", "response.done", "response.incomplete"} {
		t.Run(eventType, func(t *testing.T) {
			data := []byte(`{"type":"` + eventType + `","item":` + string(items[0]) + `,"response":{"output":` + encryptedResponsesOutput + `}}`)
			var event dto.ResponsesStreamResponse
			require.NoError(t, kitutil.Unmarshal(data, &event))
			assert.Nil(t, event.Item.Raw)
			assert.Nil(t, event.Item.EncryptedContent)
			for _, output := range event.Response.Output {
				assert.Nil(t, output.Raw)
				assert.Nil(t, output.EncryptedContent)
			}
			require.NoError(t, PreserveGeminiResponsesStreamOutput(&event, data))
			clear(data)
			switch eventType {
			case "response.output_item.done":
				assert.JSONEq(t, string(items[0]), string(event.Item.Raw))
				require.NotNil(t, event.Item.EncryptedContent)
				assert.Equal(t, "opaque-EC-123+/=", *event.Item.EncryptedContent)
			case "response.completed", "response.done", "response.incomplete":
				require.NotNil(t, event.Response.Output[0].EncryptedContent)
				assert.Equal(t, "opaque-EC-123+/=", *event.Response.Output[0].EncryptedContent)
				for i := range items {
					assert.JSONEq(t, string(items[i]), string(event.Response.Output[i].Raw))
				}
			default:
				assert.Nil(t, event.Item.Raw)
				for _, output := range event.Response.Output {
					assert.Nil(t, output.Raw)
				}
			}
		})
	}
}

func legacyResponsesContent(t *testing.T) (dto.GeminiChatContent, *convmeta.Values) {
	t.Helper()
	response, info := responsesReplayFixture(t, encryptedResponsesOutput)
	for i := range response.Output {
		response.Output[i].EncryptedContent = nil
	}
	converted, err := ConvertResponse(nil, info, types.RelayFormatGemini, response)
	require.NoError(t, err)
	content := converted.Value.(*dto.GeminiChatResponse).Candidates[0].Content
	parts, err := kitutil.Marshal(content.Parts)
	require.NoError(t, err)
	envelope := `new-api:responses:{"version":1,"model":"gpt-test","output":` + encryptedResponsesOutput + `,"parts":` + string(parts) + `}`
	signature, err := kitutil.Marshal(base64.StdEncoding.EncodeToString([]byte(envelope)))
	require.NoError(t, err)
	content.Parts = append(content.Parts, dto.GeminiPart{Thought: true, ThoughtSignature: signature})
	return content, info
}

func TestGeminiLegacyResponsesHistoryRoundTrip(t *testing.T) {
	content, info := legacyResponsesContent(t)
	request := &dto.GeminiChatRequest{Contents: []dto.GeminiChatContent{content}}
	before, err := kitutil.Marshal(request)
	require.NoError(t, err)
	next, err := ConvertRequest(nil, info, types.RelayFormatOpenAIResponses, request)
	require.NoError(t, err)
	assert.JSONEq(t, encryptedResponsesOutput, string(next.Value.(*dto.OpenAIResponsesRequest).Input))
	assert.Contains(t, string(next.Value.(*dto.OpenAIResponsesRequest).Input), "9007199254740993")
	after, err := kitutil.Marshal(request)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestGeminiResponsesReplayRejectsInvalidHistory(t *testing.T) {
	content, info := legacyResponsesContent(t)
	wire, err := kitutil.Marshal(content)
	require.NoError(t, err)
	for _, name := range []string{"edited text", "edited tool", "other model", "user role", "duplicate", "malformed", "other version", "system injection", "other protocol", "native Gemini"} {
		t.Run(name, func(t *testing.T) {
			var content dto.GeminiChatContent
			require.NoError(t, kitutil.Unmarshal(wire, &content))
			meta := *info
			target := types.RelayFormat(types.RelayFormatOpenAIResponses)
			signaturePart := &content.Parts[len(content.Parts)-1]
			switch name {
			case "edited text":
				content.Parts[0].Text += " edited"
			case "edited tool":
				for i := range content.Parts {
					if content.Parts[i].FunctionCall != nil {
						content.Parts[i].FunctionCall.FunctionName = "other"
						break
					}
				}
			case "other model":
				meta.UpstreamModelName = "other-model"
			case "user role":
				content.Role = "user"
			case "duplicate":
				content.Parts = append(content.Parts, *signaturePart)
			case "malformed":
				var signature string
				require.NoError(t, kitutil.Unmarshal(signaturePart.ThoughtSignature, &signature))
				signaturePart.ThoughtSignature, err = kitutil.Marshal(signature + "!")
				require.NoError(t, err)
			case "other version", "system injection":
				var signature string
				require.NoError(t, kitutil.Unmarshal(signaturePart.ThoughtSignature, &signature))
				envelope, err := base64.StdEncoding.DecodeString(signature)
				require.NoError(t, err)
				changed := strings.Replace(string(envelope), `"version":1`, `"version":2`, 1)
				if name == "system injection" {
					changed = strings.Replace(string(envelope), `"role":"assistant"`, `"role":"system"`, 1)
				}
				signaturePart.ThoughtSignature, err = kitutil.Marshal(base64.StdEncoding.EncodeToString([]byte(changed)))
				require.NoError(t, err)
			case "other protocol":
				target = types.RelayFormatOpenAI
			}
			request := &dto.GeminiChatRequest{Contents: []dto.GeminiChatContent{content}}
			if name == "native Gemini" {
				err = ApplyGeminiThinkingConfigChecked(request, &meta)
			} else {
				_, err = ConvertRequest(nil, &meta, target, request)
			}
			require.Error(t, err)
			assert.True(t, reasoning.IsClientError(err), "bad history must be returned as a client error")
			assert.NotContains(t, err.Error(), "opaque-EC")
		})
	}
}

func TestGeminiResponsesReplayNativeSignatureAndPlainHistory(t *testing.T) {
	request := &dto.GeminiChatRequest{Contents: []dto.GeminiChatContent{{Role: "model", Parts: []dto.GeminiPart{{Text: "hello", ThoughtSignature: json.RawMessage(`"bmF0aXZlLWdvb2dsZS1zaWduYXR1cmU="`)}}}}}
	require.NoError(t, ApplyGeminiThinkingConfigChecked(request, nil))
	assert.JSONEq(t, `"bmF0aXZlLWdvb2dsZS1zaWduYXR1cmU="`, string(request.Contents[0].Parts[0].ThoughtSignature))
	response, info := responsesReplayFixture(t, `[ {"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]} ]`)
	result, err := ConvertResponse(nil, info, types.RelayFormatGemini, response)
	require.NoError(t, err)
	for _, part := range result.Value.(*dto.GeminiChatResponse).Candidates[0].Content.Parts {
		assert.Empty(t, part.ThoughtSignature)
	}
}

func TestGeminiResponsesEncryptedContentIsNotFabricatedIntoSignature(t *testing.T) {
	response, info := responsesReplayFixture(t, encryptedResponsesOutput)
	_, err := ConvertResponse(nil, info, types.RelayFormatGemini, response)
	require.ErrorContains(t, err, "cannot be represented as a native Gemini thought signature")
	assert.NotContains(t, err.Error(), "opaque-EC")
	for _, eventType := range []string{"response.output_item.done", "response.completed", "response.incomplete"} {
		t.Run(eventType, func(t *testing.T) {
			state, err := NewResponseStreamState(types.RelayFormatOpenAIResponses, types.RelayFormatGemini, ResponseStreamOptions{})
			require.NoError(t, err)
			event := &dto.ResponsesStreamResponse{Type: eventType, Response: response}
			if eventType == "response.output_item.done" {
				event.Response = nil
				event.Item = &response.Output[0]
			}
			chunks, err := ConvertStreamResponseChunk(nil, info, state, event)
			require.ErrorContains(t, err, "cannot be represented as a native Gemini thought signature")
			assert.Empty(t, chunks)
			assert.NotContains(t, err.Error(), "opaque-EC")
		})
	}
}
