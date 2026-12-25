package rdnsrules

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	anthropicBase    = "https://api.anthropic.com"
	anthropicVersion = "2026-10-21"
)

// ErrInvalidAnthropicKey is the fixed error of a rejected Anthropic key (HTTP 401); it names nothing else.
var ErrInvalidAnthropicKey = errors.New("Anthropic rejected the API key (HTTP 401)")

// anthropicPrices are USD per million tokens (input, output): the API returns no cost.
var anthropicPrices = map[string][2]float64{
	"claude-sonnet-5-6": {2, 10},
	"claude-opus-5-6":   {4, 20},
	"claude-haiku-5-5":  {0.10, 0.50},
}

// anthropic is the Messages API, asked directly.
type anthropic struct {
	base    string
	key     string
	http    *http.Client
	backoff time.Duration // first wait between tries (doubles each time)
	log     func(string)  // may be nil

	unpriced sync.Once
}

// classifyAnthropic is classify for the Messages API. Its reasons are fixed texts: the body is
// only matched, never quoted.
func classifyAnthropic(status int, hdr http.Header, body []byte) (apiKind, time.Duration, string) {
	var eb struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
			Details struct {
				ErrorCode string `json:"error_code"`
			} `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &eb)
	code := "HTTP " + strconv.Itoa(status)
	switch {
	case status == http.StatusUnauthorized:
		return apiAuth, 0, code + ": invalid key"
	case status == http.StatusPaymentRequired || eb.Error.Type == "billing_error",
		status == http.StatusBadRequest && strings.Contains(eb.Error.Message, "credit balance is too low"):
		return apiStopCredit, 0, code + ": out of credit"
	case status == http.StatusTooManyRequests && eb.Error.Details.ErrorCode == "enforced_spend_limit_reached":
		return apiStopCredit, 0, code + ": spend limit"
	case status == http.StatusForbidden:
		return apiStopModel, 0, code + ": not permitted"
	case status == http.StatusNotFound:
		return apiStopModel, 0, code + ": model not found"
	case status == http.StatusTooManyRequests || status == http.StatusRequestTimeout || status >= 500:
		return apiTemporary, retryAfterOf(hdr), code
	}
	return apiOther, 0, code
}

// chat asks one question with reasoning effort low. These models reject the sampling settings,
// a thinking field and a prefill, so none is sent. The finish reason is given in OpenRouter's
// words (stop, length); a refusal is a blocked question and its content is never used.
func (c *anthropic) chat(ctx context.Context, model, prompt string) (chatResult, *apiError) {
	payload, _ := json.Marshal(map[string]any{
		"model":         model,
		"max_tokens":    maxOutputTokens,
		"messages":      []map[string]string{{"role": "user", "content": prompt}},
		"output_config": map[string]string{"effort": "low"},
	})
	data, aerr := apiCall{client: c.http, method: http.MethodPost, url: c.base + "/v1/messages", payload: payload, backoff: c.backoff,
		header: func(h http.Header) {
			h.Set("x-api-key", c.key)
			h.Set("anthropic-version", anthropicVersion)
		}, classify: classifyAnthropic}.send(ctx)
	if aerr != nil {
		return chatResult{}, aerr
	}
	var r struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
		Usage      struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(data, &r) != nil || r.StopReason == "" {
		return chatResult{}, &apiError{Kind: apiOther, Reason: "unreadable response"}
	}
	res := chatResult{FinishReason: r.StopReason, TokensIn: r.Usage.InputTokens, TokensOut: r.Usage.OutputTokens,
		Cost: c.cost(model, r.Usage.InputTokens, r.Usage.OutputTokens)}
	switch r.StopReason {
	case "end_turn":
		res.FinishReason = "stop"
	case "max_tokens":
		res.FinishReason = "length"
	case "refusal":
		return res, &apiError{Kind: apiBlocked, Status: http.StatusOK, Reason: "refusal", Answered: true}
	}
	for _, b := range r.Content {
		if b.Type == "text" {
			res.Content += b.Text
		}
	}
	if strings.TrimSpace(res.Content) == "" {
		return res, &apiError{Kind: apiOther, Reason: "empty answer (finish " + res.FinishReason + ")", Answered: true}
	}
	return res, nil
}

func (c *anthropic) cost(model string, in, out int) float64 {
	p, ok := anthropicPrices[model]
	if !ok {
		c.unpriced.Do(func() {
			if c.log != nil {
				c.log("propose-codes: an Anthropic model has no price in the table; its requests count as $0")
			}
		})
		return 0
	}
	return (float64(in)*p[0] + float64(out)*p[1]) / 1e6
}

// keyRemaining: Anthropic has no such endpoint, so a run relies on its request cap.
func (c *anthropic) keyRemaining(context.Context) (*float64, *apiError) { return nil, nil }
