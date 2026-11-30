package gemini

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
)

// The marker has a multiple-of-three byte length, so its base64 encoding is
// also a prefix of the encoded envelope. Native Google signatures stay opaque.
const responsesReplayMarker = "new-api:responses:"

type ResponsesReplay struct {
	Version int               `json:"version"`
	Model   string            `json:"model"`
	Output  []json.RawMessage `json:"output"`
	Parts   []dto.GeminiPart  `json:"parts"`
}

func IsResponsesReplaySignature(raw json.RawMessage) bool {
	var signature string
	return kitutil.Unmarshal(raw, &signature) == nil && strings.HasPrefix(signature, base64.StdEncoding.EncodeToString([]byte(responsesReplayMarker)))
}

// Responses encrypted_content is protocol-specific state, not a Google signature.
// Refuse the incompatible Gemini conversion instead of issuing a custom signature
// or silently dropping encrypted history. Native Responses relay is unaffected.
func ValidateResponsesThoughtSignatures(output []dto.ResponsesOutput) error {
	for _, item := range output {
		if item.Type == "reasoning" && item.EncryptedContent != nil && *item.EncryptedContent != "" {
			return fmt.Errorf("Responses encrypted_content cannot be represented as a native Gemini thought signature; use the Responses API")
		}
	}
	return nil
}

// DecodeResponsesReplay accepts only our versioned carrier. It is history
// supplied by the client, never an authorization token or a source of settings.
func DecodeResponsesReplay(raw json.RawMessage, model string, parts []dto.GeminiPart) (*ResponsesReplay, error) {
	if !IsResponsesReplaySignature(raw) {
		return nil, nil
	}
	var signature string
	if err := kitutil.Unmarshal(raw, &signature); err != nil {
		return nil, fmt.Errorf("invalid Responses replay signature")
	}
	data, err := decodeReplayBase64(signature)
	if err != nil {
		return nil, fmt.Errorf("invalid Responses replay signature encoding")
	}
	var replay ResponsesReplay
	if err := kitutil.Unmarshal(data[len(responsesReplayMarker):], &replay); err != nil || replay.Version != 1 || len(replay.Output) == 0 {
		return nil, fmt.Errorf("invalid or unsupported Responses replay signature")
	}
	if replay.Model != "" && model != "" && replay.Model != model {
		return nil, fmt.Errorf("Responses replay signature belongs to a different upstream model")
	}
	// Compare through JSON as SDKs may decode args into a different concrete Go
	// type. Adjacent text chunks and signature-only parts are normalized below.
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
		return nil, fmt.Errorf("Responses replay history was modified; remove its thoughtSignature before editing the model turn")
	}
	hasEncryptedReasoning := false
	for _, rawItem := range replay.Output {
		var item struct {
			dto.ResponsesOutput
			EncryptedContent *string `json:"encrypted_content"`
		}
		if err := kitutil.Unmarshal(rawItem, &item); err != nil {
			return nil, fmt.Errorf("invalid Responses replay output item")
		}
		switch item.Type {
		case "reasoning":
			hasEncryptedReasoning = hasEncryptedReasoning || (item.EncryptedContent != nil && *item.EncryptedContent != "")
		case "message":
			if item.Role != "assistant" {
				return nil, fmt.Errorf("Responses replay may contain only assistant messages")
			}
		case "function_call", "custom_tool_call", "web_search_call", "file_search_call", "code_interpreter_call", "computer_call", "image_generation_call", "mcp_call", "mcp_list_tools", "mcp_approval_request":
		default:
			return nil, fmt.Errorf("unsupported Responses replay output item type")
		}
	}
	if !hasEncryptedReasoning {
		return nil, fmt.Errorf("Responses replay has no encrypted reasoning")
	}
	return &replay, nil
}

func normalizeReplayParts(parts []dto.GeminiPart) []dto.GeminiPart {
	normalized := make([]dto.GeminiPart, 0, len(parts))
	var text strings.Builder
	for _, part := range parts {
		if IsResponsesReplaySignature(part.ThoughtSignature) || IsChatReplaySignature(part.ThoughtSignature) {
			part.ThoughtSignature = nil
			// Our final streaming carrier has no visible payload.
			payload := part
			payload.Thought = false
			if reflect.DeepEqual(payload, dto.GeminiPart{}) {
				continue
			}
		}
		if len(part.ThoughtSignature) > 0 {
			var signature string
			if kitutil.Unmarshal(part.ThoughtSignature, &signature) == nil {
				if data, err := decodeReplayBase64(signature); err == nil {
					part.ThoughtSignature, _ = kitutil.Marshal(base64.StdEncoding.EncodeToString(data))
				}
			}
		}
		if part.Text != "" && reflect.DeepEqual(part, dto.GeminiPart{Text: part.Text}) {
			text.WriteString(part.Text)
			continue
		}
		if text.Len() > 0 {
			normalized = append(normalized, dto.GeminiPart{Text: text.String()})
			text.Reset()
		}
		normalized = append(normalized, part)
	}
	if text.Len() > 0 {
		normalized = append(normalized, dto.GeminiPart{Text: text.String()})
	}
	return normalized
}
