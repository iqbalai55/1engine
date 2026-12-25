package store_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"billing-backend/internal/domain"
	"billing-backend/internal/identity"
	"billing-backend/internal/ledger"
	"billing-backend/internal/payments"
	"billing-backend/internal/pricing"
	"billing-backend/internal/store"
	tenancy "billing-backend/internal/tenant"
)

type failingAccountOpener struct{}

func (failingAccountOpener) OpenAccount(context.Context, store.Querier, domain.TenantID) error {
	return errors.New("forced account opening failure")
}

type staticGoogle struct{ account identity.GoogleIdentity }

func (staticGoogle) AuthURL(string) string { return "https://accounts.google.com/o/oauth2/v2/auth" }

func (g staticGoogle) Exchange(context.Context, string) (identity.GoogleIdentity, error) {
	return g.account, nil
}

func TestConcurrentIdempotentLedgerPosting(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is unset")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var user, tenant string
	nonce, _, err := identity.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Pool.QueryRow(ctx, `INSERT INTO users(email,password_hash,email_verified_at) VALUES($1,'test',now()) RETURNING id`, fmt.Sprintf("integration-%d-%s@example.test", os.Getpid(), nonce)).Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err := db.Pool.QueryRow(ctx, `INSERT INTO tenants(owner_user_id,dstack_username,dstack_project,state) VALUES($1,$2,$3,'ready') RETURNING id`, user, "integration-user-"+user, "integration-project-"+user).Scan(&tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO credit_accounts(tenant_id) VALUES($1)`, tenant); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.Pool.Exec(ctx, `DELETE FROM payment_observations WHERE purchase_id IN (SELECT id FROM purchases WHERE tenant_id=$1)`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM purchases WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM compute_reservations WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM api_keys WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM usage_records WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM dstack_events WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM usage_cursors WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM dstack_runs WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM dstack_observations WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM dstack_poll_cursors WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM tenant_dstack_credentials WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM credit_entries WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM credit_accounts WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM tenants WHERE id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM users WHERE id=$1`, user)
	}()
	priceService := &pricing.Service{DB: db.Pool}
	service := ledger.Service{DB: db.Pool, Prices: priceService, Admission: &tenancy.Service{DB: db.Pool}}
	const workers = 20
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := service.Post(ctx, ledger.Posting{Tenant: domain.TenantID(tenant), Delta: 1_000_000, Kind: domain.EntryPurchase, IdempotencyKey: "test-purchase", Source: "test-order"})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	balance, err := service.Balance(ctx, domain.TenantID(tenant))
	if err != nil {
		t.Fatal(err)
	}
	if balance != 1_000_000 {
		t.Fatalf("balance after concurrent duplicate grants = %d, want 1000000", balance)
	}
	var entries int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM credit_entries WHERE tenant_id=$1 AND idempotency_key='test-purchase'`, tenant).Scan(&entries); err != nil {
		t.Fatal(err)
	}
	if entries != 1 {
		t.Fatalf("ledger entries = %d, want 1", entries)
	}
	if err := service.ReconcileBalance(ctx, domain.TenantID(tenant)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO dstack_instance_prices(price_key,hourly_usd_nano,rate_unit,verified,version) VALUES('integration-reserve',500000000,'instance_hour',true,'test-v1')`); err != nil {
		t.Fatal(err)
	}
	defer db.Pool.Exec(ctx, `DELETE FROM dstack_instance_prices WHERE price_key='integration-reserve'`)
	hash := sha256.Sum256([]byte("start-one"))
	reservation, err := service.Reserve(ctx, domain.TenantID(tenant), "integration-reserve", "start-one", hash[:], time.Hour)
	if err != nil || reservation.Admission.Reserved != 550_000 {
		t.Fatalf("first reservation = %+v, %v", reservation, err)
	}
	if _, err := service.Reserve(ctx, domain.TenantID(tenant), "integration-reserve", "start-one", hash[:], time.Hour); err == nil {
		t.Fatal("identical in-flight start was admitted twice")
	}
	secondHash := sha256.Sum256([]byte("start-two"))
	if _, err := service.Reserve(ctx, domain.TenantID(tenant), "integration-reserve", "start-two", secondHash[:], time.Hour); err == nil {
		t.Fatal("second start ignored the outstanding reservation")
	}
	if err := service.CompleteReservation(ctx, domain.TenantID(tenant), "start-one", 201, []byte(`{"run":"run-1"}`)); err != nil {
		t.Fatal(err)
	}
	replay, err := service.Reserve(ctx, domain.TenantID(tenant), "integration-reserve", "start-one", hash[:], time.Hour)
	if err != nil || !replay.Replayed || replay.ResponseStatus != 201 || string(replay.ResponseBody) != `{"run":"run-1"}` {
		t.Fatalf("completed start replay = %+v, %v", replay, err)
	}
	if err := service.ReleaseReservation(ctx, domain.TenantID(tenant), "start-one"); err != nil {
		t.Fatal(err)
	}
	var purchaseID string
	if err := db.Pool.QueryRow(ctx, `INSERT INTO purchases(tenant_id,package_size,credit_micros,amount_idr,order_id,snap_redirect_url) VALUES($1,10,10000000,180000,$2,'pending') RETURNING id`, tenant, "integration-"+nonce).Scan(&purchaseID); err != nil {
		t.Fatal(err)
	}
	paymentService := payments.Service{DB: db.Pool, Ledger: &service}
	if err := paymentService.ApplyStatus(ctx, "integration-"+nonce, "settlement", "transaction-1"); err != nil {
		t.Fatal(err)
	}
	if err := paymentService.ApplyStatus(ctx, "integration-"+nonce, "settlement", "transaction-1"); err != nil {
		t.Fatal(err)
	}
	var purchaseEntries int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM credit_entries WHERE tenant_id=$1 AND source=$2`, tenant, purchaseID).Scan(&purchaseEntries); err != nil {
		t.Fatal(err)
	}
	if purchaseEntries != 1 {
		t.Fatalf("settlement produced %d ledger entries, want one", purchaseEntries)
	}
	if err := paymentService.ApplyRefund(ctx, "integration-"+nonce, "90000", "transaction-1"); err != nil {
		t.Fatal(err)
	}
	if err := paymentService.ApplyRefund(ctx, "integration-"+nonce, "90000", "transaction-1"); err != nil {
		t.Fatal(err)
	}
	var balanceAfterRefund domain.CreditMicros
	if err := db.Pool.QueryRow(ctx, `SELECT balance_micros FROM credit_accounts WHERE tenant_id=$1`, tenant).Scan(&balanceAfterRefund); err != nil {
		t.Fatal(err)
	}
	if balanceAfterRefund != 6_000_000 {
		t.Fatalf("balance after duplicate half-refund = %d, want 6000000", balanceAfterRefund)
	}
}

func TestGoogleSignInCreatesTenantAndCreditAccountAtomically(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is unset")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	nonce, _, err := identity.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	email := fmt.Sprintf("google-%d-%s@example.test", os.Getpid(), nonce)
	subject := "google-subject-" + nonce
	defer func() {
		_, _ = db.Pool.Exec(ctx, `DELETE FROM portal_sessions WHERE user_id IN (SELECT id FROM users WHERE email=$1)`, email)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM credit_accounts WHERE tenant_id IN (SELECT id FROM tenants WHERE owner_user_id IN (SELECT id FROM users WHERE email=$1))`, email)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM tenants WHERE owner_user_id IN (SELECT id FROM users WHERE email=$1)`, email)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM users WHERE email=$1`, email)
	}()
	service := identity.Service{
		DB:            db.Pool,
		Google:        staticGoogle{account: identity.GoogleIdentity{Subject: subject, Email: email}},
		Tenants:       &tenancy.Service{DB: db.Pool},
		Accounts:      &ledger.Service{DB: db.Pool},
		SessionSecret: []byte("0123456789abcdef0123456789abcdef"),
		SessionTTL:    time.Hour,
	}
	_, state, err := service.StartGoogle()
	if err != nil {
		t.Fatal(err)
	}
	session, err := service.CompleteGoogle(ctx, "authorization-code", state)
	if err != nil {
		t.Fatal(err)
	}
	if session.Token == "" || session.UserID == "" {
		t.Fatal("google sign-in returned an incomplete session")
	}
	var userID string
	if err := db.Pool.QueryRow(ctx, `SELECT id FROM users WHERE google_subject=$1`, subject).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if userID != session.UserID {
		t.Fatalf("session user = %q, stored user = %q", session.UserID, userID)
	}
	var tenantID string
	var tenantState string
	if err := db.Pool.QueryRow(ctx, `SELECT id,state FROM tenants WHERE owner_user_id=$1`, userID).Scan(&tenantID, &tenantState); err != nil {
		t.Fatal(err)
	}
	if tenantState != "provisioning" {
		t.Fatalf("signed-in tenant state = %q, want provisioning", tenantState)
	}
	var accountsCount int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM credit_accounts WHERE tenant_id=$1`, tenantID).Scan(&accountsCount); err != nil {
		t.Fatal(err)
	}
	if accountsCount != 1 {
		t.Fatalf("signed-in account count = %d, want one", accountsCount)
	}
}

func TestGoogleSignInRollsBackUserAndTenantWhenCreditAccountOpeningFails(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is unset")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	nonce, _, err := identity.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	email := fmt.Sprintf("google-rollback-%d-%s@example.test", os.Getpid(), nonce)
	subject := "google-rollback-subject-" + nonce
	defer func() {
		_, _ = db.Pool.Exec(ctx, `DELETE FROM users WHERE email=$1`, email)
	}()
	service := identity.Service{
		DB:            db.Pool,
		Google:        staticGoogle{account: identity.GoogleIdentity{Subject: subject, Email: email}},
		Tenants:       &tenancy.Service{DB: db.Pool},
		Accounts:      failingAccountOpener{},
		SessionSecret: []byte("0123456789abcdef0123456789abcdef"),
		SessionTTL:    time.Hour,
	}
	_, state, err := service.StartGoogle()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.CompleteGoogle(ctx, "authorization-code", state); err == nil {
		t.Fatal("sign-in succeeded after credit account opening failed")
	}
	var userCount int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE google_subject=$1`, subject).Scan(&userCount); err != nil {
		t.Fatal(err)
	}
	if userCount != 0 {
		t.Fatalf("failed sign-in left %d users", userCount)
	}
}

func TestCreemWebhookSettlesCustomAmountIdempotently(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is unset")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	nonce, _, err := identity.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	var user, tenant string
	if err := db.Pool.QueryRow(ctx, `INSERT INTO users(email,password_hash,email_verified_at) VALUES($1,'test',now()) RETURNING id`, fmt.Sprintf("creem-custom-integration-%d-%s@example.test", os.Getpid(), nonce)).Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err := db.Pool.QueryRow(ctx, `INSERT INTO tenants(owner_user_id,dstack_username,dstack_project,state) VALUES($1,$2,$3,'ready') RETURNING id`, user, "creem-custom-integration-user-"+user, "creem-custom-integration-project-"+user).Scan(&tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO credit_accounts(tenant_id) VALUES($1)`, tenant); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.Pool.Exec(ctx, `DELETE FROM payment_observations WHERE purchase_id IN (SELECT id FROM purchases WHERE tenant_id=$1)`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM purchases WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM credit_entries WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM credit_accounts WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM tenants WHERE id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM users WHERE id=$1`, user)
	}()
	orderID := "integration-creem-custom-" + nonce
	checkoutID := "ch_integration_custom_" + nonce
	var purchaseID string
	if err := db.Pool.QueryRow(ctx, `INSERT INTO purchases(tenant_id,package_size,credit_micros,amount_idr,order_id,snap_redirect_url,payment_method,creem_price_cents,creem_checkout_id) VALUES($1,0,1111111,20000,$2,'pending','creem',111,$3) RETURNING id`, tenant, orderID, checkoutID).Scan(&purchaseID); err != nil {
		t.Fatal(err)
	}
	ledgerService := ledger.Service{DB: db.Pool}
	const secret = "integration-creem-secret"
	paymentService := payments.Service{
		DB:     db.Pool,
		Ledger: &ledgerService,
		Creem:  payments.CreemClient{Config: payments.CreemConfig{WebhookSecret: secret}},
	}
	raw, err := json.Marshal(map[string]any{
		"eventType": "checkout.completed",
		"object": map[string]any{
			"id":         checkoutID,
			"status":     "completed",
			"request_id": purchaseID,
			"metadata":   map[string]any{"purchase_id": purchaseID, "order_id": orderID},
			"order":      map[string]any{"status": "paid", "currency": "USD", "amount": 111},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(raw)
	signature := hex.EncodeToString(mac.Sum(nil))
	for i := 0; i < 2; i++ {
		if err := paymentService.ObserveCreemNotification(ctx, raw, signature); err != nil {
			t.Fatalf("Creem custom notification %d failed: %v", i+1, err)
		}
	}
	var balance domain.CreditMicros
	if err := db.Pool.QueryRow(ctx, `SELECT balance_micros FROM credit_accounts WHERE tenant_id=$1`, tenant).Scan(&balance); err != nil {
		t.Fatal(err)
	}
	if balance != 1_111_111 {
		t.Fatalf("balance after duplicate custom Creem settlement = %d, want 1111111", balance)
	}
	var entries, observations int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM credit_entries WHERE tenant_id=$1 AND source=$2`, tenant, purchaseID).Scan(&entries); err != nil {
		t.Fatal(err)
	}
	if entries != 1 {
		t.Fatalf("custom Creem settlement produced %d ledger entries, want one", entries)
	}
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM payment_observations WHERE purchase_id=$1 AND source='creem'`, purchaseID).Scan(&observations); err != nil {
		t.Fatal(err)
	}
	if observations != 1 {
		t.Fatalf("custom Creem settlement produced %d observations, want one", observations)
	}
	var state string
	if err := db.Pool.QueryRow(ctx, `SELECT state FROM purchases WHERE id=$1`, purchaseID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "settlement" {
		t.Fatalf("custom Creem purchase state = %q, want settlement", state)
	}
}

func TestCreemWebhookSettlesPurchaseIdempotently(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is unset")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	nonce, _, err := identity.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	var user, tenant string
	if err := db.Pool.QueryRow(ctx, `INSERT INTO users(email,password_hash,email_verified_at) VALUES($1,'test',now()) RETURNING id`, fmt.Sprintf("creem-integration-%d-%s@example.test", os.Getpid(), nonce)).Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err := db.Pool.QueryRow(ctx, `INSERT INTO tenants(owner_user_id,dstack_username,dstack_project,state) VALUES($1,$2,$3,'ready') RETURNING id`, user, "creem-integration-user-"+user, "creem-integration-project-"+user).Scan(&tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `INSERT INTO credit_accounts(tenant_id) VALUES($1)`, tenant); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.Pool.Exec(ctx, `DELETE FROM payment_observations WHERE purchase_id IN (SELECT id FROM purchases WHERE tenant_id=$1)`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM purchases WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM credit_entries WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM credit_accounts WHERE tenant_id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM tenants WHERE id=$1`, tenant)
		_, _ = db.Pool.Exec(ctx, `DELETE FROM users WHERE id=$1`, user)
	}()
	orderID := "integration-creem-" + nonce
	checkoutID := "ch_integration_" + nonce
	var purchaseID string
	if err := db.Pool.QueryRow(ctx, `INSERT INTO purchases(tenant_id,package_size,credit_micros,amount_idr,order_id,snap_redirect_url,payment_method,creem_price_cents,creem_checkout_id) VALUES($1,10,10000000,180000,$2,'pending','creem',1000,$3) RETURNING id`, tenant, orderID, checkoutID).Scan(&purchaseID); err != nil {
		t.Fatal(err)
	}
	ledgerService := ledger.Service{DB: db.Pool}
	const secret = "integration-creem-secret"
	paymentService := payments.Service{
		DB:     db.Pool,
		Ledger: &ledgerService,
		Creem:  payments.CreemClient{Config: payments.CreemConfig{WebhookSecret: secret}},
	}
	raw, err := json.Marshal(map[string]any{
		"eventType": "checkout.completed",
		"object": map[string]any{
			"id":         checkoutID,
			"status":     "completed",
			"request_id": purchaseID,
			"metadata":   map[string]any{"purchase_id": purchaseID, "order_id": orderID},
			"order":      map[string]any{"status": "paid", "currency": "USD", "amount": 1000},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(raw)
	signature := hex.EncodeToString(mac.Sum(nil))
	for i := 0; i < 2; i++ {
		if err := paymentService.ObserveCreemNotification(ctx, raw, signature); err != nil {
			t.Fatalf("Creem notification %d failed: %v", i+1, err)
		}
	}
	var balance domain.CreditMicros
	if err := db.Pool.QueryRow(ctx, `SELECT balance_micros FROM credit_accounts WHERE tenant_id=$1`, tenant).Scan(&balance); err != nil {
		t.Fatal(err)
	}
	if balance != 10_000_000 {
		t.Fatalf("balance after duplicate Creem settlement = %d, want 10000000", balance)
	}
	var entries, observations int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM credit_entries WHERE tenant_id=$1 AND source=$2`, tenant, purchaseID).Scan(&entries); err != nil {
		t.Fatal(err)
	}
	if entries != 1 {
		t.Fatalf("Creem settlement produced %d ledger entries, want one", entries)
	}
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM payment_observations WHERE purchase_id=$1 AND source='creem'`, purchaseID).Scan(&observations); err != nil {
		t.Fatal(err)
	}
	if observations != 1 {
		t.Fatalf("Creem settlement produced %d observations, want one", observations)
	}
	var state string
	if err := db.Pool.QueryRow(ctx, `SELECT state FROM purchases WHERE id=$1`, purchaseID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "settlement" {
		t.Fatalf("Creem purchase state = %q, want settlement", state)
	}
}
