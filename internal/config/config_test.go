package config

import (
	"strings"
	"testing"
)

// loadEnvNames lists every environment variable Load reads. Each case
// publishes all of them, so a case never inherits a value from the ambient
// process environment.
var loadEnvNames = []string{
	"CREEM_API_KEY",
	"CREEM_API_URL",
	"CREEM_SUCCESS_URL",
	"CREEM_TOPUP_PRODUCT_ID",
	"CREEM_WEBHOOK_SECRET",
	"DATABASE_URL",
	"DSTACK_ADMIN_TOKEN",
	"DSTACK_CUSTOMER_TOKEN_MODE",
	"DSTACK_ENCRYPTION_KEY",
	"DSTACK_URL",
	"GOOGLE_CLIENT_ID",
	"GOOGLE_CLIENT_SECRET",
	"GOOGLE_REDIRECT_URL",
	"LISTEN_ADDR",
	"MIDTRANS_BASE_URL",
	"MIDTRANS_CLIENT_KEY",
	"MIDTRANS_ENVIRONMENT",
	"MIDTRANS_SERVER_KEY",
	"MIDTRANS_STATUS_URL",
	"PUBLIC_BASE_URL",
	"SESSION_SECRET",
	"TRUSTED_PROXY_CIDRS",
}

// baseEnv is a complete and valid environment for Load. Empty values mean the
// setting is left unset so Load applies its own default.
func baseEnv() map[string]string {
	return map[string]string{
		"CREEM_API_KEY":              "",
		"CREEM_API_URL":              "",
		"CREEM_SUCCESS_URL":          "",
		"CREEM_TOPUP_PRODUCT_ID":     "",
		"CREEM_WEBHOOK_SECRET":       "",
		"DATABASE_URL":               "postgres://billing:billing@localhost:5432/billing",
		"DSTACK_ADMIN_TOKEN":         "dstack-admin-token",
		"DSTACK_CUSTOMER_TOKEN_MODE": "admin_refresh",
		"DSTACK_ENCRYPTION_KEY":      strings.Repeat("k", 32),
		"DSTACK_URL":                 "https://dstack.internal",
		"GOOGLE_CLIENT_ID":           "google-client-id.apps.googleusercontent.com",
		"GOOGLE_CLIENT_SECRET":       "google-client-secret",
		"GOOGLE_REDIRECT_URL":        "https://app.example.com/api/auth/google/callback",
		"LISTEN_ADDR":                "",
		"MIDTRANS_BASE_URL":          "",
		"MIDTRANS_CLIENT_KEY":        "midtrans-client-key",
		"MIDTRANS_ENVIRONMENT":       "",
		"MIDTRANS_SERVER_KEY":        "midtrans-server-key",
		"MIDTRANS_STATUS_URL":        "",
		"PUBLIC_BASE_URL":            "https://app.example.com",
		"SESSION_SECRET":             strings.Repeat("s", 32),
		"TRUSTED_PROXY_CIDRS":        "",
	}
}

// applyEnv publishes the base environment with the overridden settings
// replaced. t.Setenv restores the previous process environment when the test
// ends.
func applyEnv(t *testing.T, overrides map[string]string) {
	t.Helper()
	base := baseEnv()
	for _, name := range loadEnvNames {
		value := base[name]
		if override, ok := overrides[name]; ok {
			value = override
		}
		t.Setenv(name, value)
	}
}

func wantString(t *testing.T, got, want, field string) {
	t.Helper()
	if got != want {
		t.Errorf("%s = %q, want %q", field, got, want)
	}
}

func TestLoadAcceptsCompleteEnvironment(t *testing.T) {
	cases := []struct {
		name      string
		overrides map[string]string
		check     func(t *testing.T, cfg Config)
	}{
		{
			name: "defaults the listen address and the sandbox midtrans endpoints",
			check: func(t *testing.T, cfg Config) {
				wantString(t, cfg.ListenAddr, ":8080", "ListenAddr")
				wantString(t, cfg.MidtransEnvironment, "sandbox", "MidtransEnvironment")
				wantString(t, cfg.MidtransBaseURL, "https://app.sandbox.midtrans.com", "MidtransBaseURL")
				wantString(t, cfg.MidtransStatusURL, "https://api.sandbox.midtrans.com", "MidtransStatusURL")
				wantString(t, cfg.CreemAPIURL, "", "CreemAPIURL")
				wantString(t, cfg.CreemSuccessURL, "", "CreemSuccessURL")
			},
		},
		{
			name: "loads a test creem configuration",
			overrides: map[string]string{
				"CREEM_API_KEY":          "creem_test_key",
				"CREEM_WEBHOOK_SECRET":   "creem-webhook-secret",
				"CREEM_TOPUP_PRODUCT_ID": "prod_123",
				"CREEM_API_URL":          "https://test-api.creem.io",
				"CREEM_SUCCESS_URL":      "https://app.example.com/paid?payment=success",
			},
			check: func(t *testing.T, cfg Config) {
				wantString(t, cfg.CreemAPIKey, "creem_test_key", "CreemAPIKey")
				wantString(t, cfg.CreemWebhookSecret, "creem-webhook-secret", "CreemWebhookSecret")
				wantString(t, cfg.CreemProductID, "prod_123", "CreemProductID")
				wantString(t, cfg.CreemAPIURL, "https://test-api.creem.io", "CreemAPIURL")
				wantString(t, cfg.CreemSuccessURL, "https://app.example.com/paid?payment=success", "CreemSuccessURL")
			},
		},
		{
			name: "defaults creem production endpoints and success url",
			overrides: map[string]string{
				"CREEM_API_KEY":          "creem_live_key",
				"CREEM_WEBHOOK_SECRET":   "creem-webhook-secret",
				"CREEM_TOPUP_PRODUCT_ID": "prod_123",
			},
			check: func(t *testing.T, cfg Config) {
				wantString(t, cfg.CreemAPIURL, "https://api.creem.io", "CreemAPIURL")
				wantString(t, cfg.CreemSuccessURL, "https://app.example.com/dashboard/user/billing?payment=success", "CreemSuccessURL")
			},
		},
		{
			name:      "parses trusted proxy CIDR ranges",
			overrides: map[string]string{"TRUSTED_PROXY_CIDRS": "10.0.0.0/8, 192.0.2.1/32"},
			check: func(t *testing.T, cfg Config) {
				if len(cfg.TrustedProxyCIDRs) != 2 || cfg.TrustedProxyCIDRs[0] != "10.0.0.0/8" || cfg.TrustedProxyCIDRs[1] != "192.0.2.1/32" {
					t.Fatalf("TrustedProxyCIDRs = %v, want both ranges", cfg.TrustedProxyCIDRs)
				}
			},
		},
		{
			name: "carries every configured value into the loaded config",
			check: func(t *testing.T, cfg Config) {
				wantString(t, cfg.DatabaseURL, "postgres://billing:billing@localhost:5432/billing", "DatabaseURL")
				wantString(t, cfg.DStackURL, "https://dstack.internal", "DStackURL")
				wantString(t, cfg.DStackAdminToken, "dstack-admin-token", "DStackAdminToken")
				wantString(t, cfg.DStackTokenMode, "admin_refresh", "DStackTokenMode")
				wantString(t, cfg.MidtransServerKey, "midtrans-server-key", "MidtransServerKey")
				wantString(t, cfg.MidtransClientKey, "midtrans-client-key", "MidtransClientKey")
				wantString(t, cfg.PublicBaseURL, "https://app.example.com", "PublicBaseURL")
				wantString(t, cfg.GoogleClientID, "google-client-id.apps.googleusercontent.com", "GoogleClientID")
				wantString(t, cfg.GoogleClientSecret, "google-client-secret", "GoogleClientSecret")
				wantString(t, cfg.GoogleRedirectURL, "https://app.example.com/api/auth/google/callback", "GoogleRedirectURL")
				if len(cfg.SessionSecret) != 32 {
					t.Errorf("len(SessionSecret) = %d, want 32", len(cfg.SessionSecret))
				}
				if len(cfg.EncryptionKey) != 32 {
					t.Errorf("len(EncryptionKey) = %d, want 32", len(cfg.EncryptionKey))
				}
			},
		},
		{
			name:      "keeps an explicit listen address",
			overrides: map[string]string{"LISTEN_ADDR": ":9090"},
			check: func(t *testing.T, cfg Config) {
				wantString(t, cfg.ListenAddr, ":9090", "ListenAddr")
			},
		},
		{
			name:      "uses the production midtrans endpoints",
			overrides: map[string]string{"MIDTRANS_ENVIRONMENT": "production"},
			check: func(t *testing.T, cfg Config) {
				wantString(t, cfg.MidtransEnvironment, "production", "MidtransEnvironment")
				wantString(t, cfg.MidtransBaseURL, "https://app.midtrans.com", "MidtransBaseURL")
				wantString(t, cfg.MidtransStatusURL, "https://api.midtrans.com", "MidtransStatusURL")
			},
		},
		{
			name: "keeps explicit midtrans endpoints",
			overrides: map[string]string{
				"MIDTRANS_BASE_URL":   "https://payments.example.com",
				"MIDTRANS_STATUS_URL": "https://status.example.com",
			},
			check: func(t *testing.T, cfg Config) {
				wantString(t, cfg.MidtransBaseURL, "https://payments.example.com", "MidtransBaseURL")
				wantString(t, cfg.MidtransStatusURL, "https://status.example.com", "MidtransStatusURL")
				wantString(t, cfg.MidtransEnvironment, "sandbox", "MidtransEnvironment")
			},
		},
		{
			name:      "accepts the postgresql database scheme",
			overrides: map[string]string{"DATABASE_URL": "postgresql://billing@localhost:5432/billing"},
			check: func(t *testing.T, cfg Config) {
				wantString(t, cfg.DatabaseURL, "postgresql://billing@localhost:5432/billing", "DatabaseURL")
			},
		},
		{
			name:      "accepts a session secret longer than the minimum",
			overrides: map[string]string{"SESSION_SECRET": strings.Repeat("s", 64)},
			check: func(t *testing.T, cfg Config) {
				if len(cfg.SessionSecret) != 64 {
					t.Errorf("len(SessionSecret) = %d, want 64", len(cfg.SessionSecret))
				}
			},
		},
		{
			name:      "accepts a dstack url with a path",
			overrides: map[string]string{"DSTACK_URL": "https://dstack.internal/api"},
			check: func(t *testing.T, cfg Config) {
				wantString(t, cfg.DStackURL, "https://dstack.internal/api", "DStackURL")
			},
		},
		{
			name:      "accepts a public base url with a path",
			overrides: map[string]string{"PUBLIC_BASE_URL": "https://app.example.com/billing"},
			check: func(t *testing.T, cfg Config) {
				wantString(t, cfg.PublicBaseURL, "https://app.example.com/billing", "PublicBaseURL")
			},
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			applyEnv(t, test.overrides)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() = %v, want a valid configuration", err)
			}
			test.check(t, cfg)
		})
	}
}

func TestLoadRejectsInvalidEnvironment(t *testing.T) {
	cases := []struct {
		name      string
		overrides map[string]string
		wantError string
	}{
		{
			name:      "dstack customer token mode must be admin_refresh",
			overrides: map[string]string{"DSTACK_CUSTOMER_TOKEN_MODE": "customer"},
			wantError: "DSTACK_CUSTOMER_TOKEN_MODE must be admin_refresh",
		},
		{
			name:      "dstack customer token mode must be set",
			overrides: map[string]string{"DSTACK_CUSTOMER_TOKEN_MODE": ""},
			wantError: "DSTACK_CUSTOMER_TOKEN_MODE must be admin_refresh",
		},
		{
			name:      "trusted proxies must be CIDR ranges",
			overrides: map[string]string{"TRUSTED_PROXY_CIDRS": "10.0.0.1"},
			wantError: "TRUSTED_PROXY_CIDRS must contain only CIDR ranges",
		},
		{
			name:      "database url is required",
			overrides: map[string]string{"DATABASE_URL": ""},
			wantError: "DATABASE_URL is required",
		},
		{
			name:      "session secret is required",
			overrides: map[string]string{"SESSION_SECRET": ""},
			wantError: "SESSION_SECRET is required",
		},
		{
			name:      "dstack encryption key is required",
			overrides: map[string]string{"DSTACK_ENCRYPTION_KEY": ""},
			wantError: "DSTACK_ENCRYPTION_KEY is required",
		},
		{
			name:      "dstack url is required",
			overrides: map[string]string{"DSTACK_URL": ""},
			wantError: "DSTACK_URL is required",
		},
		{
			name:      "dstack admin token is required",
			overrides: map[string]string{"DSTACK_ADMIN_TOKEN": ""},
			wantError: "DSTACK_ADMIN_TOKEN is required",
		},
		{
			name:      "midtrans server key is required",
			overrides: map[string]string{"MIDTRANS_SERVER_KEY": ""},
			wantError: "MIDTRANS_SERVER_KEY is required",
		},
		{
			name:      "midtrans client key is required",
			overrides: map[string]string{"MIDTRANS_CLIENT_KEY": ""},
			wantError: "MIDTRANS_CLIENT_KEY is required",
		},
		{
			name:      "public base url is required",
			overrides: map[string]string{"PUBLIC_BASE_URL": ""},
			wantError: "PUBLIC_BASE_URL is required",
		},
		{
			name:      "google client id is required",
			overrides: map[string]string{"GOOGLE_CLIENT_ID": ""},
			wantError: "GOOGLE_CLIENT_ID is required",
		},
		{
			name:      "google client secret is required",
			overrides: map[string]string{"GOOGLE_CLIENT_SECRET": ""},
			wantError: "GOOGLE_CLIENT_SECRET is required",
		},
		{
			name:      "google redirect url is required",
			overrides: map[string]string{"GOOGLE_REDIRECT_URL": ""},
			wantError: "GOOGLE_REDIRECT_URL is required",
		},
		{
			name:      "session secret must reach the minimum length",
			overrides: map[string]string{"SESSION_SECRET": strings.Repeat("s", 31)},
			wantError: "SESSION_SECRET must contain at least 32 bytes",
		},
		{
			name:      "public base url must use https",
			overrides: map[string]string{"PUBLIC_BASE_URL": "http://app.example.com"},
			wantError: "PUBLIC_BASE_URL must use HTTPS",
		},
		{
			name:      "public base url must be absolute",
			overrides: map[string]string{"PUBLIC_BASE_URL": "https://"},
			wantError: "PUBLIC_BASE_URL must be an absolute HTTPS URL",
		},
		{
			name:      "dstack url must use https",
			overrides: map[string]string{"DSTACK_URL": "http://dstack.internal"},
			wantError: "DSTACK_URL must be an HTTPS URL",
		},
		{
			name:      "dstack url must not carry credentials",
			overrides: map[string]string{"DSTACK_URL": "https://user:pass@dstack.internal"},
			wantError: "DSTACK_URL must be an HTTPS URL",
		},
		{
			name:      "dstack url must be absolute",
			overrides: map[string]string{"DSTACK_URL": "dstack.internal"},
			wantError: "DSTACK_URL must be an HTTPS URL",
		},
		{
			name:      "google redirect url must use https",
			overrides: map[string]string{"GOOGLE_REDIRECT_URL": "http://app.example.com/api/auth/google/callback"},
			wantError: "GOOGLE_REDIRECT_URL must be an HTTPS URL",
		},
		{
			name:      "google redirect url must be absolute",
			overrides: map[string]string{"GOOGLE_REDIRECT_URL": "/api/auth/google/callback"},
			wantError: "GOOGLE_REDIRECT_URL must be an HTTPS URL",
		},
		{
			name:      "google redirect url must not carry credentials",
			overrides: map[string]string{"GOOGLE_REDIRECT_URL": "https://user:pass@app.example.com/callback"},
			wantError: "GOOGLE_REDIRECT_URL must be an HTTPS URL",
		},
		{
			name:      "encryption key must not be shorter than 32 bytes",
			overrides: map[string]string{"DSTACK_ENCRYPTION_KEY": strings.Repeat("k", 31)},
			wantError: "DSTACK_ENCRYPTION_KEY must contain exactly 32 bytes",
		},
		{
			name:      "encryption key must not be longer than 32 bytes",
			overrides: map[string]string{"DSTACK_ENCRYPTION_KEY": strings.Repeat("k", 33)},
			wantError: "DSTACK_ENCRYPTION_KEY must contain exactly 32 bytes",
		},
		{
			name:      "midtrans environment must be sandbox or production",
			overrides: map[string]string{"MIDTRANS_ENVIRONMENT": "staging"},
			wantError: "MIDTRANS_ENVIRONMENT must be sandbox or production",
		},
		{
			name:      "midtrans base url must use https",
			overrides: map[string]string{"MIDTRANS_BASE_URL": "http://payments.example.com"},
			wantError: "MIDTRANS_BASE_URL must be an HTTPS URL",
		},
		{
			name:      "midtrans status url must use https",
			overrides: map[string]string{"MIDTRANS_STATUS_URL": "http://status.example.com"},
			wantError: "MIDTRANS_STATUS_URL must be an HTTPS URL",
		},
		{
			name:      "any creem setting requires an api key",
			overrides: map[string]string{"CREEM_SUCCESS_URL": "https://app.example.com/paid"},
			wantError: "CREEM_API_KEY is required",
		},
		{
			name: "creem webhook secret is required when enabled",
			overrides: map[string]string{
				"CREEM_API_KEY":          "creem_test_key",
				"CREEM_TOPUP_PRODUCT_ID": "prod_123",
				"CREEM_API_URL":          "https://test-api.creem.io",
			},
			wantError: "CREEM_WEBHOOK_SECRET is required",
		},
		{
			name: "creem product id is required when enabled",
			overrides: map[string]string{
				"CREEM_API_KEY":        "creem_test_key",
				"CREEM_WEBHOOK_SECRET": "creem-webhook-secret",
				"CREEM_API_URL":        "https://test-api.creem.io",
			},
			wantError: "CREEM_TOPUP_PRODUCT_ID is required",
		},
		{
			name: "creem api url must use https",
			overrides: map[string]string{
				"CREEM_API_KEY":          "creem_test_key",
				"CREEM_WEBHOOK_SECRET":   "creem-webhook-secret",
				"CREEM_TOPUP_PRODUCT_ID": "prod_123",
				"CREEM_API_URL":          "http://test-api.creem.io",
			},
			wantError: "CREEM_API_URL must be an HTTPS URL",
		},
		{
			name: "creem api url must not carry credentials",
			overrides: map[string]string{
				"CREEM_API_KEY":          "creem_live_key",
				"CREEM_WEBHOOK_SECRET":   "creem-webhook-secret",
				"CREEM_TOPUP_PRODUCT_ID": "prod_123",
				"CREEM_API_URL":          "https://user:pass@api.creem.io",
			},
			wantError: "CREEM_API_URL must be an HTTPS URL",
		},
		{
			name: "creem success url must use https",
			overrides: map[string]string{
				"CREEM_API_KEY":          "creem_live_key",
				"CREEM_WEBHOOK_SECRET":   "creem-webhook-secret",
				"CREEM_TOPUP_PRODUCT_ID": "prod_123",
				"CREEM_SUCCESS_URL":      "http://app.example.com/paid",
			},
			wantError: "CREEM_SUCCESS_URL must be an HTTPS URL",
		},
		{
			name: "creem success url must be absolute",
			overrides: map[string]string{
				"CREEM_API_KEY":          "creem_live_key",
				"CREEM_WEBHOOK_SECRET":   "creem-webhook-secret",
				"CREEM_TOPUP_PRODUCT_ID": "prod_123",
				"CREEM_SUCCESS_URL":      "/dashboard/user/billing",
			},
			wantError: "CREEM_SUCCESS_URL must be an HTTPS URL",
		},
		{
			name: "creem test endpoint requires a test key",
			overrides: map[string]string{
				"CREEM_API_KEY":          "creem_live_key",
				"CREEM_WEBHOOK_SECRET":   "creem-webhook-secret",
				"CREEM_TOPUP_PRODUCT_ID": "prod_123",
				"CREEM_API_URL":          "https://test-api.creem.io",
			},
			wantError: "CREEM_API_KEY must use the creem_test_ prefix for the Creem test API",
		},
		{
			name: "creem production endpoint rejects a test key",
			overrides: map[string]string{
				"CREEM_API_KEY":          "creem_test_key",
				"CREEM_WEBHOOK_SECRET":   "creem-webhook-secret",
				"CREEM_TOPUP_PRODUCT_ID": "prod_123",
			},
			wantError: "CREEM_API_KEY cannot use the creem_test_ prefix with the Creem production API",
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			applyEnv(t, test.overrides)
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("Load() error = %v, want %q", err, test.wantError)
			}
		})
	}
}
