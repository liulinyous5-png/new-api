package openai

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGeminiChatToolSignaturesRoundTrip(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	const usage = `"usage":{"prompt_tokens":7,"completion_tokens":5,"total_tokens":12}`
	const signedA = `{"id":"a","type":"function","function":{"name":"lookup","arguments":"{\"value\":7}"},"extra_content":{"google":{"thought_signature":"c2lnLWE="}}}`
	const unsigned = `{"id":"u","type":"function","function":{"name":"lookup","arguments":"{\"value\":8}"}}`
	const signedB = `{"id":"b","type":"function","function":{"name":"lookup","arguments":"{\"value\":9}"},"extra_content":{"google":{"thought_signature":"c2lnLWI="}}}`
	const response = `{"model":"gpt-test","choices":[{"index":3,"message":{"role":"assistant","content":"calls","tool_calls":[` + unsigned + `,` + signedA + `]},"finish_reason":"tool_calls"},{"index":9,"message":{"role":"assistant","tool_calls":[` + signedB + `]},"finish_reason":"tool_calls"}],` + usage + `}`
	initial := `{"choices":[{"index":3,"delta":{"tool_calls":[{"index":0,"id":"u","function":{"name":"lookup","arguments":"{\"value\":8}"}},{"index":1,"id":"a","function":{"name":"lookup","arguments":"{\"value\":"}}]}},{"index":9,"delta":{"tool_calls":[{"id":"b","function":{"name":"lookup","arguments":"{\"value\":9}"},"extra_content":{"google":{"thought_signature":"c2lnLWI="}}}]}}]}`
	late := `{"choices":[{"index":3,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"7}"},"extra_content":{"google":{"thought_signature":"c2lnLWE="}}}]}}]}`
	finish := `{"choices":[{"index":3,"delta":{},"finish_reason":"tool_calls"},{"index":9,"delta":{},"finish_reason":"tool_calls"}],` + usage + `}`
	finalSignature := `{"choices":[{"index":3,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"7}"},"extra_content":{"google":{"thought_signature":"c2lnLWE="}}}]},"finish_reason":"tool_calls"},{"index":9,"delta":{},"finish_reason":"tool_calls"}],` + usage + `}`
	for _, tc := range []struct {
		name   string
		events []string
	}{
		{name: "json"},
		{name: "stream late signature", events: []string{initial, late, finish}},
		{name: "stream final signature", events: []string{initial, finalSignature}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := tc.events != nil
			body := response
			if stream {
				body = "data: " + strings.Join(tc.events, "\n\ndata: ") + "\n\ndata: [DONE]\n\n"
			}
			for _, format := range []types.RelayFormat{types.RelayFormatOpenAI, types.RelayFormatGemini} {
				c, recorder, resp, info := newResponsesChatTestContext(t, body, stream)
				info.RelayFormat = format
				info.RelayMode = relayconstant.RelayModeChatCompletions
				handler := OpenaiHandler
				if stream {
					handler = OaiStreamHandler
				}
				gotUsage, apiErr := handler(c, info, resp)
				require.Nil(t, apiErr)
				require.NotNil(t, gotUsage)
				assert.Equal(t, 12, gotUsage.TotalTokens)
				if info.StreamStatus != nil {
					assert.False(t, info.StreamStatus.HasErrors())
				}
				if format == types.RelayFormatOpenAI {
					assert.Nil(t, info.ChatToGeminiStreamState)
					assert.Equal(t, body, recorder.Body.String(), "native OpenAI wire must remain unchanged")
					continue
				}
				messages := []string{recorder.Body.String()}
				if stream {
					messages = nil
					for line := range strings.SplitSeq(recorder.Body.String(), "\n") {
						if data, ok := strings.CutPrefix(line, "data: "); ok {
							messages = append(messages, data)
						}
					}
				}
				contents := map[int64]dto.GeminiChatContent{}
				for _, message := range messages {
					var gemini dto.GeminiChatResponse
					require.NoError(t, common.UnmarshalJsonStr(message, &gemini))
					for _, candidate := range gemini.Candidates {
						content := contents[candidate.Index]
						content.Role = "model"
						content.Parts = append(content.Parts, candidate.Content.Parts...)
						contents[candidate.Index] = content
					}
				}
				for _, index := range []int64{3, 9} {
					content := contents[index]
					require.NotEmpty(t, content.Parts)
					next, err := service.ConvertRequest(c, info, types.RelayFormatOpenAI, &dto.GeminiChatRequest{Contents: []dto.GeminiChatContent{content}})
					require.NoError(t, err)
					request, ok := next.Value.(*dto.GeneralOpenAIRequest)
					require.True(t, ok)
					require.Len(t, request.Messages, 1)
					expected := `[` + unsigned + `,` + signedA + `]`
					if index == 9 {
						expected = `[` + signedB + `]`
					}
					assert.JSONEq(t, expected, string(request.Messages[0].ToolCalls), "signature must stay on its original tool call")
				}
			}
		})
	}
}

func TestGeminiChatEncryptedReasoningRoundTrip(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	const detailsA = `[{"type":"reasoning.encrypted","data":"++//AQ==","format":"google-gemini-v1","index":0},{"type":"reasoning.encrypted","data":"c2lnLWI=","format":"google-gemini-v1","index":1}]`
	const detailsB = `[{"type":"reasoning.encrypted","data":"c2lnLWM=","format":"google-gemini-v1","index":0}]`
	const usage = `"usage":{"prompt_tokens":7,"completion_tokens":5,"total_tokens":12}`
	const tool = `{"id":"call-a","type":"function","function":{"name":"lookup","arguments":"{}"},"extra_content":{"google":{"thought_signature":"++//"}}}`
	const response = `{"model":"gpt-test","choices":[{"index":3,"message":{"role":"assistant","content":"hello","reasoning_details":` + detailsA + `,"tool_calls":[` + tool + `]},"finish_reason":"tool_calls"},{"index":9,"message":{"role":"assistant","content":"other","reasoning_details":` + detailsB + `},"finish_reason":"stop"}],` + usage + `}`
	initial := `{"choices":[{"index":3,"delta":{"content":"hel","tool_calls":[` + tool + `]}},{"index":9,"delta":{"content":"other"}}]}`
	// Deliberately change array order: encrypted state must follow choice.index.
	late := `{"choices":[{"index":9,"delta":{"reasoning_details":` + detailsB + `}},{"index":3,"delta":{"content":"lo","reasoning_details":` + detailsA + `}}]}`
	finish := `{"choices":[{"index":3,"delta":{},"finish_reason":"tool_calls"},{"index":9,"delta":{},"finish_reason":"stop"}],` + usage + `}`
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			body := response
			if stream {
				body = "data: " + strings.Join([]string{initial, late, finish}, "\n\ndata: ") + "\n\ndata: [DONE]\n\n"
			}
			for _, format := range []types.RelayFormat{types.RelayFormatOpenAI, types.RelayFormatGemini} {
				c, recorder, resp, info := newResponsesChatTestContext(t, body, stream)
				info.RelayFormat = format
				handler := OpenaiHandler
				if stream {
					handler = OaiStreamHandler
				}
				usage, apiErr := handler(c, info, resp)
				require.Nil(t, apiErr)
				require.NotNil(t, usage)
				assert.Equal(t, 12, usage.TotalTokens)
				if info.StreamStatus != nil {
					assert.False(t, info.StreamStatus.HasErrors())
				}
				if format == types.RelayFormatOpenAI {
					assert.Equal(t, body, recorder.Body.String())
					assert.Nil(t, info.ChatToGeminiStreamState)
					continue
				}
				frames := []string{recorder.Body.String()}
				if stream {
					frames = nil
					for line := range strings.SplitSeq(recorder.Body.String(), "\n") {
						if data, ok := strings.CutPrefix(line, "data: "); ok {
							frames = append(frames, data)
						}
					}
				}
				histories := map[int64][]dto.GeminiChatContent{}
				for _, frame := range frames {
					var gemini dto.GeminiChatResponse
					require.NoError(t, common.UnmarshalJsonStr(frame, &gemini))
					for _, candidate := range gemini.Candidates {
						histories[candidate.Index] = append(histories[candidate.Index], candidate.Content)
					}
				}
				for index, expected := range map[int64]string{3: detailsA, 9: detailsB} {
					history := histories[index]
					require.NotEmpty(t, history)
					var signatures []string
					for _, content := range history {
						for _, part := range content.Parts {
							if part.FunctionCall == nil && len(part.ThoughtSignature) > 0 {
								var signature string
								require.NoError(t, common.Unmarshal(part.ThoughtSignature, &signature))
								signatures = append(signatures, signature)
							}
						}
					}
					var expectedSignatures []string
					for _, detail := range gjson.Parse(expected).Array() {
						expectedSignatures = append(expectedSignatures, detail.Get("data").String())
					}
					assert.Equal(t, expectedSignatures, signatures, "upstream signature strings must be returned exactly, without an envelope")
					request := &dto.GeminiChatRequest{Contents: history}
					require.NoError(t, relayconvert.ValidateNativeGeminiReplay(request))
					before, err := common.Marshal(request)
					require.NoError(t, err)
					adaptor := &Adaptor{}
					adaptor.Init(info)
					next, err := adaptor.ConvertGeminiRequest(c, info, request)
					require.NoError(t, err)
					wire, err := common.Marshal(next)
					require.NoError(t, err)
					assert.Equal(t, int64(1), gjson.GetBytes(wire, "messages.#").Int())
					assert.JSONEq(t, expected, gjson.GetBytes(wire, "messages.0.reasoning_details").Raw)
					if index == 3 {
						var chat dto.GeneralOpenAIRequest
						require.NoError(t, common.Unmarshal(wire, &chat))
						var text strings.Builder
						for _, part := range chat.Messages[0].ParseContent() {
							text.WriteString(part.Text)
						}
						assert.Equal(t, "hello", text.String())
						assert.Equal(t, "++//", gjson.GetBytes(wire, "messages.0.tool_calls.0.extra_content.google.thought_signature").String())
					}
					after, err := common.Marshal(request)
					require.NoError(t, err)
					assert.Equal(t, before, after, "conversion must not mutate client history")
				}
			}
		})
	}
}

func TestGeminiChatNativeSignatureReplay(t *testing.T) {
	for _, signature := range []string{"++//AQ==", "--__AQ==", "opaque-signature"} {
		t.Run(signature, func(t *testing.T) {
			c, _, _, info := newResponsesChatTestContext(t, "", false)
			info.RelayFormat = types.RelayFormatGemini
			raw, err := common.Marshal(signature)
			require.NoError(t, err)
			request := &dto.GeminiChatRequest{Contents: []dto.GeminiChatContent{{Role: "model", Parts: []dto.GeminiPart{{Text: "1517", ThoughtSignature: raw}}}}}
			adaptor := &Adaptor{}
			adaptor.Init(info)
			next, err := adaptor.ConvertGeminiRequest(c, info, request)
			require.NoError(t, err)
			wire, err := common.Marshal(next)
			require.NoError(t, err)
			assert.Equal(t, signature, gjson.GetBytes(wire, "messages.0.reasoning_details.0.data").String(), "even SDK URL-safe serialization must be forwarded verbatim")
			assert.Equal(t, "google-gemini-v1", gjson.GetBytes(wire, "messages.0.reasoning_details.0.format").String())
			request.Contents[0].Role = "user"
			_, err = adaptor.ConvertGeminiRequest(c, info, request)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), signature)
		})
	}
}

func TestGeminiChatLegacyHistoryStillAccepted(t *testing.T) {
	const details = `[{"type":"reasoning.encrypted","data":"opaque-secret","format":"google-gemini-v1","index":7,"future":{"integer":9007199254740993}}]`
	// Previously issued histories remain readable, but no new response issues this envelope.
	envelope := `new-api:chat:v1{"version":1,"model":"gpt-test","reasoning_details":` + details + `,"parts":[{"text":"hello"}]}`
	signature, err := common.Marshal(base64.StdEncoding.EncodeToString([]byte(envelope)))
	require.NoError(t, err)
	request := &dto.GeminiChatRequest{Contents: []dto.GeminiChatContent{{Role: "model", Parts: []dto.GeminiPart{{Text: "hello"}, {Thought: true, ThoughtSignature: signature}}}}}
	c, _, _, info := newResponsesChatTestContext(t, "", false)
	info.RelayFormat = types.RelayFormatGemini
	adaptor := &Adaptor{}
	adaptor.Init(info)
	next, err := adaptor.ConvertGeminiRequest(c, info, request)
	require.NoError(t, err)
	wire, err := common.Marshal(next)
	require.NoError(t, err)
	assert.JSONEq(t, details, gjson.GetBytes(wire, "messages.0.reasoning_details").Raw)
	require.Error(t, relayconvert.ValidateNativeGeminiReplay(request), "legacy envelopes must never reach a native Google upstream")
	request.Contents[0].Parts[0].Text = "edited"
	_, err = adaptor.ConvertGeminiRequest(c, info, request)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "opaque-secret")
}

func TestGeminiChatEncryptedReasoningStreamRequiresCompletion(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	const encrypted = `{"choices":[{"index":0,"delta":{"reasoning_details":[{"type":"reasoning.encrypted","data":"opaque-secret","format":"google-gemini-v1","index":0}]}}]}`
	c, _, _, info := newResponsesChatTestContext(t, "", true)
	info.RelayFormat = types.RelayFormatGemini
	require.NoError(t, handleGeminiFormat(c, encrypted, info))
	state, ok := info.ChatToGeminiStreamState.(*relayconvert.ResponseStreamState)
	require.True(t, ok)
	_, err := service.FinalizeStreamResponse(c, info, state)
	require.ErrorContains(t, err, "without a finish reason")
	assert.NotContains(t, err.Error(), "opaque-secret")

	c, _, _, info = newResponsesChatTestContext(t, "", true)
	info.RelayFormat = types.RelayFormatGemini
	require.NoError(t, handleGeminiFormat(c, `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, info))
	err = handleGeminiFormat(c, encrypted, info)
	require.ErrorContains(t, err, "after completion")

	// The final-frame path must record the conversion failure as well, even
	// when the transport supplied [DONE] but no choice finish_reason.
	c, recorder, resp, info := newResponsesChatTestContext(t, "data: "+encrypted+"\n\ndata: [DONE]\n\n", true)
	info.RelayFormat = types.RelayFormatGemini
	_, apiErr := OaiStreamHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, info.StreamStatus)
	assert.True(t, info.StreamStatus.HasErrors())
	assert.NotContains(t, recorder.Body.String(), "thoughtSignature")
}

func TestGeminiChatInvalidEncryptedReasoningDoesNotChangeNativeOpenAI(t *testing.T) {
	for _, details := range []string{`{}`, `[null]`, `[{"type":"reasoning.encrypted","data":null}]`, `[{"type":"reasoning.encrypted","data":"other-provider-secret","format":"openai-responses-v1"}]`} {
		body := `{"choices":[{"index":0,"message":{"role":"assistant","content":"hello","reasoning_details":` + details + `},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":5,"total_tokens":12}}`
		for _, format := range []types.RelayFormat{types.RelayFormatOpenAI, types.RelayFormatGemini} {
			c, recorder, resp, info := newResponsesChatTestContext(t, body, false)
			info.RelayFormat = format
			_, apiErr := OpenaiHandler(c, info, resp)
			if format == types.RelayFormatOpenAI {
				require.Nil(t, apiErr)
				assert.Equal(t, body, recorder.Body.String())
			} else {
				require.NotNil(t, apiErr, "invalid encrypted state must not silently disappear")
			}
		}
	}
}

func TestGeminiChatToolSignatureStreamIdentity(t *testing.T) {
	// Providers may reuse an index for a new ID. Repeated signatures are whole
	// opaque values, not deltas, and must neither concatenate nor leak to new calls.
	c, recorder, _, info := newResponsesChatTestContext(t, "", true)
	info.RelayFormat = types.RelayFormatGemini
	chunks := []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"lookup","arguments":"{}"},"extra_content":{"google":{"thought_signature":"c2lnLWE="}}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"a","extra_content":{"google":{"thought_signature":"c2lnLWE\u003d"}}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"b","function":{"name":"lookup","arguments":"{}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	}
	for _, chunk := range chunks {
		require.NoError(t, handleGeminiFormat(c, chunk, info))
	}
	body := strings.TrimSpace(strings.TrimPrefix(recorder.Body.String(), "data: "))
	assert.Equal(t, "c2lnLWE=", gjson.Get(body, "candidates.0.content.parts.0.thoughtSignature").String())
	assert.False(t, gjson.Get(body, "candidates.0.content.parts.1.thoughtSignature").Exists())
	assert.Equal(t, "b", gjson.Get(body, "candidates.0.content.parts.1.functionCall.id").String())

	c, _, _, info = newResponsesChatTestContext(t, "", true)
	info.RelayFormat = types.RelayFormatGemini
	require.NoError(t, handleGeminiFormat(c, chunks[0], info))
	err := handleGeminiFormat(c, strings.ReplaceAll(chunks[1], `c2lnLWE\u003d`, "c2lnLWI="), info)
	require.ErrorContains(t, err, "changed thought signature")
	assert.NotContains(t, err.Error(), "c2lnLWE=")
	assert.NotContains(t, err.Error(), "c2lnLWI=")
}
