package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

const defaultBase = "https://api-m.sandbox.paypal.com"

var errPayerAction = errors.New("PayPal returned PAYER_ACTION_REQUIRED, so buyer approval is still needed")

type client struct {
	base, id, secret, token string
	hc                      *http.Client
	sensitive               []string
}

type result struct {
	status int
	header http.Header
	raw    []byte
}

func (r *result) ok() bool { return r.status >= 200 && r.status < 300 }

type httpError struct {
	op      string
	status  int
	debugID string
	body    string
}

func (e *httpError) Error() string {
	return fmt.Sprintf("%s: HTTP %d (PayPal-Debug-Id=%s): %s", e.op, e.status, e.debugID, e.body)
}

func newRequestID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate request id: %w", err)
	}
	return "spike2-" + hex.EncodeToString(b), nil
}

func (c *client) addSensitive(v string) {
	if len(v) >= 6 {
		c.sensitive = append(c.sensitive, v)
	}
}

func (c *client) redact(s string) string {
	for _, v := range c.sensitive {
		s = strings.ReplaceAll(s, v, "<vault-id-redacted>")
	}
	return s
}

func (c *client) httpErr(op string, r *result) error {
	return &httpError{op: op, status: r.status, debugID: r.header.Get("PayPal-Debug-Id"), body: c.redact(string(r.raw))}
}
