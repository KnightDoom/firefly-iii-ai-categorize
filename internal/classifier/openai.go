package classifier

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	openai "github.com/sashabaranov/go-openai"
)

type OpenAIClassifier struct {
	client        *openai.Client
	model         string
	customContext string
	temperature   float32
}

func NewOpenAI(apiKey, model, baseURL, customContext string, temperature *float32, reasoningEffort string) *OpenAIClassifier {
	cfg := openai.DefaultConfig(apiKey)
	if baseURL != "" {
		cfg.BaseURL = baseURL
	}
	c := &OpenAIClassifier{
		model:         model,
		customContext: customContext,
	}
	options := chatOptionsClient{
		HTTPDoer:        cfg.HTTPClient,
		zeroTemperature: temperature != nil && *temperature == 0,
		reasoningEffort: reasoningEffort,
	}
	if temperature != nil {
		c.temperature = *temperature
	}
	if options.zeroTemperature || options.reasoningEffort != "" {
		cfg.HTTPClient = options
	}
	c.client = openai.NewClientWithConfig(cfg)
	return c
}

// The SDK omits a zero temperature and does not expose reasoning_effort.
type chatOptionsClient struct {
	openai.HTTPDoer
	zeroTemperature bool
	reasoningEffort string
}

func (c chatOptionsClient) Do(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	var payload map[string]any
	decoder := json.NewDecoder(req.Body)
	decoder.UseNumber()
	if err := decoder.Decode(&payload); err != nil {
		return nil, err
	}
	if c.zeroTemperature {
		payload["temperature"] = 0
	}
	if c.reasoningEffort != "" {
		payload["reasoning_effort"] = c.reasoningEffort
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(req.Context(), req.Method, req.URL.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header = req.Header
	return c.HTTPDoer.Do(request)
}

func (c *OpenAIClassifier) Classify(ctx context.Context, req Request) (Result, error) {
	prompt := buildUserPrompt(req)

	sysPrompt := BuildSystemPrompt(c.customContext, req.DestinationMatching)
	if req.SystemPromptOverride != "" {
		sysPrompt = req.SystemPromptOverride
	}

	resp, err := c.client.CreateChatCompletion(ctx, openai.ChatCompletionRequest{
		Model: c.model,
		Messages: []openai.ChatCompletionMessage{
			{Role: openai.ChatMessageRoleSystem, Content: sysPrompt},
			{Role: openai.ChatMessageRoleUser, Content: prompt},
		},
		ResponseFormat: &openai.ChatCompletionResponseFormat{
			Type: openai.ChatCompletionResponseFormatTypeJSONObject,
		},
		Temperature: c.temperature,
	})
	if err != nil {
		return Result{}, fmt.Errorf("openai: %w", err)
	}
	if len(resp.Choices) == 0 {
		return Result{}, fmt.Errorf("openai: no completion returned")
	}

	raw := resp.Choices[0].Message.Content
	return parseResponse(raw, prompt, req.Categories, req.ExpenseAccounts, req.DestinationMatching), nil
}
