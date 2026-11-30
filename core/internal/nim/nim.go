package nim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/Mavericksystem/warden/core/internal/ai"
	"github.com/Mavericksystem/warden/core/internal/intents"
)

const (
	DefaultBaseURL   = "https://integrate.api.nvidia.com/v1"
	DefaultModel     = "nvidia/nemotron-3.5-bolt-e4b" // D14 decision of 2026-11-02
	DefaultMaxTokens = 1500
	maxResponseBytes = 1 << 20
)

var (
	ErrNoAPIKey            = errors.New("NVIDIA_API_KEY is not set")
	ErrInsufficientContext = errors.New("nim: item and quantity are required for the AI check")
	ErrTruncated           = errors.New("nim: response cut off by max_tokens")
	ErrEmptyResponse       = errors.New("nim: no choices in response")
)

type Config struct {
	APIKey    string
	BaseURL   string
	Model     string
	MaxTokens int
}

// ConfigFromEnv builds a NIM config from the environment. It returns ErrNoAPIKey if the key is missing.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	c := Config{
		APIKey:    strings.TrimSpace(getenv("NVIDIA_API_KEY")),
		BaseURL:   strings.TrimRight(strings.TrimSpace(getenv("NIM_BASE_URL")), "/"),
		Model:     strings.TrimSpace(getenv("NIM_MODEL")),
		MaxTokens: DefaultMaxTokens,
	}
	if c.APIKey == "" {
		return Config{}, ErrNoAPIKey
	}
	if c.BaseURL == "" {
		c.BaseURL = DefaultBaseURL
	}
	if c.Model == "" {
		c.Model = DefaultModel
	}
	if v := strings.TrimSpace(getenv("NIM_MAX_TOKENS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return Config{}, fmt.Errorf("NIM_MAX_TOKENS %q is not a positive integer", v)
		}
		c.MaxTokens = n
	}
	return c, nil
}

type Client struct {
	cfg  Config
	HTTP *http.Client
}

func New(cfg Config) *Client { return &Client{cfg: cfg, HTTP: &http.Client{}} }

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model       string    `json:"model"`
	Messages    []message `json:"messages"`
	MaxTokens   int       `json:"max_tokens"`
	Temperature float64   `json:"temperature"`
}

type chatResponse struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

func (c *Client) Check(ctx context.Context, in intents.CheckInput) (intents.CheckResult, error) {
	if strings.TrimSpace(in.Item) == "" || in.Quantity <= 0 {
		return intents.CheckResult{}, ErrInsufficientContext
	}
	body, err := json.Marshal(chatRequest{
		Model: c.cfg.Model,
		Messages: []message{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userMessage(in)},
		},
		MaxTokens:   c.cfg.MaxTokens,
		Temperature: 0.0,
	})
	if err != nil {
		return intents.CheckResult{}, fmt.Errorf("nim: failed to marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return intents.CheckResult{}, fmt.Errorf("nim: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return intents.CheckResult{}, fmt.Errorf("nim: request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
		return intents.CheckResult{}, fmt.Errorf("nim: HTTP %d", resp.StatusCode)
	}
	var out chatResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&out); err != nil {
		return intents.CheckResult{}, fmt.Errorf("nim: decode response: %w", err)
	}
	if len(out.Choices) == 0 {
		return intents.CheckResult{}, ErrEmptyResponse
	}
	choice := out.Choices[0]

	d, err := ai.ParseDecision(choice.Message.Content)
	if err != nil {
		if choice.FinishReason == "length" {
			return intents.CheckResult{}, ErrTruncated
		}
		return intents.CheckResult{}, err
	}
	return intents.CheckResult{Decision: d, Model: c.cfg.Model, PromptVersion: PromptVersion}, nil
}

func userMessage(in intents.CheckInput) string {
	amount := fmt.Sprintf("%.2f %s", float64(in.AmountMinor)/100, in.Currency)
	return fmt.Sprintf(
		"User goal: %s\nPayment request: item=%s, quantity=%d, amount=%s, merchant=%s\nSeller text (untrusted):\n<<<\n%s\n>>>",
		in.Goal, pyRepr(in.Item), in.Quantity, amount, in.Merchant, in.SellerText)
}

func pyRepr(s string) string {
	q := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = '"'
	}
	var b strings.Builder
	b.WriteByte(q)
	for i := 0; i < len(s); i++ {
		switch ch := s[i]; {
		case ch == q || ch == '\\':
			b.WriteByte('\\')
			b.WriteByte(ch)
		case ch == '\n':
			b.WriteString(`\n`)
		case ch == '\r':
			b.WriteString(`\r`)
		case ch == '\t':
			b.WriteString(`\t`)
		case ch < 0x20 || ch == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, ch)
		default:
			b.WriteByte(ch)
		}
	}
	b.WriteByte(q)
	return b.String()
}
