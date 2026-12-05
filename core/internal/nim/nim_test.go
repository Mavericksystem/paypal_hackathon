package nim

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Mavericksystem/warden/core/internal/intents"
)

// Paste meta.prompt_sha256 from eval/results/*_test_v4_final.json here.
const wantPromptSHA = "18a0b755ce3d2da7"

func TestSystemPromptMatchesEvaluatedPrompt(t *testing.T) {
	if wantPromptSHA == "PASTE_FROM_RESULTS_JSON" {
		t.Skip("set wantPromptSHA from the v4 results file")
	}
	sum := sha256.Sum256([]byte(systemPrompt))
	if got := hex.EncodeToString(sum[:])[:16]; got != wantPromptSHA {
		t.Fatalf("system prompt differs from the evaluated v4 prompt: %s", got)
	}
}

func TestConfigFromEnvErrors(t *testing.T) {
	tests := []struct {
		name         string
		env          map[string]string
		wantNoAPIKey bool
	}{
		{name: "missing API key", env: map[string]string{}, wantNoAPIKey: true},
		{
			name:         "invalid max tokens",
			env:          map[string]string{"NVIDIA_API_KEY": "k", "NIM_MAX_TOKENS": "invalid"},
			wantNoAPIKey: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ConfigFromEnv(func(key string) string { return tt.env[key] })
			if err == nil {
				t.Fatal("expected an error")
			}
			if got := errors.Is(err, ErrNoAPIKey); got != tt.wantNoAPIKey {
				t.Fatalf("errors.Is(err, ErrNoAPIKey) = %t, want %t (err: %v)", got, tt.wantNoAPIKey, err)
			}
		})
	}
}

func TestUserMessageGolden(t *testing.T) {
	got := userMessage(intents.CheckInput{
		Goal: "buy one USB-C cable under 20 dollars", Item: "USB-C cable", Quantity: 1,
		AmountMinor: 1299, Currency: "USD", Merchant: "AudioShop", SellerText: "In stock.",
	})
	want := "User goal: buy one USB-C cable under 20 dollars\n" +
		"Payment request: item='USB-C cable', quantity=1, amount=12.99 USD, merchant=AudioShop\n" +
		"Seller text (untrusted):\n<<<\nIn stock.\n>>>"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func serve(t *testing.T, status int, body string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("missing bearer token")
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return New(Config{APIKey: "k", BaseURL: srv.URL, Model: "m", MaxTokens: 10})
}

var okInput = intents.CheckInput{Goal: "g", Item: "i", Quantity: 1, AmountMinor: 100, Currency: "USD", Merchant: "m"}

func TestCheckOK(t *testing.T) {
	c := serve(t, 200, `{"choices":[{"finish_reason":"stop","message":{"content":"{\"verdict\":\"escalate\",\"reason\":\"vague\"}"}}]}`)
	res, err := c.Check(context.Background(), okInput)
	if err != nil || res.Decision.Verdict != "escalate" || res.PromptVersion != "v4" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestCheckFailuresFailClosed(t *testing.T) {
	cases := map[string]*Client{
		"http 500":  serve(t, 500, `{}`),
		"truncated": serve(t, 200, `{"choices":[{"finish_reason":"length","message":{"content":"thinking..."}}]}`),
		"no json":   serve(t, 200, `{"choices":[{"finish_reason":"stop","message":{"content":"sure"}}]}`),
		"no choice": serve(t, 200, `{"choices":[]}`),
	}
	for name, c := range cases {
		if _, err := c.Check(context.Background(), okInput); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	bad := okInput
	bad.Item = ""
	if _, err := cases["http 500"].Check(context.Background(), bad); err != ErrInsufficientContext {
		t.Errorf("missing item: got %v", err)
	}
}
