package relayconvert

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/convmeta"
	oaichat "github.com/QuantumNous/new-api/relaykit/relayconvert/internal/oai_chat"
	oairesponses "github.com/QuantumNous/new-api/relaykit/relayconvert/internal/oai_responses"
	sharedgemini "github.com/QuantumNous/new-api/relaykit/relayconvert/internal/shared/gemini"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/tidwall/gjson"
)

// PreserveGeminiChatReasoning carries Chat vendor reasoning through Gemini
// without adding parsing or payload storage to native OpenAI responses.
func PreserveGeminiChatReasoning(response *dto.GeminiChatResponse, data []byte, info convmeta.Meta) error {
	choices := gjson.GetBytes(data, "choices").Array()
	if response == nil || len(choices) != len(response.Candidates) {
		return fmt.Errorf("Gemini candidates do not match the decoded Chat choices")
	}
	for i, choice := range choices {
		signatures, err := sharedgemini.ChatThoughtSignatures(choice.Get("message.reasoning_details"))
		if err != nil {
			return err
		}
		parts := &response.Candidates[i].Content.Parts
		for _, signature := range signatures {
			*parts = append(*parts, dto.GeminiPart{Thought: true, ThoughtSignature: signature})
		}
	}
	return nil
}

// PreserveGeminiResponsesOutput opts into lossless output history for Gemini
// conversion after the host has decoded the response. Native OpenAI paths
// must not call it: they do not need a second copy of each output item.
func PreserveGeminiResponsesOutput(response *dto.OpenAIResponsesResponse, data []byte) error {
	if response == nil {
		return nil
	}
	var wire struct {
		Output []json.RawMessage `json:"output"`
	}
	if err := kitutil.Unmarshal(data, &wire); err != nil {
		return err
	}
	if len(wire.Output) != len(response.Output) {
		return fmt.Errorf("Gemini replay output does not match the decoded Responses output")
	}
	for i := range response.Output {
		if err := preserveGeminiResponsesOutputItem(&response.Output[i], wire.Output[i]); err != nil {
			return err
		}
	}
	return nil
}

// PreserveGeminiResponsesStreamOutput captures completed items and terminal
// output for the Gemini bridge. Text/argument deltas retain no extra payload.
func PreserveGeminiResponsesStreamOutput(event *dto.ResponsesStreamResponse, data []byte) error {
	if event == nil {
		return nil
	}
	switch event.Type {
	case "response.output_item.done":
		if event.Item != nil {
			// ObjectMember already owns a decoded copy of the member.
			return preserveGeminiResponsesOutputItem(event.Item, kitutil.ObjectMember(data, "item"))
		}
	case "response.completed", "response.done", "response.incomplete":
		return PreserveGeminiResponsesOutput(event.Response, kitutil.ObjectMember(data, "response"))
	}
	return nil
}

func preserveGeminiResponsesOutputItem(item *dto.ResponsesOutput, raw json.RawMessage) error {
	var reasoning struct {
		EncryptedContent *string `json:"encrypted_content"`
	}
	if item.Type == "reasoning" {
		if err := kitutil.Unmarshal(raw, &reasoning); err != nil {
			return err
		}
	}
	item.EncryptedContent = reasoning.EncryptedContent
	item.Raw = raw
	return nil
}

func convertResponsesResponseToGemini(_ context.Context, info convmeta.Meta, response any) (any, *dto.Usage, error) {
	upstream, err := asOAIResponsesResponse(response)
	if err != nil {
		return nil, nil, err
	}
	if err := sharedgemini.ValidateResponsesThoughtSignatures(upstream.Output); err != nil {
		return nil, nil, err
	}
	chat, usage, err := oairesponses.ResponsesResponseToChatCompletionsResponse(upstream, upstream.ID)
	if err != nil {
		return nil, nil, err
	}
	converted := oaichat.ResponseOpenAI2Gemini(chat, info)
	return converted, usage, nil
}

// Keep ordinary Responses streaming conversion; never encode protocol-specific
// encrypted state into a Google thoughtSignature.
type responsesToGeminiStreamState struct {
	chat     *oairesponses.ResponsesToChatStreamState
	gemini   *oaichat.ChatToGeminiStreamState
	terminal bool
}

func newResponsesToGeminiStreamState(options ResponseStreamOptions) any {
	return &responsesToGeminiStreamState{
		chat:   newOAIResponsesToOAIChatStreamState(options).(*oairesponses.ResponsesToChatStreamState),
		gemini: oaichat.NewChatToGeminiStreamState(),
	}
}

func (s *responsesToGeminiStreamState) StreamUsage() *dto.Usage { return s.chat.Usage }
func (s *responsesToGeminiStreamState) SetStreamUsage(usage *dto.Usage) {
	s.chat.SetStreamUsage(usage)
	s.gemini.SetStreamUsage(usage)
}
func (s *responsesToGeminiStreamState) UsageText() string { return s.chat.UsageText() }

func convertResponsesStreamToGemini(_ context.Context, info convmeta.Meta, response any, state any) ([]any, *dto.Usage, error) {
	s, ok := state.(*responsesToGeminiStreamState)
	if !ok || s == nil {
		return nil, nil, fmt.Errorf("Responses to Gemini stream state is required")
	}
	if s.terminal {
		return nil, s.chat.Usage, nil
	}
	event, err := asOAIResponsesStreamResponse(response)
	if err != nil {
		return nil, nil, err
	}
	if event.Item != nil {
		if err := sharedgemini.ValidateResponsesThoughtSignatures([]dto.ResponsesOutput{*event.Item}); err != nil {
			return nil, nil, err
		}
	}
	terminal := event.Type == "response.completed" || event.Type == "response.done" || event.Type == "response.incomplete"
	if event.Response != nil {
		if err := sharedgemini.ValidateResponsesThoughtSignatures(event.Response.Output); err != nil {
			return nil, nil, err
		}
	}
	chunks, err := oairesponses.ResponsesStreamEventToChatChunks(event, s.chat)
	if err != nil {
		return nil, nil, err
	}
	var results []*dto.GeminiChatResponse
	for i := range chunks {
		converted, err := s.gemini.ConvertChunk(&chunks[i], info)
		if err != nil {
			return nil, nil, err
		}
		results = append(results, converted...)
	}
	if terminal {
		s.terminal = true
	}
	return streamValuesFromAny(results), s.chat.Usage, nil
}

func finalizeResponsesStreamToGemini(_ context.Context, info convmeta.Meta, state any) ([]any, *dto.Usage, error) {
	s, ok := state.(*responsesToGeminiStreamState)
	if !ok || s == nil {
		return nil, nil, fmt.Errorf("Responses to Gemini stream state is required")
	}
	var results []*dto.GeminiChatResponse
	for _, chunk := range oairesponses.FinalizeResponsesToChatStream(s.chat) {
		converted, err := s.gemini.ConvertChunk(&chunk, info)
		if err != nil {
			return nil, nil, err
		}
		results = append(results, converted...)
	}
	tail, err := s.gemini.Finalize(info)
	if err != nil {
		return nil, nil, err
	}
	results = append(results, tail...)
	return streamValuesFromAny(results), s.chat.Usage, nil
}
