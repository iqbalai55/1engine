package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"billing-backend/internal/apikey"
	"billing-backend/internal/compute"
	"billing-backend/internal/domain"
	"billing-backend/internal/dstack"
	"billing-backend/internal/identity"
	"billing-backend/internal/ledger"
	"billing-backend/internal/payments"
	"billing-backend/internal/pricing"
	"billing-backend/internal/providerdashboard"
	"billing-backend/internal/tenant"
	"github.com/gin-gonic/gin"
)

type Server struct {
	Identity          identityService
	Keys              *apikey.Service
	Ledger            *ledger.Service
	Meter             *compute.Meter
	Tenants           *tenant.Service
	Payments          *payments.Service
	Pricing           *pricing.Service
	ProviderDashboard *providerdashboard.Service
	DStack            *dstack.Proxy
	PaymentServerKey  string
	AdminUsername     string
	AdminPassword     string
	Limiter           *requestLimiter
	TrustedProxies    []string
}

type identityService interface {
	StartGoogle() (string, string, error)
	CompleteGoogle(context.Context, string, string) (identity.Session, error)
	Authenticate(context.Context, string) (string, error)
	IsProvider(context.Context, string) (bool, error)
	Email(context.Context, string) (string, error)
	RevokeSession(context.Context, string) error
}

type rateWindow struct {
	started time.Time
	count   int
}
type requestLimiter struct {
	mu      sync.Mutex
	windows map[string]rateWindow
}

func newRequestLimiter() *requestLimiter {
	return &requestLimiter{windows: make(map[string]rateWindow)}
}
func (l *requestLimiter) Allow(key string, limit int, window time.Duration, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.windows) > 10_000 {
		for key, bucket := range l.windows {
			if now.Sub(bucket.started) > window {
				delete(l.windows, key)
			}
		}
	}
	bucket, ok := l.windows[key]
	if !ok || now.Sub(bucket.started) >= window {
		l.windows[key] = rateWindow{started: now, count: 1}
		return true
	}
	if bucket.count >= limit {
		return false
	}
	bucket.count++
	l.windows[key] = bucket
	return true
}

type principal struct {
	UserID   string
	TenantID domain.TenantID
	Provider bool
	Kind     string
}
type contextKey string

const principalKey contextKey = "principal"

const (
	bearerPrefix      = "Bearer "
	headerContentType = "Content-Type"
)

func (s *Server) Router() *gin.Engine {
	if s.Limiter == nil {
		s.Limiter = newRequestLimiter()
	}
	r := gin.New()
	if err := r.SetTrustedProxies(s.TrustedProxies); err != nil {
		panic(err)
	}
	r.Use(gin.Recovery())
	v1 := r.Group("/v1")
	v1.GET("/auth/google/start", s.rateLimit("google-start", 60, time.Minute), s.googleStart)
	v1.POST("/auth/google/callback", s.rateLimit("google-callback", 30, time.Minute), s.googleCallback)
	v1.POST("/logout", s.logout)
	v1.GET("/health", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"status": "ok"}) })
	portal := v1.Group("")
	portal.Use(s.authenticate(false))
	portal.GET("/me", s.me)
	portal.POST("/offers", s.offers)
	portal.GET("/me/credits", s.credits)
	portal.GET("/me/usage", s.usage)
	portal.GET("/me/purchases", s.purchaseList)
	portal.POST("/api-keys", s.rateLimit("key-issue", 10, time.Hour), s.issueKey)
	portal.GET("/api-keys", s.listKeys)
	portal.POST("/api-keys/:id/rotate", s.rateLimit("key-issue", 10, time.Hour), s.rotateKey)
	portal.DELETE("/api-keys/:id", s.revokeKey)
	customer := v1.Group("", s.authenticateCustomer(), s.rateLimitBy("customer", 300, time.Minute, tenantKey))
	customer.GET("/ssh-keys", s.listSSHKeys)
	customer.POST("/ssh-keys", s.rateLimitBy("ssh-key", 20, time.Hour, tenantKey), s.addSSHKey)
	customer.DELETE("/ssh-keys/:id", s.deleteSSHKey)
	customer.GET("/runs/:name/ssh", s.runSSH)
	portal.POST("/credit-purchases", s.rateLimitBy("purchase", 10, time.Hour, tenantKey), s.createPurchase)
	provider := v1.Group("/provider", s.rateLimit("provider", 120, time.Minute), s.providerAuth(), s.providerOnly())
	provider.GET("/tenants", s.providerTenants)
	provider.GET("/dashboard", s.providerDashboardSnapshot)
	provider.GET("/customers", s.providerDashboardCustomers)
	provider.GET("/billing", s.providerDashboardBilling)
	provider.PATCH("/tenants/:id/markup", s.setMarkup)
	provider.GET("/ledger", s.providerLedger)
	provider.GET("/price", s.getPrice)
	provider.PUT("/price", s.setPrice)
	v1.POST("/payments/midtrans/notification", s.notification)
	v1.POST("/payments/creem/notification", s.creemNotification)
	proxyAPI := v1.Group("/api", s.authenticateCustomer(), s.rateLimitBy("proxy", 300, time.Minute, tenantKey))
	proxyAPI.Any("/*path", s.proxyDStack)
	return r
}

func (s *Server) rateLimit(action string, limit int, window time.Duration) gin.HandlerFunc {
	return s.rateLimitBy(action, limit, window, func(c *gin.Context) string { return c.ClientIP() })
}

func tenantKey(c *gin.Context) string {
	return string(mustPrincipal(c).TenantID)
}

func (s *Server) rateLimitBy(action string, limit int, window time.Duration, subject func(*gin.Context) string) gin.HandlerFunc {
	return func(c *gin.Context) {
		key := action + ":" + subject(c)
		if !s.Limiter.Allow(key, limit, window, time.Now()) {
			c.Header("Retry-After", strconv.Itoa(int(window.Seconds())))
			respondError(c, http.StatusTooManyRequests, errors.New("too many requests"))
			c.Abort()
			return
		}
		// mutator-disable-next-line statement/remove
		c.Next()
	}
}

func respondError(c *gin.Context, status int, err error) { c.JSON(status, gin.H{"error": err.Error()}) }
func decode(c *gin.Context, out any) error {
	dec := json.NewDecoder(io.LimitReader(c.Request.Body, 1<<20))
	dec.DisallowUnknownFields()
	return dec.Decode(out)
}

func (s *Server) googleStart(c *gin.Context) {
	authorizationURL, state, err := s.Identity.StartGoogle()
	if err != nil {
		respondError(c, http.StatusServiceUnavailable, errors.New("google sign-in is unavailable"))
		return
	}
	c.JSON(http.StatusOK, gin.H{"authorization_url": authorizationURL, "state": state})
}

func (s *Server) googleCallback(c *gin.Context) {
	var req struct {
		Code  string `json:"code"`
		State string `json:"state"`
	}
	if err := decode(c, &req); err != nil {
		respondError(c, 400, errors.New("invalid request body"))
		return
	}
	session, err := s.Identity.CompleteGoogle(c, req.Code, req.State)
	if err != nil {
		log.Printf("google sign-in failed: %v", err)
		respondError(c, http.StatusUnauthorized, errors.New("google sign-in failed"))
		return
	}
	c.JSON(http.StatusOK, gin.H{"token": session.Token, "expires_at": session.ExpiresAt})
}

func (s *Server) logout(c *gin.Context) {
	auth := strings.TrimSpace(strings.TrimPrefix(c.GetHeader("Authorization"), bearerPrefix))
	if auth == "" {
		c.Status(http.StatusNoContent)
		return
	}
	if err := s.Identity.RevokeSession(c, auth); err != nil {
		respondError(c, 500, errors.New("could not revoke session"))
		return
	}
	c.Status(http.StatusNoContent)
}
func (s *Server) authenticate(apiOnly bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		auth := c.GetHeader("Authorization")
		if !strings.HasPrefix(auth, bearerPrefix) {
			respondError(c, http.StatusUnauthorized, errors.New("authentication required"))
			c.Abort()
			return
		}
		token := strings.TrimSpace(strings.TrimPrefix(auth, bearerPrefix))
		var p principal
		if apiOnly {
			tenantID, err := s.Keys.Authenticate(c, token)
			if err != nil {
				respondError(c, http.StatusUnauthorized, errors.New("invalid API key"))
				c.Abort()
				return
			}
			p = principal{TenantID: domain.TenantID(tenantID), Kind: "api"}
		} else {
			userID, err := s.Identity.Authenticate(c, token)
			if err != nil {
				respondError(c, http.StatusUnauthorized, errors.New("invalid portal session"))
				c.Abort()
				return
			}
			provider, _ := s.Identity.IsProvider(c, userID)
			tenantID, err := s.Tenants.FindByOwner(c, domain.UserID(userID))
			if err != nil {
				if provider {
					p = principal{UserID: userID, Provider: true, Kind: "portal"}
					c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), principalKey, p))
					c.Next()
					return
				}
				respondError(c, http.StatusForbidden, errors.New("verified tenant required"))
				c.Abort()
				return
			}
			p = principal{UserID: userID, TenantID: tenantID, Provider: provider, Kind: "portal"}
		}
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), principalKey, p))
		c.Next()
	}
}

// authenticateCustomer accepts either a portal session or a customer API key.
// The signed-in dashboard and automation both reach compute through it.
func (s *Server) authenticateCustomer() gin.HandlerFunc {
	return func(c *gin.Context) {
		auth := c.GetHeader("Authorization")
		if !strings.HasPrefix(auth, bearerPrefix) {
			respondError(c, http.StatusUnauthorized, errors.New("authentication required"))
			c.Abort()
			return
		}
		token := strings.TrimSpace(strings.TrimPrefix(auth, bearerPrefix))
		if tenantID, err := s.Keys.Authenticate(c, token); err == nil {
			p := principal{TenantID: domain.TenantID(tenantID), Kind: "api"}
			c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), principalKey, p))
			c.Next()
			return
		}
		userID, err := s.Identity.Authenticate(c, token)
		if err != nil {
			respondError(c, http.StatusUnauthorized, errors.New("invalid credential"))
			c.Abort()
			return
		}
		tenantID, err := s.Tenants.FindByOwner(c, domain.UserID(userID))
		if err != nil {
			respondError(c, http.StatusForbidden, errors.New("verified tenant required"))
			c.Abort()
			return
		}
		provider, _ := s.Identity.IsProvider(c, userID)
		p := principal{UserID: userID, TenantID: tenantID, Provider: provider, Kind: "portal"}
		c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), principalKey, p))
		c.Next()
	}
}

// providerAuth accepts either the shared admin credential or a signed-in
// provider portal session. The admin branch lets the console run without a
// Google account.
func (s *Server) providerAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if username, password, ok := c.Request.BasicAuth(); ok {
			if !s.adminCredentialsMatch(username, password) {
				c.Header("WWW-Authenticate", `Basic realm="1Inference provider"`)
				respondError(c, http.StatusUnauthorized, errors.New("invalid admin credentials"))
				c.Abort()
				return
			}
			p := principal{UserID: username, Provider: true, Kind: "admin"}
			c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), principalKey, p))
			c.Next()
			return
		}
		s.authenticate(false)(c)
	}
}

func (s *Server) adminCredentialsMatch(username, password string) bool {
	if s.AdminUsername == "" || s.AdminPassword == "" {
		return false
	}
	usernameMatches := constantTimeEqual(username, s.AdminUsername)
	passwordMatches := constantTimeEqual(password, s.AdminPassword)
	return usernameMatches && passwordMatches
}

func constantTimeEqual(a, b string) bool {
	left := sha256.Sum256([]byte(a))
	right := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(left[:], right[:]) == 1
}

func (s *Server) providerOnly() gin.HandlerFunc {
	return func(c *gin.Context) {
		p := mustPrincipal(c)
		if !p.Provider {
			respondError(c, 403, errors.New("provider access required"))
			c.Abort()
			return
		}
		c.Next()
	}
}
func mustPrincipal(c *gin.Context) principal {
	return c.Request.Context().Value(principalKey).(principal)
}
func (s *Server) me(c *gin.Context) {
	p := mustPrincipal(c)
	if p.TenantID == "" {
		respondError(c, http.StatusForbidden, errors.New("provider account has no customer tenant"))
		return
	}
	email, _ := s.Identity.Email(c, p.UserID)
	t, err := s.Tenants.Get(c, p.TenantID)
	if err != nil {
		respondError(c, 500, err)
		return
	}
	c.JSON(200, gin.H{"user_id": p.UserID, "email": email, "tenant_id": p.TenantID, "tenant_state": t.State, "project": t.DStack.Project})
}
func (s *Server) offers(c *gin.Context) {
	var req struct {
		GPUCount    int     `json:"gpu_count"`
		MinMemoryGB float64 `json:"min_memory_gb"`
	}
	if err := decode(c, &req); err != nil {
		respondError(c, http.StatusBadRequest, errors.New("invalid request body"))
		return
	}
	if req.GPUCount == 0 {
		req.GPUCount = 1
	}
	p := mustPrincipal(c)
	if p.TenantID == "" {
		respondError(c, http.StatusForbidden, errors.New("provider account has no customer tenant"))
		return
	}
	binding, err := s.Tenants.Get(c, p.TenantID)
	if err != nil {
		respondError(c, http.StatusForbidden, domain.ErrTenantUnavailable)
		return
	}
	offers, err := s.DStack.Offers(c, p.TenantID, binding.DStack, req.GPUCount, req.MinMemoryGB)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, domain.ErrTenantUnavailable) {
			status = http.StatusServiceUnavailable
		}
		respondError(c, status, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"offers": offers, "count": len(offers)})
}

func (s *Server) credits(c *gin.Context) {
	p := mustPrincipal(c)
	if p.TenantID == "" {
		respondError(c, http.StatusForbidden, errors.New("provider account has no customer tenant"))
		return
	}
	balance, err := s.Ledger.Balance(c, p.TenantID)
	if err != nil {
		respondError(c, 500, err)
		return
	}
	c.JSON(200, gin.H{"balance_micros": balance, "credits": float64(balance) / 1e6})
}
func (s *Server) usage(c *gin.Context) {
	p := mustPrincipal(c)
	if p.TenantID == "" {
		respondError(c, http.StatusForbidden, errors.New("provider account has no customer tenant"))
		return
	}
	records, err := s.Meter.ListUsage(c, p.TenantID, 500)
	if err != nil {
		respondError(c, 500, err)
		return
	}
	c.JSON(200, records)
}

func (s *Server) issueKey(c *gin.Context) {
	var req struct {
		Name string `json:"name"`
	}
	if err := decode(c, &req); err != nil {
		respondError(c, 400, errors.New("invalid request body"))
		return
	}
	p := mustPrincipal(c)
	if p.TenantID == "" {
		respondError(c, http.StatusForbidden, errors.New("provider account has no customer tenant"))
		return
	}
	id, plain, err := s.Keys.Issue(c, apikey.TenantID(p.TenantID), req.Name)
	if err != nil {
		respondError(c, 400, err)
		return
	}
	c.JSON(201, gin.H{"id": id, "name": req.Name, "key": plain})
}
func (s *Server) rotateKey(c *gin.Context) {
	var req struct {
		Name string `json:"name"`
	}
	if err := decode(c, &req); err != nil {
		respondError(c, 400, errors.New("invalid request body"))
		return
	}
	p := mustPrincipal(c)
	if p.TenantID == "" {
		respondError(c, http.StatusForbidden, errors.New("provider account has no customer tenant"))
		return
	}
	id, plain, err := s.Keys.Rotate(c, apikey.TenantID(p.TenantID), apikey.KeyID(c.Param("id")), req.Name)
	if err != nil {
		respondError(c, 400, err)
		return
	}
	c.JSON(201, gin.H{"id": id, "name": req.Name, "key": plain})
}
func (s *Server) revokeKey(c *gin.Context) {
	p := mustPrincipal(c)
	if p.TenantID == "" {
		respondError(c, http.StatusForbidden, errors.New("provider account has no customer tenant"))
		return
	}
	if err := s.Keys.Revoke(c, apikey.TenantID(p.TenantID), apikey.KeyID(c.Param("id"))); err != nil {
		respondError(c, 404, err)
		return
	}
	c.Status(204)
}
func (s *Server) listKeys(c *gin.Context) {
	p := mustPrincipal(c)
	if p.TenantID == "" {
		respondError(c, http.StatusForbidden, errors.New("provider account has no customer tenant"))
		return
	}
	keys, err := s.Keys.List(c, apikey.TenantID(p.TenantID))
	if err != nil {
		respondError(c, 500, err)
		return
	}
	c.JSON(200, keys)
}

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func jsonHeaders() http.Header {
	return http.Header{headerContentType: []string{"application/json"}}
}

func validSSHPublicKey(key string) bool {
	key = strings.TrimSpace(key)
	if key == "" || len(key) > 16_384 || strings.ContainsAny(key, "\r\n") {
		return false
	}
	fields := strings.Fields(key)
	if len(fields) < 2 {
		return false
	}
	if fields[0] == "ssh-ed25519" || fields[0] == "ssh-rsa" || strings.HasPrefix(fields[0], "ecdsa-sha2-") || strings.HasPrefix(fields[0], "sk-") {
		return true
	}
	return false
}

func (s *Server) customerBinding(c *gin.Context) (domain.TenantID, domain.DStackBinding, bool) {
	p := mustPrincipal(c)
	if p.TenantID == "" {
		respondError(c, http.StatusForbidden, errors.New("provider account has no customer tenant"))
		return "", domain.DStackBinding{}, false
	}
	binding, err := s.Tenants.Get(c, p.TenantID)
	if err != nil {
		respondError(c, http.StatusForbidden, domain.ErrTenantUnavailable)
		return "", domain.DStackBinding{}, false
	}
	return p.TenantID, binding.DStack, true
}

func respondProxyError(c *gin.Context, err error) {
	status := http.StatusForbidden
	if errors.Is(err, domain.ErrInsufficientCredits) || errors.Is(err, domain.ErrPriceUnverified) {
		status = http.StatusPaymentRequired
	}
	if errors.Is(err, domain.ErrTenantUnavailable) {
		status = http.StatusServiceUnavailable
	}
	respondError(c, status, err)
}

func writeProxyResponse(c *gin.Context, response dstack.SafeResponse) {
	for key, values := range response.Headers {
		for _, value := range values {
			c.Header(key, value)
		}
	}
	c.Status(response.Status)
	_, _ = c.Writer.Write(response.Body)
}

func (s *Server) listSSHKeys(c *gin.Context) {
	tenantID, binding, ok := s.customerBinding(c)
	if !ok {
		return
	}
	response, err := s.DStack.Execute(c, tenantID, binding, dstack.Operation{
		Method:  http.MethodPost,
		Path:    "/api/users/public_keys/list",
		Headers: jsonHeaders(),
		Body:    []byte(`{}`),
	})
	if err != nil {
		respondProxyError(c, err)
		return
	}
	writeProxyResponse(c, response)
}

func (s *Server) addSSHKey(c *gin.Context) {
	var req struct {
		Name string `json:"name"`
		Key  string `json:"key"`
	}
	if err := decode(c, &req); err != nil {
		respondError(c, http.StatusBadRequest, errors.New("invalid request body"))
		return
	}
	name := strings.TrimSpace(req.Name)
	if !validSSHPublicKey(req.Key) {
		respondError(c, http.StatusBadRequest, errors.New("invalid SSH public key"))
		return
	}
	if len(name) > 64 || strings.ContainsAny(name, "\r\n") {
		respondError(c, http.StatusBadRequest, errors.New("invalid SSH key name"))
		return
	}
	body, err := json.Marshal(map[string]string{"key": strings.TrimSpace(req.Key), "name": name})
	if err != nil {
		respondError(c, http.StatusBadRequest, errors.New("invalid SSH public key"))
		return
	}
	tenantID, binding, ok := s.customerBinding(c)
	if !ok {
		return
	}
	response, err := s.DStack.Execute(c, tenantID, binding, dstack.Operation{
		Method:  http.MethodPost,
		Path:    "/api/users/public_keys/add",
		Headers: jsonHeaders(),
		Body:    body,
	})
	if err != nil {
		respondProxyError(c, err)
		return
	}
	writeProxyResponse(c, response)
}

func (s *Server) deleteSSHKey(c *gin.Context) {
	id := strings.TrimSpace(c.Param("id"))
	if !uuidPattern.MatchString(id) {
		respondError(c, http.StatusBadRequest, errors.New("invalid SSH key id"))
		return
	}
	body, err := json.Marshal(map[string]any{"ids": []string{id}})
	if err != nil {
		respondError(c, http.StatusBadRequest, errors.New("invalid SSH key id"))
		return
	}
	tenantID, binding, ok := s.customerBinding(c)
	if !ok {
		return
	}
	response, err := s.DStack.Execute(c, tenantID, binding, dstack.Operation{
		Method:  http.MethodPost,
		Path:    "/api/users/public_keys/delete",
		Headers: jsonHeaders(),
		Body:    body,
	})
	if err != nil {
		respondProxyError(c, err)
		return
	}
	writeProxyResponse(c, response)
}

func (s *Server) runSSH(c *gin.Context) {
	name := strings.TrimSpace(c.Param("name"))
	if name == "" || len(name) > 200 || strings.ContainsAny(name, "/\\") {
		respondError(c, http.StatusBadRequest, errors.New("invalid run name"))
		return
	}
	tenantID, binding, ok := s.customerBinding(c)
	if !ok {
		return
	}
	body, err := json.Marshal(map[string]string{"run_name": name})
	if err != nil {
		respondError(c, http.StatusBadRequest, errors.New("invalid run name"))
		return
	}
	response, err := s.DStack.Execute(c, tenantID, binding, dstack.Operation{
		Method:  http.MethodPost,
		Path:    "/api/runs/get",
		Headers: jsonHeaders(),
		Body:    body,
	})
	if err != nil {
		respondProxyError(c, err)
		return
	}
	if response.Status != http.StatusOK {
		writeProxyResponse(c, response)
		return
	}
	connections, err := dstack.ProxiedSSHConnections(response.Body)
	if err != nil {
		respondError(c, http.StatusBadGateway, errors.New("invalid compute response"))
		return
	}
	if len(connections) == 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "SSH is not available for this run", "run_name": name})
		return
	}
	c.JSON(http.StatusOK, gin.H{"run_name": name, "connections": connections})
}

func (s *Server) createPurchase(c *gin.Context) {
	var req struct {
		Package       domain.PackageSize `json:"package_credits"`
		AmountIDR     domain.IDR         `json:"amount_idr"`
		PaymentMethod string             `json:"payment_method"`
	}
	if err := decode(c, &req); err != nil {
		respondError(c, 400, errors.New("invalid request body"))
		return
	}
	p := mustPrincipal(c)
	if p.TenantID == "" {
		respondError(c, http.StatusForbidden, errors.New("provider account has no customer tenant"))
		return
	}
	if req.Package != 0 && req.AmountIDR != 0 {
		respondError(c, http.StatusBadRequest, errors.New("provide either package_credits or amount_idr"))
		return
	}
	method := domain.PaymentMethod(req.PaymentMethod)
	if req.PaymentMethod == "" {
		method = domain.PaymentMidtrans
	}
	var purchase payments.PurchaseView
	var err error
	if req.AmountIDR != 0 {
		purchase, err = s.Payments.CreateCustomWithMethod(c, p.TenantID, req.AmountIDR, method)
	} else {
		purchase, err = s.Payments.CreateWithMethod(c, p.TenantID, req.Package, method)
	}
	if err != nil {
		switch {
		case errors.Is(err, payments.ErrUnsupportedPaymentMethod), errors.Is(err, domain.ErrInvalidPackage), errors.Is(err, domain.ErrInvalidAmount):
			respondError(c, http.StatusBadRequest, err)
		case errors.Is(err, payments.ErrPaymentNotConfigured):
			respondError(c, http.StatusServiceUnavailable, err)
		default:
			respondError(c, http.StatusBadGateway, errors.New("payment checkout failed"))
		}
		return
	}
	c.JSON(201, purchase)
}
func (s *Server) purchaseList(c *gin.Context) {
	p := mustPrincipal(c)
	if p.TenantID == "" {
		respondError(c, http.StatusForbidden, errors.New("provider account has no customer tenant"))
		return
	}
	list, err := s.Payments.ListPurchases(c, p.TenantID, 200)
	if err != nil {
		respondError(c, 500, err)
		return
	}
	c.JSON(200, list)
}

func (s *Server) notification(c *gin.Context) {
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 1<<20))
	if err != nil {
		respondError(c, 400, errors.New("invalid notification"))
		return
	}
	if err := s.Payments.ObserveNotification(c, raw, s.PaymentServerKey); err != nil {
		respondError(c, 400, err)
		return
	}
	c.JSON(200, gin.H{"status": "ok"})
}

func (s *Server) creemNotification(c *gin.Context) {
	if s.Payments == nil {
		respondError(c, http.StatusServiceUnavailable, errors.New("payments are unavailable"))
		return
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 1<<20))
	if err != nil {
		respondError(c, http.StatusBadRequest, errors.New("invalid notification"))
		return
	}
	if err = s.Payments.ObserveCreemNotification(c, raw, c.GetHeader("creem-signature")); err != nil {
		switch {
		case errors.Is(err, payments.ErrCreemInvalidSignature):
			respondError(c, http.StatusUnauthorized, err)
		case errors.Is(err, payments.ErrCreemInvalidPayload),
			errors.Is(err, payments.ErrCreemPaymentNotCompleted),
			errors.Is(err, payments.ErrCreemCheckoutMismatch),
			errors.Is(err, payments.ErrCreemCurrencyMismatch),
			errors.Is(err, payments.ErrCreemAmountMismatch):
			respondError(c, http.StatusBadRequest, err)
		case errors.Is(err, payments.ErrCreemPurchaseNotFound):
			respondError(c, http.StatusNotFound, err)
		default:
			respondError(c, http.StatusInternalServerError, errors.New("could not process Creem notification"))
		}
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func (s *Server) proxyDStack(c *gin.Context) {
	p := mustPrincipal(c)
	binding, err := s.Tenants.Get(c, p.TenantID)
	if err != nil {
		respondError(c, 403, domain.ErrTenantUnavailable)
		return
	}
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, 4<<20))
	if err != nil {
		respondError(c, 400, errors.New("invalid request body"))
		return
	}
	path := c.Param("path")
	if strings.HasPrefix(c.Request.URL.Path, "/v1/api/") {
		path = "/api" + path
	}
	headers := make(http.Header)
	headers.Set(headerContentType, c.GetHeader(headerContentType))
	op := dstack.Operation{Method: c.Request.Method, Path: path, Query: c.Request.URL.Query(), Body: body, Headers: headers, IdempotencyKey: c.GetHeader("Idempotency-Key")}
	response, err := s.DStack.Execute(c, p.TenantID, binding.DStack, op)
	if err != nil {
		respondProxyError(c, err)
		return
	}
	writeProxyResponse(c, response)
}

func (s *Server) providerTenants(c *gin.Context) {
	tenants, err := s.Tenants.List(c)
	if err != nil {
		respondError(c, 500, err)
		return
	}
	c.JSON(200, tenants)
}

func (s *Server) providerDashboardSnapshot(c *gin.Context) {
	limit, err := dashboardLimit(c)
	if err != nil {
		respondError(c, http.StatusBadRequest, err)
		return
	}
	if s.ProviderDashboard == nil {
		respondError(c, http.StatusServiceUnavailable, errors.New("provider dashboard is unavailable"))
		return
	}
	result, err := s.ProviderDashboard.Snapshot(c, limit)
	if err != nil {
		respondError(c, http.StatusInternalServerError, errors.New("could not load provider dashboard"))
		return
	}
	c.JSON(http.StatusOK, result)
}

func (s *Server) providerDashboardCustomers(c *gin.Context) {
	limit, err := dashboardLimit(c)
	if err != nil {
		respondError(c, http.StatusBadRequest, err)
		return
	}
	if s.ProviderDashboard == nil {
		respondError(c, http.StatusServiceUnavailable, errors.New("provider dashboard is unavailable"))
		return
	}
	result, err := s.ProviderDashboard.Customers(c, limit, c.Query("cursor"), c.Query("q"))
	if errors.Is(err, providerdashboard.ErrInvalidCursor) || errors.Is(err, providerdashboard.ErrInvalidQuery) {
		respondError(c, http.StatusBadRequest, err)
		return
	}
	if err != nil {
		respondError(c, http.StatusInternalServerError, errors.New("could not load provider customers"))
		return
	}
	c.JSON(http.StatusOK, result)
}

func (s *Server) providerDashboardBilling(c *gin.Context) {
	limit, err := dashboardLimit(c)
	if err != nil {
		respondError(c, http.StatusBadRequest, err)
		return
	}
	if s.ProviderDashboard == nil {
		respondError(c, http.StatusServiceUnavailable, errors.New("provider dashboard is unavailable"))
		return
	}
	result, err := s.ProviderDashboard.Billing(c, limit, c.Query("cursor"))
	if errors.Is(err, providerdashboard.ErrInvalidCursor) || errors.Is(err, providerdashboard.ErrInvalidQuery) {
		respondError(c, http.StatusBadRequest, err)
		return
	}
	if err != nil {
		respondError(c, http.StatusInternalServerError, errors.New("could not load provider billing"))
		return
	}
	c.JSON(http.StatusOK, result)
}

func dashboardLimit(c *gin.Context) (int, error) {
	value := c.Query("limit")
	if value == "" {
		return 0, nil
	}
	limit, err := strconv.Atoi(value)
	if err != nil || limit < 1 || limit > 50 {
		return 0, fmt.Errorf("%w: limit must be between 1 and 50", providerdashboard.ErrInvalidQuery)
	}
	return limit, nil
}

func (s *Server) setMarkup(c *gin.Context) {
	var req struct {
		MarkupBPS domain.MarkupBPS `json:"markup_bps"`
	}
	if err := decode(c, &req); err != nil {
		respondError(c, 400, errors.New("invalid request body"))
		return
	}
	exists, err := s.Tenants.Exists(c, domain.TenantID(c.Param("id")))
	if err != nil || !exists {
		respondError(c, 404, errors.New("tenant not found"))
		return
	}
	if err := s.Tenants.SetMarkup(c, domain.TenantID(c.Param("id")), req.MarkupBPS); err != nil {
		respondError(c, 400, err)
		return
	}
	c.Status(204)
}
func (s *Server) providerLedger(c *gin.Context) {
	tenantID := c.Query("tenant_id")
	if tenantID == "" {
		respondError(c, 400, errors.New("tenant_id is required"))
		return
	}
	entries, err := s.Ledger.ListEntries(c, tenantID, 500)
	if err != nil {
		respondError(c, 500, err)
		return
	}
	c.JSON(200, entries)
}
func (s *Server) getPrice(c *gin.Context) {
	price, err := s.Pricing.Current(c, "default")
	if err != nil {
		respondError(c, 404, err)
		return
	}
	c.JSON(200, gin.H{"hourly_usd_nano": price.HourlyUSD, "verified": price.Verified, "version": price.Version})
}
func (s *Server) setPrice(c *gin.Context) {
	var req struct {
		HourlyUSDNano int64  `json:"hourly_usd_nano"`
		Version       string `json:"version"`
		Verified      bool   `json:"verified"`
	}
	if err := decode(c, &req); err != nil || req.HourlyUSDNano <= 0 || req.Version == "" || req.HourlyUSDNano > math.MaxInt64/2 {
		respondError(c, 400, errors.New("price, version, and verification state are required"))
		return
	}
	if len(req.Version) > 200 {
		respondError(c, 400, errors.New("price version is too long"))
		return
	}
	p := mustPrincipal(c)
	err := s.Pricing.Set(c, "default", domain.USDNano(req.HourlyUSDNano), req.Verified, req.Version, p.UserID)
	if err != nil {
		respondError(c, 500, err)
		return
	}
	c.Status(204)
}
