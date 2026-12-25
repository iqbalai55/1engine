package payments

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func signCreemBody(raw []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(raw)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestCreemWebhookSignatureUsesExactRawBody(t *testing.T) {
	client := CreemClient{Config: CreemConfig{WebhookSecret: "creem-webhook-secret"}}
	raw := []byte(`{"eventType":"checkout.completed"}`)
	signature := signCreemBody(raw, "creem-webhook-secret")
	if !client.VerifyWebhookSignature(raw, signature) {
		t.Fatal("valid Creem webhook signature rejected")
	}
	if !client.VerifyWebhookSignature(raw, "  "+strings.ToUpper(signature)+" ") {
		t.Fatal("signature header was not trimmed and lowercased")
	}
	tampered := []byte(`{"eventType": "checkout.completed"}`)
	if client.VerifyWebhookSignature(tampered, signature) {
		t.Fatal("signature accepted after the raw body changed")
	}
	for _, header := range []string{"", "   "} {
		if client.VerifyWebhookSignature(raw, header) {
			t.Fatalf("empty signature %q was accepted", header)
		}
	}
	unconfigured := CreemClient{}
	if unconfigured.VerifyWebhookSignature(raw, signature) {
		t.Fatal("webhook signature accepted without a configured secret")
	}
}

func TestCreemCreateCheckoutSendsCreemRequest(t *testing.T) {
	type captured struct {
		method      string
		path        string
		apiKey      string
		contentType string
		raw         string
		payload     creemCheckoutRequest
	}
	requests := make(chan captured, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var payload creemCheckoutRequest
		_ = json.Unmarshal(raw, &payload)
		requests <- captured{method: r.Method, path: r.URL.Path, apiKey: r.Header.Get("x-api-key"), contentType: r.Header.Get("content-type"), raw: string(raw), payload: payload}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"ch_123","checkout_url":"https://checkout.creem.io/ch_123"}`)
	}))
	defer server.Close()
	client := CreemClient{
		Config: CreemConfig{
			APIKey:        "creem_test_secret",
			WebhookSecret: "creem-webhook-secret",
			ProductID:     "prod_123",
			APIURL:        server.URL + "/",
			SuccessURL:    "https://app.example.com/dashboard/user/billing?payment=success",
		},
		HTTP: server.Client(),
	}
	result, err := client.CreateCheckout(context.Background(), "123e4567-e89b-12d3-a456-426614174000", "inference-order-1", "user@example.com", 1000)
	if err != nil {
		t.Fatal(err)
	}
	if result.ID != "ch_123" || result.CheckoutURL != "https://checkout.creem.io/ch_123" {
		t.Fatalf("checkout = %+v", result)
	}
	request := <-requests
	if request.method != http.MethodPost || request.path != "/v1/checkouts" {
		t.Fatalf("checkout request = %s %s", request.method, request.path)
	}
	if request.apiKey != "creem_test_secret" || request.contentType != "application/json" {
		t.Fatalf("checkout headers = api-key %q content-type %q", request.apiKey, request.contentType)
	}
	payload := request.payload
	if payload.ProductID != "prod_123" || payload.RequestID != "123e4567-e89b-12d3-a456-426614174000" || payload.CustomPrice != 1000 {
		t.Fatalf("checkout payload = %+v", payload)
	}
	if payload.Metadata["purchase_id"] != "123e4567-e89b-12d3-a456-426614174000" || payload.Metadata["order_id"] != "inference-order-1" {
		t.Fatalf("checkout metadata = %+v", payload.Metadata)
	}
	if payload.Customer == nil || payload.Customer.Email != "user@example.com" {
		t.Fatalf("checkout customer = %+v", payload.Customer)
	}
	successURL, err := url.Parse(payload.SuccessURL)
	if err != nil {
		t.Fatal(err)
	}
	if successURL.Query().Get("payment") != "success" || successURL.Query().Get("purchase_id") != "123e4567-e89b-12d3-a456-426614174000" {
		t.Fatalf("checkout success_url = %q", payload.SuccessURL)
	}
}

func TestCreemCreateCheckoutOmitsEmptyCustomer(t *testing.T) {
	requests := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		requests <- string(raw)
		_, _ = io.WriteString(w, `{"id":"ch_123","checkout_url":"https://checkout.creem.io/ch_123"}`)
	}))
	defer server.Close()
	client := CreemClient{Config: CreemConfig{APIKey: "key", WebhookSecret: "secret", ProductID: "prod_123", APIURL: server.URL, SuccessURL: "https://app.example.com/paid"}, HTTP: server.Client()}
	if _, err := client.CreateCheckout(context.Background(), "purchase-1", "order-1", "", 1000); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(<-requests, `"customer"`) {
		t.Fatal("empty customer email produced a customer object")
	}
}

func TestCreemCreateCheckoutRejectsErrorsAndIncompleteResponses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"upstream error does not leak body or key", http.StatusBadGateway, `{"error":"creem_test_secret failed"}`},
		{"missing checkout url", http.StatusOK, `{"id":"ch_123"}`},
		{"missing checkout id", http.StatusOK, `{"checkout_url":"https://checkout.creem.io/ch_123"}`},
		{"invalid json", http.StatusOK, `not json`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			client := CreemClient{Config: CreemConfig{APIKey: "creem_test_secret", WebhookSecret: "secret", ProductID: "prod_123", APIURL: server.URL, SuccessURL: "https://app.example.com/paid"}, HTTP: server.Client()}
			_, err := client.CreateCheckout(context.Background(), "purchase-1", "order-1", "user@example.com", 1000)
			if err == nil {
				t.Fatal("checkout error response was accepted")
			}
			if strings.Contains(err.Error(), "creem_test_secret") || strings.Contains(err.Error(), "upstream") {
				t.Fatalf("checkout error leaked response data: %v", err)
			}
		})
	}
	if _, err := (CreemClient{}).CreateCheckout(context.Background(), "purchase-1", "order-1", "", 1000); !errors.Is(err, ErrPaymentNotConfigured) {
		t.Fatalf("unconfigured checkout error = %v", err)
	}
}

func TestParseCreemWebhookAmountsWithoutFloatLoss(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want int64
	}{
		{"number", `{"eventType":"checkout.completed","object":{"id":"ch_1","status":"completed","request_id":"req","metadata":{"purchase_id":"purchase-1"},"order":{"status":"paid","currency":"USD","amount":1000}}}`, 1000},
		{"string", `{"eventType":"checkout.completed","object":{"id":"ch_1","status":"completed","request_id":"req","metadata":{"purchase_id":"purchase-1"},"order":{"status":"paid","currency":"USD","amount":"1000"}}}`, 1000},
		{"decimal string", `{"eventType":"checkout.completed","object":{"id":"ch_1","status":"completed","order":{"status":"paid","currency":"USD","amount":"1000.00"}}}`, 1000},
		{"exponent number", `{"eventType":"checkout.completed","object":{"id":"ch_1","order":{"status":"paid","currency":"USD","amount":1e3}}}`, 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event, err := ParseCreemWebhook([]byte(tc.raw))
			if err != nil {
				t.Fatal(err)
			}
			if event.EventType != "checkout.completed" || event.Object.ID != "ch_1" || event.Object.Order.Status != "paid" {
				t.Fatalf("parsed event = %+v", event)
			}
			got, err := ParseCreemCents(event.Object.Order.Amount)
			if err != nil || got != tc.want {
				t.Fatalf("parsed cents = %d, %v; want %d", got, err, tc.want)
			}
		})
	}
	for _, raw := range []string{`{"eventType":"checkout.completed","object":{"order":{"amount":100.5}}}`, `{"eventType":"checkout.completed","object":{"order":{"amount":"100.5"}}}`, `{"eventType":"checkout.completed","object":{"order":{"amount":-100}}}`, `{"eventType":"checkout.completed","object":{"order":{"amount":"-100"}}}`, `{"eventType":"checkout.completed","object":{"order":{"amount":"1/2"}}}`, `{"eventType":"checkout.completed","object":{"order":{"amount":"999999999999999999999999"}}}`, `{"eventType":"checkout.completed","object":{"order":{}}}`} {
		event, err := ParseCreemWebhook([]byte(raw))
		if err != nil {
			t.Fatalf("valid JSON rejected for %s: %v", raw, err)
		}
		if _, err := ParseCreemCents(event.Object.Order.Amount); err == nil {
			t.Fatalf("invalid amount accepted for %s", raw)
		}
	}
	for _, raw := range []string{`{`, `{"eventType":"checkout.completed"} {}`} {
		if _, err := ParseCreemWebhook([]byte(raw)); err == nil {
			t.Fatalf("malformed webhook accepted: %s", raw)
		}
	}
}

func TestCreemPurchaseIDPrefersMetadataAndValidatesUUID(t *testing.T) {
	purchaseID := "123e4567-e89b-12d3-a456-426614174000"
	if got, err := creemPurchaseID(CreemWebhook{Object: CreemCheckoutObject{Metadata: map[string]any{"purchase_id": purchaseID}, RequestID: "other"}}); err != nil || got != purchaseID {
		t.Fatalf("metadata purchase id = %q, %v", got, err)
	}
	if got, err := creemPurchaseID(CreemWebhook{Object: CreemCheckoutObject{RequestID: purchaseID}}); err != nil || got != purchaseID {
		t.Fatalf("request id fallback = %q, %v", got, err)
	}
	for _, event := range []CreemWebhook{
		{Object: CreemCheckoutObject{}},
		{Object: CreemCheckoutObject{Metadata: map[string]any{"purchase_id": "not-a-uuid"}}},
		{Object: CreemCheckoutObject{RequestID: "not-a-uuid"}},
	} {
		if _, err := creemPurchaseID(event); !errors.Is(err, ErrCreemPurchaseNotFound) {
			t.Fatalf("invalid purchase id error = %v", err)
		}
	}
}

func TestValidateCreemPaymentRejectsMismatches(t *testing.T) {
	base := CreemWebhook{
		EventType: "checkout.completed",
		Object: CreemCheckoutObject{
			ID:     "ch_123",
			Status: "completed",
			Order:  CreemOrder{Status: "paid", Currency: "USD", Amount: json.Number("1000")},
		},
	}
	stored := creemPurchaseRecord{checkoutID: "ch_123", priceCents: 1000}
	if err := validateCreemPayment(base, 1000, stored); err != nil {
		t.Fatalf("valid payment rejected: %v", err)
	}
	lowercaseCurrency := base
	lowercaseCurrency.Object.Order.Currency = "usd"
	if err := validateCreemPayment(lowercaseCurrency, 1000, stored); err != nil {
		t.Fatalf("case-insensitive currency rejected: %v", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*CreemWebhook)
		cents  int64
		want   error
	}{
		{"checkout not completed", func(e *CreemWebhook) { e.Object.Status = "pending" }, 1000, ErrCreemPaymentNotCompleted},
		{"order not paid", func(e *CreemWebhook) { e.Object.Order.Status = "pending" }, 1000, ErrCreemPaymentNotCompleted},
		{"checkout mismatch", func(e *CreemWebhook) { e.Object.ID = "ch_other" }, 1000, ErrCreemCheckoutMismatch},
		{"missing checkout", func(e *CreemWebhook) { e.Object.ID = "" }, 1000, ErrCreemCheckoutMismatch},
		{"currency mismatch", func(e *CreemWebhook) { e.Object.Order.Currency = "eur" }, 1000, ErrCreemCurrencyMismatch},
		{"amount mismatch", func(*CreemWebhook) {}, 999, ErrCreemAmountMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := base
			tc.mutate(&event)
			if err := validateCreemPayment(event, tc.cents, stored); !errors.Is(err, tc.want) {
				t.Fatalf("validation error = %v, want %v", err, tc.want)
			}
		})
	}
}
