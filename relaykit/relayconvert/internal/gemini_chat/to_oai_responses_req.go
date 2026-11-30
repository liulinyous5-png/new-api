package geminichat

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/convmeta"
	oaichat "github.com/QuantumNous/new-api/relaykit/relayconvert/internal/oai_chat"
	sharedgemini "github.com/QuantumNous/new-api/relaykit/relayconvert/internal/shared/gemini"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
)

func GeminiGenerateContentRequestToOpenAIResponses(ctx context.Context, request *dto.GeminiChatRequest, info convmeta.Meta) (*dto.OpenAIResponsesRequest, error) {
	if request == nil {
		return nil, fmt.Errorf("request is nil")
	}
	copy := *request
	copy.Contents = sharedgemini.CoalesceReplayContents(request.Contents)
	replayTurns := make(map[int][]json.RawMessage)
	for index, content := range copy.Contents {
		for _, part := range content.Parts {
			replay, err := sharedgemini.DecodeResponsesReplay(part.ThoughtSignature, convmeta.UpstreamModelName(info), content.Parts)
			if err != nil {
				return nil, reasoning.AsClientError(err)
			}
			if replay == nil {
				continue
			}
			if content.Role != "model" {
				return nil, reasoning.AsClientError(fmt.Errorf("Responses replay signature is only valid on a model turn"))
			}
			if replayTurns[index] != nil {
				return nil, reasoning.AsClientError(fmt.Errorf("multiple Responses replay signatures on one model turn"))
			}
			replayTurns[index] = replay.Output
		}
	}
	chat, err := geminiRequestToChat(ctx, &copy, info, replayTurns)
	if err != nil {
		return nil, err
	}
	responses, err := oaichat.ChatCompletionsRequestToResponsesRequest(ctx, chat)
	if err != nil {
		return nil, err
	}
	responses.Include = json.RawMessage(`["reasoning.encrypted_content"]`)
	return responses, nil
}
