package payments

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"billing-backend/internal/domain"
	"github.com/jackc/pgx/v5"
)

type CreemConfig struct {
	APIKey        string
	WebhookSecret string
	ProductID     string
	APIURL        string
	SuccessURL    string
}

type CreemClient struct {
	Config CreemConfig
	HTTP   *http.Client
}

type CreemCheckout struct {
	ID          string
	CheckoutURL string
}

type creemCheckoutRequest struct {
	ProductID   string            `json:"product_id"`
	RequestID   string            `json:"request_id"`
	CustomPrice int64             `json:"custom_price"`
	SuccessURL  string            `json:"success_url"`
	Metadata    map[string]string `json:"metadata"`
	Customer    *creemCustomer    `json:"customer,omitempty"`
}

type creemCustomer struct {
	Email string `json:"email"`
}

type creemCheckoutResponse struct {
	ID          string `json:"id"`
	CheckoutURL string `json:"checkout_url"`
}

type CreemWebhook struct {
	EventType string              `json:"eventType"`
	Object    CreemCheckoutObject `json:"object"`
}

type CreemCheckoutObject struct {
	ID        string         `json:"id"`
	Status    string         `json:"status"`
	RequestID string         `json:"request_id"`
	Metadata  map[string]any `json:"metadata"`
	Order     CreemOrder     `json:"order"`
}

type CreemOrder struct {
	Status   string `json:"status"`
	Currency string `json:"currency"`
	Amount   any    `json:"amount"`
}

var (
	ErrUnsupportedPaymentMethod = errors.New("unsupported payment method")
	ErrPaymentNotConfigured     = errors.New("payment method is not configured")
	ErrCreemInvalidSignature    = errors.New("invalid Creem webhook signature")
	ErrCreemInvalidPayload      = errors.New("invalid Creem webhook payload")
	ErrCreemPurchaseNotFound    = errors.New("Creem purchase not found")
	ErrCreemPaymentNotCompleted = errors.New("Creem payment is not completed")
	ErrCreemCheckoutMismatch    = errors.New("Creem checkout does not match purchase")
	ErrCreemCurrencyMismatch    = errors.New("Creem currency does not match purchase")
	ErrCreemAmountMismatch      = errors.New("Creem amount does not match purchase")
)

var (
	creemAmountPattern = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?$`)
	creemUUIDPattern   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

func (c CreemClient) Configured() bool {
	return c.Config.APIKey != "" && c.Config.ProductID != "" && c.Config.APIURL != "" && c.Config.SuccessURL != "" && c.Config.WebhookSecret != ""
}

func (c CreemClient) CreateCheckout(ctx context.Context, purchaseID, orderID, email string, priceCents int64) (CreemCheckout, error) {
	if !c.Configured() {
		return CreemCheckout{}, ErrPaymentNotConfigured
	}
	if priceCents <= 0 {
		return CreemCheckout{}, errors.New("Creem checkout price must be positive")
	}
	successURL, err := creemSuccessURL(c.Config.SuccessURL, purchaseID)
	if err != nil {
		return CreemCheckout{}, err
	}
	payload := creemCheckoutRequest{
		ProductID:   c.Config.ProductID,
		RequestID:   purchaseID,
		CustomPrice: priceCents,
		SuccessURL:  successURL,
		Metadata:    map[string]string{"purchase_id": purchaseID, "order_id": orderID},
	}
	if email != "" {
		payload.Customer = &creemCustomer{Email: email}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return CreemCheckout{}, errors.New("could not encode Creem checkout request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.Config.APIURL, "/")+"/v1/checkouts", bytes.NewReader(body))
	if err != nil {
		return CreemCheckout{}, errors.New("could not create Creem checkout request")
	}
	req.Header.Set("x-api-key", c.Config.APIKey)
	req.Header.Set("content-type", "application/json")
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return CreemCheckout{}, errors.New("Creem checkout request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return CreemCheckout{}, fmt.Errorf("Creem checkout returned status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return CreemCheckout{}, errors.New("could not read Creem checkout response")
	}
	var result creemCheckoutResponse
	if err := json.Unmarshal(data, &result); err != nil {
		return CreemCheckout{}, errors.New("Creem checkout returned an invalid response")
	}
	if result.ID == "" || result.CheckoutURL == "" {
		return CreemCheckout{}, errors.New("Creem checkout returned an incomplete response")
	}
	return CreemCheckout{ID: result.ID, CheckoutURL: result.CheckoutURL}, nil
}

func creemSuccessURL(base, purchaseID string) (string, error) {
	parsed, err := url.Parse(base)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", errors.New("Creem success URL is invalid")
	}
	query := parsed.Query()
	query.Set("purchase_id", purchaseID)
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

func (c CreemClient) VerifyWebhookSignature(raw []byte, signature string) bool {
	if c.Config.WebhookSecret == "" {
		return false
	}
	got := strings.ToLower(strings.TrimSpace(signature))
	if got == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(c.Config.WebhookSecret))
	mac.Write(raw)
	want := hex.EncodeToString(mac.Sum(nil))
	if len(got) != len(want) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func ParseCreemWebhook(raw []byte) (CreemWebhook, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var event CreemWebhook
	if err := decoder.Decode(&event); err != nil {
		return CreemWebhook{}, err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return CreemWebhook{}, errors.New("Creem webhook contains trailing data")
	}
	return event, nil
}

func ParseCreemCents(value any) (int64, error) {
	var raw string
	switch typed := value.(type) {
	case json.Number:
		raw = typed.String()
	case string:
		raw = strings.TrimSpace(typed)
	default:
		return 0, errors.New("invalid Creem amount")
	}
	if raw == "" || !creemAmountPattern.MatchString(raw) {
		return 0, errors.New("invalid Creem amount")
	}
	rat, ok := new(big.Rat).SetString(raw)
	if !ok || rat.Sign() < 0 || !rat.IsInt() || !rat.Num().IsInt64() {
		return 0, errors.New("invalid Creem amount")
	}
	return rat.Num().Int64(), nil
}

func creemPurchaseID(event CreemWebhook) (string, error) {
	var purchaseID string
	if event.Object.Metadata != nil {
		if value, ok := event.Object.Metadata["purchase_id"].(string); ok {
			purchaseID = strings.TrimSpace(value)
		}
	}
	if purchaseID == "" {
		purchaseID = strings.TrimSpace(event.Object.RequestID)
	}
	if !creemUUIDPattern.MatchString(purchaseID) {
		return "", fmt.Errorf("%w: invalid purchase id", ErrCreemPurchaseNotFound)
	}
	return purchaseID, nil
}

type creemPurchaseRecord struct {
	id         string
	tenantID   string
	credits    int64
	amountIDR  int64
	state      string
	checkoutID string
	priceCents int64
	orderID    string
}

func validateCreemPayment(event CreemWebhook, paidCents int64, purchase creemPurchaseRecord) error {
	checkout := event.Object
	if checkout.Status != "completed" || checkout.Order.Status != "paid" {
		return fmt.Errorf("%w: checkout status %q order status %q", ErrCreemPaymentNotCompleted, checkout.Status, checkout.Order.Status)
	}
	if checkout.ID == "" || checkout.ID != purchase.checkoutID {
		return fmt.Errorf("%w: checkout id does not match", ErrCreemCheckoutMismatch)
	}
	if !strings.EqualFold(checkout.Order.Currency, "USD") {
		return fmt.Errorf("%w: order currency is %q", ErrCreemCurrencyMismatch, checkout.Order.Currency)
	}
	if paidCents != purchase.priceCents {
		return fmt.Errorf("%w: paid amount does not match", ErrCreemAmountMismatch)
	}
	return nil
}

func (s *Service) ObserveCreemNotification(ctx context.Context, raw []byte, signature string) error {
	if !s.Creem.VerifyWebhookSignature(raw, signature) {
		return ErrCreemInvalidSignature
	}
	event, err := ParseCreemWebhook(raw)
	if err != nil {
		return fmt.Errorf("%w: invalid JSON", ErrCreemInvalidPayload)
	}
	if event.EventType != "checkout.completed" {
		return nil
	}
	paidCents, err := ParseCreemCents(event.Object.Order.Amount)
	if err != nil {
		return fmt.Errorf("%w: invalid order amount", ErrCreemInvalidPayload)
	}
	purchaseID, err := creemPurchaseID(event)
	if err != nil {
		return err
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var purchase creemPurchaseRecord
	var paymentMethod string
	err = tx.QueryRow(ctx, `SELECT id,tenant_id,credit_micros,amount_idr,state,COALESCE(creem_checkout_id,''),COALESCE(creem_price_cents,0),order_id,payment_method FROM purchases WHERE id=$1 FOR UPDATE`, purchaseID).Scan(&purchase.id, &purchase.tenantID, &purchase.credits, &purchase.amountIDR, &purchase.state, &purchase.checkoutID, &purchase.priceCents, &purchase.orderID, &paymentMethod)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrCreemPurchaseNotFound
	}
	if err != nil {
		return err
	}
	if domain.PaymentMethod(paymentMethod) != domain.PaymentCreem {
		return ErrCreemPurchaseNotFound
	}
	if err = validateCreemPayment(event, paidCents, purchase); err != nil {
		return err
	}
	eventKey := strings.Join([]string{
		event.Object.ID,
		event.EventType,
		event.Object.Status,
		event.Object.Order.Status,
		strconv.FormatInt(paidCents, 10),
	}, ":")
	_, err = tx.Exec(ctx, `INSERT INTO payment_observations(purchase_id,source,event_key,status,gross_amount,payload) VALUES($1,'creem',$2,'settlement',$3,$4) ON CONFLICT(purchase_id,source,event_key) DO NOTHING`, purchase.id, eventKey, strconv.FormatInt(paidCents, 10), raw)
	if err != nil {
		return err
	}
	if purchase.state != string(domain.PurchasePending) {
		return tx.Commit(ctx)
	}
	if s.Ledger == nil {
		return errors.New("credit ledger is unavailable")
	}
	snapshot, err := json.Marshal(map[string]any{
		"purchase_id":       purchase.id,
		"amount_idr":        purchase.amountIDR,
		"creem_price_cents": purchase.priceCents,
		"payment_method":    string(domain.PaymentCreem),
		"currency":          domain.PaymentCreem.Currency(),
	})
	if err != nil {
		return err
	}
	if err = s.Ledger.PostPurchaseInTx(ctx, tx, domain.TenantID(purchase.tenantID), domain.CreditMicros(purchase.credits), "purchase:"+purchase.id+":settlement", purchase.id, snapshot); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE purchases SET state='settlement',updated_at=now() WHERE id=$1`, purchase.id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
