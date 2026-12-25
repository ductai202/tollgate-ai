package provider

import (
	"encoding/json/v2"
	"net/http"
	"slices"

	"github.com/ductai202/tollgate-ai/gateway/internal/api"
	"github.com/ductai202/tollgate-ai/gateway/internal/sse"
)

type openAI struct{}

func (openAI) Encode(request *api.ChatRequest, model string, defaultMaxOutput int64) (*Call, *api.Error) {
	body, err := json.Marshal(request.Upstream(model, defaultMaxOutput))
	if err != nil {
		return nil, api.Invalid("", "The request cannot be encoded.")
	}
	return &Call{Path: "/v1/chat/completions", Header: http.Header{}, Body: body}, nil
}

func (openAI) Authorize(header http.Header, credential string) {
	header.Set("Authorization", "Bearer "+credential)
}

func (openAI) Decode(raw []byte) (*api.Completion, error) {
	var completion api.Completion
	if err := json.Unmarshal(raw, &completion); err != nil {
		return nil, err
	}
	if len(completion.Choices) != 1 || completion.Choices[0].FinishReason == nil {
		return nil, errUnfinished
	}
	return &completion, nil
}

// spendingCodes are documented at developers.openai.com/api/docs/guides/error-codes.
var spendingCodes = []string{
	"insufficient_quota", "credit_balance_exhausted", "organization_spend_limit_exceeded",
	"project_spend_limit_exceeded", "api_key_spend_limit_exceeded", "organization_usage_limit_exceeded",
}

func (openAI) OutOfFunds(status int, body []byte) bool {
	var failure struct {
		Error struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
	}
	if status != http.StatusTooManyRequests || json.Unmarshal(body, &failure) != nil {
		return false
	}
	return failure.Error.Type == "insufficient_quota" || slices.Contains(spendingCodes, failure.Error.Code)
}

func (openAI) NewStream() Stream { return &openAIStream{} }

type openAIStream struct{ finished bool }

func (s *openAIStream) Translate(event sse.Event) ([]api.Chunk, bool, error) {
	if string(event.Data) == "[DONE]" {
		if !s.finished {
			return nil, false, errUnfinished
		}
		return nil, true, nil
	}
	var chunk api.Chunk
	if err := json.Unmarshal(event.Data, &chunk); err != nil {
		return nil, false, err
	}
	if chunk.Error != nil && chunk.Error.Kind() != 'n' {
		return nil, false, errReported
	}
	for _, choice := range chunk.Choices {
		s.finished = s.finished || choice.FinishReason != nil
	}
	return []api.Chunk{chunk}, false, nil
}
