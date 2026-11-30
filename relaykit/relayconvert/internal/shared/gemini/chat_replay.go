package gemini

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/tidwall/gjson"
)

// Recognize previously issued envelopes only. New responses never create them.
const chatReplayMarker = "new-api:chat:v1"

type ChatReplay struct {
	Version int               `json:"version"`
	Model   string            `json:"model"`
	Details []json.RawMessage `json:"reasoning_details"`
	Parts   []dto.GeminiPart  `json:"parts"`
}

func IsChatReplaySignature(raw json.RawMessage) bool {
	var signature string
	return kitutil.Unmarshal(raw, &signature) == nil && strings.HasPrefix(signature, base64.StdEncoding.EncodeToString([]byte(chatReplayMarker)))
}

// ChatReasoningDetails copies only this vendor extension, never the full raw
// response or shared OpenAI DTO. Unknown item fields and numeric precision stay intact.
func ChatReasoningDetails(value gjson.Result) ([]json.RawMessage, error) {
	if !value.Exists() || value.Type == gjson.Null {
		return nil, nil
	}
	if !value.IsArray() {
		return nil, fmt.Errorf("invalid Chat reasoning_details array")
	}
	var details []json.RawMessage
	for _, item := range value.Array() {
		if !item.IsObject() || item.Get("type").Type != gjson.String {
			return nil, fmt.Errorf("invalid Chat reasoning_details item")
		}
		if item.Get("type").String() == "reasoning.encrypted" && (item.Get("data").Type != gjson.String || item.Get("data").String() == "") {
			return nil, fmt.Errorf("invalid encrypted Chat reasoning item")
		}
		details = append(details, json.RawMessage(item.Raw))
	}
	return details, nil
}

func HasEncryptedChatReasoning(details []json.RawMessage) bool {
	for _, item := range details {
		if gjson.GetBytes(item, "type").String() == "reasoning.encrypted" && gjson.GetBytes(item, "data").String() != "" {
			return true
		}
	}
	return false
}

// ChatThoughtSignatures extracts Google's opaque signature values without
// decoding, re-encoding, or wrapping them. Other providers' encrypted reasoning
// is not a Google thought signature and must not be silently misrepresented.
func ChatThoughtSignatures(value gjson.Result) ([]json.RawMessage, error) {
	details, err := ChatReasoningDetails(value)
	if err != nil {
		return nil, err
	}
	var signatures []json.RawMessage
	for _, detail := range details {
		item := gjson.ParseBytes(detail)
		if item.Get("type").String() != "reasoning.encrypted" {
			continue
		}
		if item.Get("format").String() != "google-gemini-v1" {
			return nil, fmt.Errorf("encrypted reasoning is not a Google Gemini thought signature")
		}
		signatures = append(signatures, json.RawMessage(item.Get("data").Raw))
	}
	return signatures, nil
}

func DecodeChatReplay(raw json.RawMessage, model string, parts []dto.GeminiPart) (*ChatReplay, error) {
	if !IsChatReplaySignature(raw) {
		return nil, nil
	}
	var signature string
	if kitutil.Unmarshal(raw, &signature) != nil {
		return nil, fmt.Errorf("invalid Chat reasoning replay signature")
	}
	data, err := decodeReplayBase64(signature)
	if err != nil {
		return nil, fmt.Errorf("invalid Chat reasoning replay encoding")
	}
	var replay ChatReplay
	if kitutil.Unmarshal(data[len(chatReplayMarker):], &replay) != nil || replay.Version != 1 {
		return nil, fmt.Errorf("invalid or unsupported Chat reasoning replay signature")
	}
	if replay.Model != "" && model != "" && replay.Model != model {
		return nil, fmt.Errorf("Chat reasoning replay belongs to a different upstream model")
	}
	if _, err := ChatReasoningDetails(gjson.GetBytes(data[len(chatReplayMarker):], "reasoning_details")); err != nil {
		return nil, err
	}
	if !HasEncryptedChatReasoning(replay.Details) {
		return nil, fmt.Errorf("Chat reasoning replay has no encrypted reasoning")
	}
	expected, err := kitutil.Marshal(normalizeReplayParts(replay.Parts))
	if err != nil {
		return nil, err
	}
	actual, err := kitutil.Marshal(normalizeReplayParts(parts))
	if err != nil {
		return nil, err
	}
	var expectedValue, actualValue any
	if kitutil.Unmarshal(expected, &expectedValue) != nil || kitutil.Unmarshal(actual, &actualValue) != nil || !reflect.DeepEqual(expectedValue, actualValue) {
		return nil, fmt.Errorf("Chat reasoning replay history was modified; remove its thoughtSignature before editing the model turn")
	}
	return &replay, nil
}

// Google SDKs serialize bytes as URL-safe base64, while REST uses standard
// base64. Both carry identical bytes, including any native tool signatures.
func decodeReplayBase64(signature string) ([]byte, error) {
	return base64.RawStdEncoding.DecodeString(strings.TrimRight(strings.NewReplacer("-", "+", "_", "/").Replace(signature), "="))
}

// CoalesceReplayContents accepts SDK histories made from individual SSE chunks
// without changing ordinary adjacent model turns that have no replay carrier.
func CoalesceReplayContents(contents []dto.GeminiChatContent) []dto.GeminiChatContent {
	var result []dto.GeminiChatContent
	for start := 0; start < len(contents); {
		end := start + 1
		if contents[start].Role == "model" {
			for end < len(contents) && contents[end].Role == "model" {
				end++
			}
		}
		hasReplay := false
		for _, content := range contents[start:end] {
			for _, part := range content.Parts {
				hasReplay = hasReplay || (len(part.ThoughtSignature) > 0 && part.FunctionCall == nil) || IsChatReplaySignature(part.ThoughtSignature) || IsResponsesReplaySignature(part.ThoughtSignature)
			}
		}
		if hasReplay {
			content := dto.GeminiChatContent{Role: contents[start].Role}
			for _, chunk := range contents[start:end] {
				content.Parts = append(content.Parts, chunk.Parts...)
			}
			result = append(result, content)
		} else {
			result = append(result, contents[start:end]...)
		}
		start = end
	}
	return result
}
