package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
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

func (c *client) fetchToken(ctx context.Context) error {
	form := url.Values{"grant_type": {"client_credentials"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/v1/oauth2/token", strings.NewReader(form.Encode()))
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
		return fmt.Errorf("token: HTTP %d: %s (debug-id=%s)", resp.StatusCode, raw, resp.Header.Get("PayPal-Debug-Id"))
	}
	var t struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Scope       string `json:"scope"`
	}
	if err := json.Unmarshal(raw, &t); err != nil {
		return fmt.Errorf("decode token: %w", err)
	}
	if t.AccessToken == "" {
		return fmt.Errorf("token response had no access_token")
	}
	c.token = t.AccessToken // never printed
	fmt.Printf("[token] ok expires_in=%ds\n[token] scope: %s\n", t.ExpiresIn, t.Scope)
	return nil
}

func (c *client) doURL(ctx context.Context, method, fullURL string, body any, requestID string) (*result, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal body: %w", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, rdr)
	if err != nil {
		return nil, fmt.Errorf("build request: %s", c.redact(err.Error()))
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
		return nil, fmt.Errorf("%s: %s", method, c.redact(err.Error()))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read response: %s", c.redact(err.Error()))
	}
	return &result{status: resp.StatusCode, header: resp.Header, raw: raw}, nil
}

func (c *client) do(ctx context.Context, method, path string, body any, requestID string) (*result, error) {
	return c.doURL(ctx, method, c.base+path, body, requestID)
}

func (c *client) show(label string, r *result) {
	fmt.Printf("\n===== %s =====\nHTTP %d  PayPal-Debug-Id=%s\n", label, r.status, r.header.Get("PayPal-Debug-Id"))
	if len(r.raw) == 0 {
		fmt.Println("(empty body)")
		return
	}
	text := string(r.raw)
	var buf bytes.Buffer
	if err := json.Indent(&buf, r.raw, "", "  "); err == nil {
		text = buf.String()
	}
	fmt.Println(c.redact(text))
}

type link struct {
	Href   string `json:"href"`
	Rel    string `json:"rel"`
	Method string `json:"method"`
}

type amountT struct {
	CurrencyCode string `json:"currency_code"`
	Value        string `json:"value"`
}

type orderResp struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	Links         []link `json:"links"`
	PaymentSource struct {
		Paypal struct {
			Attributes struct {
				Vault struct {
					ID     string `json:"id"`
					Status string `json:"status"`
					Links  []link `json:"links"`
				} `json:"vault"`
			} `json:"attributes"`
		} `json:"paypal"`
	} `json:"payment_source"`
	PurchaseUnits []struct {
		Payee struct {
			MerchantID string `json:"merchant_id"`
		} `json:"payee"`
		Payments struct {
			Authorizations []struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"authorizations"`
		} `json:"payments"`
	} `json:"purchase_units"`
}

func (o orderResp) authID() string {
	if len(o.PurchaseUnits) > 0 && len(o.PurchaseUnits[0].Payments.Authorizations) > 0 {
		return o.PurchaseUnits[0].Payments.Authorizations[0].ID
	}
	return ""
}

func (o orderResp) payee() string {
	if len(o.PurchaseUnits) > 0 {
		return o.PurchaseUnits[0].Payee.MerchantID
	}
	return ""
}

type captureResp struct {
	ID     string  `json:"id"`
	Status string  `json:"status"`
	Amount amountT `json:"amount"`
}

func parseOrder(r *result) (orderResp, error) {
	var o orderResp
	if err := json.Unmarshal(r.raw, &o); err != nil {
		return o, fmt.Errorf("decode response: %w", err)
	}
	return o, nil
}

func checkLink(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("parse link: %w", err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("refusing non https link")
	}
	switch u.Host {
	case "api.sandbox.paypal.com", "api-m.sandbox.paypal.com":
		return nil
	}
	return fmt.Errorf("refusing link host %q", u.Host)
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

type spike struct {
	c          *client
	currency   string
	storedCred bool
}

func (s *spike) amt(v string) map[string]string {
	return map[string]string{"currency_code": s.currency, "value": v}
}

type vaultInfo struct {
	id, status, deleteHref, selfHref, payee string
}

func (s *spike) vault(ctx context.Context, amount string, wait time.Duration) (vaultInfo, error) {
	var vi vaultInfo
	c := s.c

	base, got, stop, err := startReturnServer()
	if err != nil {
		return vi, err
	}
	defer stop()

	rid, err := newRequestID()
	if err != nil {
		return vi, err
	}
	body := map[string]any{
		"intent":         "CAPTURE",
		"purchase_units": []any{map[string]any{"amount": s.amt(amount)}},
		"payment_source": map[string]any{"paypal": map[string]any{
			"attributes": map[string]any{"vault": map[string]any{
				"store_in_vault": "ON_SUCCESS",
				"usage_type":     "MERCHANT",
				"customer_type":  "CONSUMER",
			}},
			"experience_context": map[string]any{
				"return_url":          base + "/return",
				"cancel_url":          base + "/cancel",
				"user_action":         "PAY_NOW",
				"shipping_preference": "NO_SHIPPING",
			},
		}},
	}
	r, err := c.do(ctx, http.MethodPost, "/v2/checkout/orders", body, rid)
	if err != nil {
		return vi, err
	}
	c.show("VAULT 1: create CAPTURE order that saves the wallet (request-id "+rid+")", r)
	if !r.ok() {
		return vi, c.httpErr("create vault order", r)
	}
	o, err := parseOrder(r)
	if err != nil {
		return vi, err
	}
	approve := ""
	for _, l := range o.Links {
		if l.Rel == "payer-action" || l.Rel == "approve" {
			approve = l.Href
			break
		}
	}
	if o.ID == "" || approve == "" {
		return vi, fmt.Errorf("vault order has no id or approval link (status=%s)", o.Status)
	}
	fmt.Printf("\n>>> Open in an incognito window and approve as the SANDBOX BUYER:\n%s\nWaiting up to %s for the redirect...\n", approve, wait)

	select {
	case q := <-got:
		if q.Get("cancelled") != "" {
			return vi, fmt.Errorf("buyer cancelled")
		}
		if q.Get("token") != o.ID {
			return vi, fmt.Errorf("redirect token %q != order id %q", q.Get("token"), o.ID)
		}
		fmt.Println("[redirect] buyer approved")
	case <-time.After(wait):
		return vi, fmt.Errorf("timed out waiting for approval")
	case <-ctx.Done():
		return vi, ctx.Err()
	}

	rid2, err := newRequestID()
	if err != nil {
		return vi, err
	}
	r, err = c.do(ctx, http.MethodPost, "/v2/checkout/orders/"+url.PathEscape(o.ID)+"/capture", nil, rid2)
	if err != nil {
		return vi, err
	}
	co, perr := parseOrder(r)
	if perr == nil {
		c.addSensitive(co.PaymentSource.Paypal.Attributes.Vault.ID) // before anything is printed
	}
	c.show("VAULT 2: capture, which saves the wallet (request-id "+rid2+")", r)
	if !r.ok() {
		return vi, c.httpErr("capture vault order", r)
	}
	if perr != nil {
		return vi, perr
	}
	v := co.PaymentSource.Paypal.Attributes.Vault
	if v.ID == "" {
		return vi, fmt.Errorf("no vault id in the capture response, check that Vault is enabled on the REST app")
	}
	for _, l := range v.Links {
		switch {
		case strings.EqualFold(l.Method, "DELETE"):
			vi.deleteHref = l.Href
		case strings.EqualFold(l.Method, "GET") && l.Rel == "self":
			vi.selfHref = l.Href
		}
	}
	vi.id, vi.status, vi.payee = v.ID, v.Status, co.payee()
	return vi, nil
}

type chargeInfo struct {
	orderID, authID, captureID, payee string
	verified                          bool
}

func (s *spike) charge(ctx context.Context, vaultID, amount string, doCapture bool) (chargeInfo, error) {
	var info chargeInfo
	c := s.c

	src := map[string]any{"vault_id": vaultID}
	if s.storedCred {
		src["stored_credential"] = map[string]any{"payment_initiator": "MERCHANT", "usage": "SUBSEQUENT"}
	}
	body := map[string]any{
		"intent":         "AUTHORIZE",
		"purchase_units": []any{map[string]any{"amount": s.amt(amount)}},
		"payment_source": map[string]any{"paypal": src},
	}
	rid, err := newRequestID()
	if err != nil {
		return info, err
	}
	r, err := c.do(ctx, http.MethodPost, "/v2/checkout/orders", body, rid)
	if err != nil {
		return info, err
	}
	c.show(fmt.Sprintf("UNATTENDED create AUTHORIZE order with vault_id, amount=%s (request-id %s)", amount, rid), r)
	if !r.ok() {
		return info, c.httpErr("create order with vault_id", r)
	}
	o, err := parseOrder(r)
	if err != nil {
		return info, err
	}
	info.orderID, info.payee, info.authID = o.ID, o.payee(), o.authID()

	if info.authID == "" {
		switch o.Status {
		case "PAYER_ACTION_REQUIRED":
			return info, errPayerAction
		case "APPROVED":
			rid2, err := newRequestID()
			if err != nil {
				return info, err
			}
			ar, err := c.do(ctx, http.MethodPost, "/v2/checkout/orders/"+url.PathEscape(o.ID)+"/authorize", nil, rid2)
			if err != nil {
				return info, err
			}
			c.show("UNATTENDED authorize (request-id "+rid2+")", ar)
			if !ar.ok() {
				return info, c.httpErr("authorize order", ar)
			}
			ao, err := parseOrder(ar)
			if err != nil {
				return info, err
			}
			info.authID = ao.authID()
		default:
			return info, fmt.Errorf("order status %q with no authorization", o.Status)
		}
		if info.authID == "" {
			return info, fmt.Errorf("no authorization id after authorize")
		}
	}
	if !doCapture {
		return info, nil
	}

	rid3, err := newRequestID()
	if err != nil {
		return info, err
	}
	cr, err := c.do(ctx, http.MethodPost, "/v2/payments/authorizations/"+url.PathEscape(info.authID)+"/capture",
		map[string]any{"amount": s.amt(amount), "final_capture": true}, rid3)
	if err != nil {
		return info, err
	}
	c.show("UNATTENDED capture (request-id "+rid3+")", cr)
	if !cr.ok() {
		return info, c.httpErr("capture", cr)
	}
	var cap captureResp
	if err := json.Unmarshal(cr.raw, &cap); err != nil || cap.ID == "" {
		return info, fmt.Errorf("decode capture response: %v (id=%q)", err, cap.ID)
	}
	info.captureID = cap.ID

	g, err := c.do(ctx, http.MethodGet, "/v2/payments/captures/"+url.PathEscape(cap.ID), nil, "")
	if err != nil {
		return info, err
	}
	c.show("VERIFY capture by GET", g)
	var v captureResp
	if g.ok() && json.Unmarshal(g.raw, &v) == nil {
		info.verified = v.Status == "COMPLETED" && v.Amount.Value == amount && v.Amount.CurrencyCode == s.currency
	}
	return info, nil
}

func (s *spike) void(ctx context.Context, authID string) error {
	rid, err := newRequestID()
	if err != nil {
		return err
	}
	r, err := s.c.do(ctx, http.MethodPost, "/v2/payments/authorizations/"+url.PathEscape(authID)+"/void", nil, rid)
	if err != nil {
		return err
	}
	s.c.show("VOID leftover authorization", r)
	if !r.ok() {
		return s.c.httpErr("void", r)
	}
	return nil
}

func (s *spike) revoke(ctx context.Context, href string) (int, error) {
	if href == "" {
		return 0, errors.New("PayPal returned no DELETE link for the vault token, not guessing an endpoint")
	}
	if err := checkLink(href); err != nil {
		return 0, err
	}
	fmt.Printf("\n[revoke] DELETE %s\n", s.c.redact(href))
	r, err := s.c.doURL(ctx, http.MethodDelete, href, nil, "")
	if err != nil {
		return 0, err
	}
	s.c.show("REVOKE vault token", r)
	if !r.ok() {
		return r.status, s.c.httpErr("revoke", r)
	}
	return r.status, nil
}

type check struct {
	name string
	pass bool
	note string
}

func printRecord(checks []check, payees map[string]string) {
	fmt.Println("\n===== D12 SPIKE RECORD =====")
	for _, ch := range checks {
		st := "PASS"
		if !ch.pass {
			st = "FAIL"
		}
		fmt.Printf("[%s] %s\n       %s\n", st, ch.name, ch.note)
	}
	fmt.Println("\nPayee merchant ids (no payee is sent, PayPal uses the API caller's own account):")
	for _, k := range []string{"vault order", "unattended A", "unattended B", "after revoke"} {
		if v, ok := payees[k]; ok && v != "" {
			fmt.Printf("  %-14s %s\n", k, v)
		}
	}
	fmt.Println("\nLIMIT: every payment went to the gateway's own sandbox business account.")
	fmt.Println("This spike proves the vault flow only. It does NOT demonstrate third party seller payments.")
}

func run() error {
	vaultAmount := flag.String("vault-amount", "1.00", "amount captured once to save the buyer's wallet")
	amountA := flag.String("amount-a", "2.50", "first unattended charge")
	amountB := flag.String("amount-b", "7.25", "second unattended charge, must differ from amount-a")
	currency := flag.String("currency", "USD", "currency code")
	storedCred := flag.Bool("stored-credential", true, "send stored_credential (MERCHANT, SUBSEQUENT) on vault_id orders, set false if PayPal rejects it")
	wait := flag.Duration("wait", 10*time.Minute, "how long to wait for buyer approval")
	flag.Parse()
	if *amountA == *amountB {
		return fmt.Errorf("amount-a and amount-b must differ")
	}

	id, secret := os.Getenv("PAYPAL_CLIENT_ID"), os.Getenv("PAYPAL_CLIENT_SECRET")
	if id == "" || secret == "" {
		return fmt.Errorf("set PAYPAL_CLIENT_ID and PAYPAL_CLIENT_SECRET (sandbox REST app credentials)")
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
	s := &spike{c: c, currency: *currency, storedCred: *storedCred}

	fmt.Println("NOTE: no payee is sent, so every payment goes to the API caller's own sandbox business account.")
	fmt.Println("This proves the vault flow only, not third party seller payments.")

	var checks []check
	add := func(name string, pass bool, note string) { checks = append(checks, check{name, pass, note}) }
	payees := map[string]string{}
	defer func() { printRecord(checks, payees) }()

	if err := c.fetchToken(ctx); err != nil {
		return err
	}

	const (
		n1 = "1. Buyer consents once and the wallet is vaulted"
		n2 = "2. Order with vault_id and intent AUTHORIZE accepted, no payer action"
		n3 = "3. Authorize then capture with no buyer interaction, amount verified by GET"
		n4 = "4. A second unattended charge with a different amount works"
		n5 = "5. After revoke through the returned DELETE link, a new payment with the old token fails"
	)

	vi, err := s.vault(ctx, *vaultAmount, *wait)
	if err != nil {
		add(n1, false, err.Error())
		return err
	}
	payees["vault order"] = vi.payee
	add(n1, true, "vault status "+vi.status+", token kept in memory only and never printed")

	revokeTried := false
	defer func() { // leave no live token behind after an early exit
		if revokeTried {
			return
		}
		cctx, cc := context.WithTimeout(context.Background(), 20*time.Second)
		defer cc()
		code, err := s.revoke(cctx, vi.deleteHref)
		fmt.Printf("\n[cleanup] revoke after early exit: HTTP %d err=%v\n", code, err)
	}()

	a, err := s.charge(ctx, vi.id, *amountA, true)
	payees["unattended A"] = a.payee
	if err != nil {
		add(n2, a.authID != "", err.Error())
		add(n3, false, err.Error())
		return err
	}
	add(n2, a.authID != "", "authorization "+a.authID)
	add(n3, a.verified, "capture "+a.captureID+", amount "+*amountA+" "+*currency)

	b, err := s.charge(ctx, vi.id, *amountB, true)
	payees["unattended B"] = b.payee
	if err != nil {
		add(n4, false, err.Error())
		return err
	}
	add(n4, b.verified, "amount "+*amountB+" "+*currency+", capture "+b.captureID)

	if vi.selfHref != "" && checkLink(vi.selfHref) == nil {
		if g, err := c.doURL(ctx, http.MethodGet, vi.selfHref, nil, ""); err != nil {
			fmt.Printf("[diag] GET vault token failed: %v\n", err)
		} else {
			c.show("DIAG: GET vault token (self link)", g)
		}
	}
	revokeTried = true
	code, rerr := s.revoke(ctx, vi.deleteHref)
	revNote := fmt.Sprintf("DELETE returned HTTP %d", code)
	if rerr != nil {
		revNote = "revoke failed: " + rerr.Error()
	}
	post, perr := s.charge(ctx, vi.id, *amountA, false)
	payees["after revoke"] = post.payee
	blocked := perr != nil
	if blocked {
		revNote += "; payment after revoke was blocked: " + perr.Error()
	} else {
		revNote += "; payment after revoke was NOT blocked, authorization " + post.authID
		if post.authID != "" {
			if err := s.void(ctx, post.authID); err != nil {
				revNote += " (void failed: " + err.Error() + ")"
			}
		}
	}
	add(n5, rerr == nil && blocked, revNote)

	for _, ch := range checks {
		if !ch.pass {
			return fmt.Errorf("one or more checks failed")
		}
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "ERROR:", err)
		os.Exit(1)
	}
}
