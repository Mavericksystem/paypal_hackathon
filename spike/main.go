package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const defaultBase = "https://api-m.sandbox.paypal.com"

type client struct {
	base, id, secret, token string
	hc                      *http.Client
}

type result struct {
	status int
	header http.Header
	raw    []byte
}

func (r *result) ok() bool { return r.status >= 200 && r.status < 300 }

func newRequestID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate request id: %w", err)
	}
	return "spike-" + hex.EncodeToString(b), nil
}

func (c *client) fetchToken(ctx context.Context) error {
	form := url.Values{"grant_type": {"client_credentials"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.base+"/v1/oauth2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.SetBasicAuth(c.id, c.secret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("token request: %w", err)
	}

	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("token: HTTP %d: %s (debug-id=%s)",
			resp.StatusCode, raw, resp.Header.Get("PayPal-Debug-Id"))
	}
	var t struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		TokenType   string `json:"token_type"`
	}
	if err := json.Unmarshal(raw, &t); err != nil {
		return fmt.Errorf("decode token: %w", err)
	}
	if t.AccessToken == "" {
		return fmt.Errorf("token response had no access_token")
	}
	c.token = t.AccessToken // never printed
	fmt.Printf("[token] ok type=%s expires_in=%ds\n", t.TokenType, t.ExpiresIn)
	return nil
}
func (c *client) do(ctx context.Context, method, path string, body any, requestID string) (*result, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal body: %w", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Prefer", "return=representation")
	if requestID != "" {
		req.Header.Set("PayPal-Request-Id", requestID)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read %s %s: %w", method, path, err)
	}
	return &result{status: resp.StatusCode, header: resp.Header, raw: raw}, nil
}

func show(label string, r *result) {
	fmt.Printf("\n===== %s =====\nHTTP %d  PayPal-Debug-Id=%s\n",
		label, r.status, r.header.Get("PayPal-Debug-Id"))
	var buf bytes.Buffer
	if err := json.Indent(&buf, r.raw, "", "  "); err != nil {
		fmt.Println(string(r.raw))
		return
	}
	fmt.Println(buf.String())
}

func mustOK(label string, r *result) error {
	if !r.ok() {
		return fmt.Errorf("%s failed: HTTP %d: %s", label, r.status, r.raw)
	}
	return nil
}

func startReturnServer() (base string, got <-chan url.Values, stop func(), err error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, nil, fmt.Errorf("listen: %w", err)
	}
	ch := make(chan url.Values, 1)
	send := func(v url.Values) {
		select {
		case ch <- v:
		default:
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/return", func(w http.ResponseWriter, r *http.Request) {
		send(r.URL.Query())
		fmt.Fprintln(w, "Approved. You can close this tab.")
	})
	mux.HandleFunc("/cancel", func(w http.ResponseWriter, r *http.Request) {
		send(url.Values{"cancelled": {"1"}})
		fmt.Fprintln(w, "Cancelled.")
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	stop = func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}
	return "http://" + ln.Addr().String(), ch, stop, nil
}

type link struct {
	Href   string `json:"href"`
	Rel    string `json:"rel"`
	Method string `json:"method"`
}

type orderResp struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Links  []link `json:"links"`
}

type authorizeResp struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	PurchaseUnits []struct {
		Payments struct {
			Authorizations []struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"authorizations"`
		} `json:"payments"`
	} `json:"purchase_units"`
}

type captureResp struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

type step struct {
	name  string
	path  string
	body  func(amount string) any
	reqID string
}

func extractID(name string, raw []byte) string {
	switch name {
	case "authorize":
		var a authorizeResp
		if json.Unmarshal(raw, &a) == nil && len(a.PurchaseUnits) > 0 &&
			len(a.PurchaseUnits[0].Payments.Authorizations) > 0 {
			return a.PurchaseUnits[0].Payments.Authorizations[0].ID
		}
	default: // create, capture: top-level id
		var o struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &o) == nil {
			return o.ID
		}
	}
	return ""
}

func run() error {
	amount := flag.String("amount", "10.00", "order amount")
	currency := flag.String("currency", "USD", "currency code")
	replay := flag.String("replay", "capture", "which call to replay with the same PayPal-Request-Id: create|authorize|capture|none")
	mutate := flag.Bool("mutate", false, "replay with a DIFFERENT amount but the same request id (tests conflict behaviour)")
	manual := flag.Bool("manual", false, "don't run a local redirect listener; use example.com URLs and press Enter after approving")
	wait := flag.Duration("wait", 10*time.Minute, "how long to wait for buyer approval")
	flag.Parse()

	switch *replay {
	case "create", "authorize", "capture", "none":
	default:
		return fmt.Errorf("invalid -replay %q", *replay)
	}

	id, secret := os.Getenv("PAYPAL_CLIENT_ID"), os.Getenv("PAYPAL_CLIENT_SECRET")
	if id == "" || secret == "" {
		return fmt.Errorf("set PAYPAL_CLIENT_ID and PAYPAL_CLIENT_SECRET (sandbox REST app creditals)")
	}
	base := os.Getenv("PAYPAL_BASE_URL")
	if base == "" {
		base = defaultBase
	}
	if !strings.Contains(base, "sandbox") {
		return fmt.Errorf("refusing non-sandbox base URL %q", base)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *wait+5*time.Minute)
	defer cancel()
	c := &client{base: base, id: id, secret: secret, hc: &http.Client{Timeout: 30 * time.Second}}

	// 1. token
	if err := c.fetchToken(ctx); err != nil {
		return err
	}
	returnURL, cancelURL := "https://example.com/return", "https://example.com/cancel"
	var got <-chan url.Values
	if !*manual {
		b, ch, stop, err := startReturnServer()
		if err != nil {
			return err
		}
		defer stop()
		got = ch
		returnURL, cancelURL = b+"/return", b+"/cancel"
	}

	steps := map[string]*step{}
	newStep := func(name, path string, body func(string) any) (*step, error) {
		rid, err := newRequestID()
		if err != nil {
			return nil, err
		}
		s := &step{name: name, path: path, body: body, reqID: rid}
		steps[name] = s
		return s, nil
	}
	amt := func(v string) map[string]string {
		return map[string]string{"currency_code": *currency, "value": v}
	}

	createStep, err := newStep("create", "/v2/checkout/orders", func(v string) any {
		return map[string]any{
			"intent":         "AUTHORIZE",
			"purchase_units": []any{map[string]any{"amount": amt(v)}},
			"payment_source": map[string]any{"paypal": map[string]any{
				"experience_context": map[string]any{
					"return_url":          returnURL,
					"cancel_url":          cancelURL,
					"user_action":         "PAY_NOW",
					"shipping_preference": "NO_SHIPPING",
				}}},
		}
	})
	if err != nil {
		return err
	}
	r, err := c.do(ctx, http.MethodPost, createStep.path, createStep.body(*amount), createStep.reqID)
	if err != nil {
		return err
	}
	show("CREATE ORDER (request-id "+createStep.reqID+")", r)
	if err := mustOK("create order", r); err != nil {
		return err
	}
	var order orderResp
	if err := json.Unmarshal(r.raw, &order); err != nil || order.ID == "" {
		return fmt.Errorf("decode order: %v (id=%q)", err, order.ID)
	}

	var approve string
	for _, l := range order.Links {
		if l.Rel == "payer-action" || l.Rel == "approve" {
			approve = l.Href
			break
		}
	}
	if approve == "" {
		return fmt.Errorf("no payer-action/approve link in response (status=%s)", order.Status)
	}
	fmt.Printf("\n>>> Open in a browser and approve as the SANDBOX BUYER:\n%s\n", approve)

	if *manual {
		fmt.Print("\nPress Enter after approving... ")
		if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
			return fmt.Errorf("stdin: %w", err)
		}
	} else {
		fmt.Printf("Waiting up to %s for the redirect...\n", *wait)
		select {
		case q := <-got:
			if q.Get("cancelled") != "" {
				return fmt.Errorf("buyer cancelled")
			}
			fmt.Printf("[redirect] token=%s PayerID=%s\n", q.Get("token"), q.Get("PayerID"))
			if q.Get("token") != order.ID {
				return fmt.Errorf("redirect token %q != order id %q", q.Get("token"), order.ID)
			}
		case <-time.After(*wait):
			return fmt.Errorf("timed out waiting for approval")
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	authStep, err := newStep("authorize", "/v2/checkout/orders/"+url.PathEscape(order.ID)+"/authorize",
		func(string) any { return nil })
	if err != nil {
		return err
	}
	r, err = c.do(ctx, http.MethodPost, authStep.path, nil, authStep.reqID)
	if err != nil {
		return err
	}
	show("AUTHORIZE ORDER (request-id "+authStep.reqID+")", r)
	if err := mustOK("authorize order", r); err != nil {
		return err
	}
	authID := extractID("authorize", r.raw)
	if authID == "" {
		return fmt.Errorf("no authorization id in authorize response")
	}

	capStep, err := newStep("capture", "/v2/payments/authorizations/"+url.PathEscape(authID)+"/capture",
		func(v string) any {
			return map[string]any{"amount": amt(v), "final_capture": true}
		})
	if err != nil {
		return err
	}
	r, err = c.do(ctx, http.MethodPost, capStep.path, capStep.body(*amount), capStep.reqID)
	if err != nil {
		return err
	}
	show("CAPTURE (request-id "+capStep.reqID+")", r)
	if err := mustOK("capture", r); err != nil {
		return err
	}
	var cap captureResp
	_ = json.Unmarshal(r.raw, &cap)
	firstIDs := map[string]string{"create": order.ID, "authorize": authID, "capture": cap.ID}
	firstStatus := map[string]int{"create": 0, "authorize": 0, "capture": r.status}

	if *replay != "none" {
		s := steps[*replay]
		v := *amount
		if *mutate {
			v = "1.00"
			if *amount == "1.00" {
				v = "2.00"
			}
		}
		rr, err := c.do(ctx, http.MethodPost, s.path, s.body(v), s.reqID)
		if err != nil {
			return err
		}
		show(fmt.Sprintf("REPLY %s (same request-id %s, amount=%s)", s.name, s.reqID, v), rr)
		replayID := extractID(s.name, rr.raw)

		fmt.Printf("\n===== D11 RECORD =====\n")
		fmt.Printf("replayed call: %s\n", s.name)
		fmt.Printf("same request-id: %s\n", s.reqID)
		fmt.Printf("mutated body: %v\n", *mutate)
		fmt.Printf("reply HTTP status: %d\n", rr.status)
		fmt.Printf("replay PayPal-Debug-Id: %s\n", rr.header.Get("PayPal-Debug-Id"))
		fmt.Printf("original resource id: %s\n", firstIDs[s.name])
		fmt.Printf("replay resource id: %s\n", replayID)
		fmt.Printf("same resource id: %v\n", replayID != "" && replayID == firstIDs[s.name])
		_ = firstStatus
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "ERROR:", err)
		os.Exit(1)
	}
}
