package main

import (
	"errors"
	"net/http"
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
