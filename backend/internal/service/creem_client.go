package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const TextVoucherOrder = "text_voucher"

var textTiers = [...]int{10, 20, 50, 100}

type creemClient struct {
	base, key, webhook, mode string
	products                 map[int]string
	http                     *http.Client
}

func loadCreem() *creemClient {
	mode := os.Getenv("CREEM_MODE")
	base := map[string]string{"test": "https://test-api.creem.io", "prod": "https://api.creem.io"}[mode]
	c := &creemClient{base: base, mode: mode, key: os.Getenv("CREEM_API_KEY"), webhook: os.Getenv("CREEM_WEBHOOK_SECRET"), products: map[int]string{}, http: &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	for _, n := range textTiers {
		c.products[n] = strings.TrimSpace(os.Getenv("CREEM_PRODUCT_" + strconv.Itoa(n)))
	}
	return c
}
func (s *PaymentService) creemClient() *creemClient {
	return loadCreem()
}
func (c *creemClient) ready(n int) bool {
	return c.base != "" && c.key != "" && c.webhook != "" && c.products[n] != ""
}

type TextOffer struct {
	PaymentTypes []string `json:"payment_types"`
	PaymentType  string   `json:"payment_type"`
	USD          int      `json:"usd"`
	Points       int      `json:"points"`
	Available    bool     `json:"available"`
}

func (s *PaymentService) TextOffers(ctx context.Context) ([]TextOffer, error) {
	cfg, err := s.configService.GetPaymentConfig(ctx)
	if err != nil {
		return nil, err
	}
	offers := make([]TextOffer, 0, len(textTiers))
	for _, n := range textTiers {
		offers = append(offers, TextOffer{USD: n, Points: n, PaymentTypes: []string{}})
	}
	if !cfg.Enabled {
		return offers, nil
	}
	var unavailable error
	available := false
	for _, channel := range cfg.TextVoucherChannels {
		if !cfg.supportsTextCheckoutWindow(channel) {
			continue
		}
		catalog, err := s.textCatalogFor(ctx, channel)
		if err != nil {
			slog.Warn("payment catalog unavailable", "channel", channel, "error", err)
			unavailable = err
			continue
		}
		for i, n := range textTiers {
			if catalog.Products[n] == "" {
				continue
			}
			offer := &offers[i]
			offer.PaymentTypes = append(offer.PaymentTypes, channel)
			offer.PaymentType = offer.PaymentTypes[0]
			offer.Available = true
			available = true
		}
	}
	if !available && unavailable != nil {
		return nil, unavailable
	}
	return offers, nil
}

// Only documented input, authentication and not-found errors prove rejection.
// A timeout, a broken response body or an unexpected status can follow acceptance.
type creemHTTPError struct{ status int }

func (e creemHTTPError) Error() string { return fmt.Sprintf("creem returned HTTP %d", e.status) }
func creemRequestRejected(err error) bool {
	var e creemHTTPError
	return errors.As(err, &e) && (e.status == http.StatusBadRequest || e.status == http.StatusUnauthorized || e.status == http.StatusNotFound)
}

type creemNotSent struct{ error }

func (e creemNotSent) Unwrap() error { return e.error }
func creemRequestNotSent(err error) bool {
	var e creemNotSent
	return errors.As(err, &e)
}
func (c *creemClient) call(ctx context.Context, method, path string, input, output any) error {
	if c.base == "" || c.key == "" {
		return creemNotSent{errors.New("creem is not configured")}
	}
	var body io.Reader
	if input != nil {
		encoded, err := json.Marshal(input)
		if err != nil {
			return creemNotSent{err}
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return creemNotSent{err}
	}
	req.Header.Set("x-api-key", c.key)
	req.Header.Set("Content-Type", "application/json")
	if err := ctx.Err(); err != nil {
		return creemNotSent{err}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// Transport errors include the URL. Keep merchant references out of logs.
		if requestErr, ok := err.(*url.Error); ok {
			safe := *requestErr
			safe.URL, _, _ = strings.Cut(requestErr.URL, "?")
			err = &safe
		}
		return fmt.Errorf("creem request did not complete: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return creemHTTPError{resp.StatusCode}
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(output)
}

type creemCheckout struct {
	ID  string `json:"id"`
	URL string `json:"checkout_url"`
}

func (c *creemClient) checkout(ctx context.Context, product, trade, success string) (creemCheckout, error) {
	var result creemCheckout
	err := c.call(ctx, "POST", "/v1/checkouts", map[string]any{"product_id": product, "units": 1, "request_id": trade, "success_url": success}, &result)
	if err != nil {
		return result, err
	}
	if result.ID == "" || !result.validURL() {
		return result, fmt.Errorf("invalid hosted checkout response")
	}
	return result, nil
}
func (c creemCheckout) validURL() bool {
	u, err := url.Parse(c.URL)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil
}

func (c *creemClient) validSignature(body []byte, signature string) bool {
	if c.webhook == "" || c.base == "" {
		return false
	}
	got, err := hex.DecodeString(signature)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(c.webhook))
	_, _ = mac.Write(body)
	return hmac.Equal(mac.Sum(nil), got)
}
