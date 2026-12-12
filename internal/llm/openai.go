package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type OpenAIClient struct {
	baseURL           string
	apiKey            string
	httpClient        *http.Client
	disableJSONSchema bool
}

type openAIMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type openAIResponseFormat struct {
	Type       string            `json:"type"`
	JSONSchema *openAIJSONSchema `json:"json_schema,omitempty"`
}

type openAIJSONSchema struct {
	Name   string         `json:"name"`
	Strict bool           `json:"strict"`
	Schema map[string]any `json:"schema"`
}

type openAIChatRequest struct {
	Model          string                `json:"model"`
	Messages       []openAIMessage       `json:"messages"`
	Temperature    float32               `json:"temperature"`
	ResponseFormat *openAIResponseFormat `json:"response_format,omitempty"`
}

type openAIChatResponse struct {
	Choices []struct {
		Message openAIMessage `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

type openAIErrorResponse struct {
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
}

var _ Client = (*OpenAIClient)(nil)

func NewOpenAIClient(baseURL, apiKey string, httpClient *http.Client) *OpenAIClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &OpenAIClient{
		baseURL:    strings.TrimRight(baseURL, "/"),
		apiKey:     apiKey,
		httpClient: httpClient,
	}
}

// SetUseJSONSchema 控制是否发送 response_format.type="json_schema"。
// 设为 false 时回退为 {"type":"json_object"}，便于兼容仅支持 json_object 的上游（如部分 DeepSeek 接口）。
func (o *OpenAIClient) SetUseJSONSchema(enable bool) {
	o.disableJSONSchema = !enable
}

func (o *OpenAIClient) ChatJSON(ctx context.Context, req ChatRequest) (rawJSON string, usage Usage, err error) {
	if o.baseURL == "" || req.Model == "" {
		return "", Usage{}, errors.New("baseUrl or model is empty")
	}
	payload := openAIChatRequest{
		Model:          req.Model,
		Messages:       buildMessage(req),
		Temperature:    req.Temperature,
		ResponseFormat: buildResponseFormat(req, !o.disableJSONSchema),
	}
	j, err := json.Marshal(payload)
	if err != nil {
		return "", Usage{}, fmt.Errorf("marshal is error：%w", err)
	}
	PostReq, err := http.NewRequestWithContext(ctx, http.MethodPost, func(url string) string {
		if strings.HasSuffix(url, "/v1") {
			return url + "/chat/completions"
		}
		return url + "/v1/chat/completions"
	}(o.baseURL), bytes.NewReader(j))
	if err != nil {
		return "", Usage{}, err
	}
	PostReq.Header.Set("Content-Type", "application/json")
	if o.apiKey != "" {
		PostReq.Header.Set("Authorization", "Bearer "+o.apiKey)
	}
	PostRes, err := o.httpClient.Do(PostReq)
	if err != nil {
		return "", Usage{}, err
	}
	defer PostRes.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(PostRes.Body, 4<<20))
	if err != nil {
		return "", Usage{}, err
	}
	if PostRes.StatusCode < 200 || PostRes.StatusCode >= 300 {
		return "", Usage{}, parseAPIError(PostRes.StatusCode, respBody)
	}
	var uj openAIChatResponse
	err = json.Unmarshal(respBody, &uj)
	if err != nil {
		return "", Usage{}, err
	}
	if len(uj.Choices) == 0 || strings.TrimSpace(uj.Choices[0].Message.Content) == "" {
		return "", Usage{}, errors.New("llm api returned empty content")
	}
	return uj.Choices[0].Message.Content, Usage(uj.Usage), nil
}

func buildMessage(req ChatRequest) []openAIMessage {
	message := make([]openAIMessage, 0, 2)
	if strings.TrimSpace(req.SystemPrompt) != "" {
		message = append(message, openAIMessage{
			Role:    "system",
			Content: req.SystemPrompt,
		})
	}
	message = append(message, openAIMessage{
		Role:    "user",
		Content: req.UserPrompt,
	})
	return message
}

func buildResponseFormat(req ChatRequest, useJSONSchema bool) *openAIResponseFormat {
	if useJSONSchema && len(req.JSONSchema) > 0 {
		name := strings.TrimSpace(req.JSONSchemaName)
		if name == "" {
			name = "response"
		}
		return &openAIResponseFormat{
			Type: "json_schema",
			JSONSchema: &openAIJSONSchema{
				Name:   name,
				Strict: true,
				Schema: req.JSONSchema,
			},
		}
	}
	return &openAIResponseFormat{
		Type: "json_object",
	}
}

func parseAPIError(statusCode int, body []byte) error {
	var errResp openAIErrorResponse
	msg := ""
	if err := json.Unmarshal(body, &errResp); err == nil {
		msg = strings.TrimSpace(errResp.Error.Message)
	}
	if msg == "" {
		msg = strings.TrimSpace(string(body))
	}
	if runes := []rune(msg); len(runes) > 512 {
		msg = string(runes[:512]) + "..."
	}
	if msg == "" {
		msg = http.StatusText(statusCode)
	}
	return &APIError{
		StatusCode: statusCode,
		Message:    msg,
	}
}
