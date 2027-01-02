package auth

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func init() {
	gin.SetMode(gin.TestMode)
}

// fakeJWT builds a syntactically valid JWT (header.payload.fakesig) without
// a real cryptographic signature.  It is only suitable for tests that exercise
// the session-cookie or no-auth paths, where signature verification is skipped.
func fakeJWT(claims map[string]any) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	payload, _ := json.Marshal(claims)
	payloadB64 := base64.RawURLEncoding.EncodeToString(payload)
	return header + "." + payloadB64 + ".fakesig"
}

// newTestStore returns a SessionStore with a short max-age suitable for tests.
func newTestStore() *SessionStore {
	return NewSessionStore("sid", 1*time.Hour)
}

// noopLogger returns a no-op zap.SugaredLogger for test use.
func noopLogger() *zap.SugaredLogger {
	return zap.NewNop().Sugar()
}

// ---------------------------------------------------------------------------
// Middleware tests
// ---------------------------------------------------------------------------

func TestMiddleware_SessionCookie(t *testing.T) {
	store := newTestStore()
	logger := noopLogger()

	// Create a fake access token with known claims.
	token := fakeJWT(map[string]any{
		"user_name": "alice",
		"scope":     []string{"uaa.read", "cpi.admin"},
		"origin":    "ldap",
		"user_id":   "u-001",
		"zid":       "zone-x",
	})

	cookie := store.Create(&SessionData{
		AccessToken:  token,
		RefreshToken: "rt",
		TokenExpiry:  time.Now().Add(1 * time.Hour),
	})

	// Build a test request with the session cookie.
	w := httptest.NewRecorder()
	c, router := gin.CreateTestContext(w)
	_ = router

	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	req.AddCookie(&http.Cookie{Name: store.CookieName(), Value: cookie})
	c.Request = req

	mw := Middleware(store, nil, logger)
	mw(c)

	// Middleware should not abort.
	assert.False(t, c.IsAborted(), "middleware should not abort for valid session cookie")

	// Verify context keys.
	userName, exists := c.Get("user_name")
	require.True(t, exists, "user_name should be set")
	assert.Equal(t, "alice", userName)

	scope, exists := c.Get("scope")
	require.True(t, exists, "scope should be set")
	assert.Equal(t, []string{"uaa.read", "cpi.admin"}, scope)

	origin, exists := c.Get("origin")
	require.True(t, exists, "origin should be set")
	assert.Equal(t, "ldap", origin)

	at, exists := c.Get("access_token")
	require.True(t, exists, "access_token should be set")
	assert.Equal(t, token, at)

	_, exists = c.Get("uaa_claim")
	require.True(t, exists, "uaa_claim should be set")
}

func TestMiddleware_ExpiredSessionToken(t *testing.T) {
	store := newTestStore()
	logger := noopLogger()

	token := fakeJWT(map[string]any{"user_name": "alice"})
	cookie := store.Create(&SessionData{
		AccessToken: token,
		TokenExpiry: time.Now().Add(-1 * time.Minute),
	})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	req.AddCookie(&http.Cookie{Name: store.CookieName(), Value: cookie})
	c.Request = req

	Middleware(store, nil, logger)(c)

	assert.True(t, c.IsAborted())
	assert.Equal(t, http.StatusUnauthorized, w.Code)
	_, stillExists := store.Get(cookie)
	assert.False(t, stillExists, "expired session should be evicted")
}

func TestMiddleware_NoAuth(t *testing.T) {
	store := newTestStore()
	logger := noopLogger()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)

	mw := Middleware(store, nil, logger)
	mw(c)

	assert.True(t, c.IsAborted(), "middleware should abort when no auth provided")
	assert.Equal(t, http.StatusUnauthorized, w.Code)

	var body map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "authentication required", body["message"])
}

func TestMiddleware_InvalidSessionCookie(t *testing.T) {
	store := newTestStore()
	logger := noopLogger()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	// Use a tampered / unknown cookie value.
	req.AddCookie(&http.Cookie{Name: store.CookieName(), Value: "invalid.cookie.value"})
	c.Request = req

	mw := Middleware(store, nil, logger)
	mw(c)

	assert.True(t, c.IsAborted())
	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestMiddleware_BearerNilValidatorFailsClosed(t *testing.T) {
	store := newTestStore()
	logger := noopLogger()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	req.Header.Set("Authorization", "Bearer some.jwt.token")
	c.Request = req

	Middleware(store, nil, logger)(c)

	assert.True(t, c.IsAborted())
	assert.Equal(t, http.StatusUnauthorized, w.Code)
	var body map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "invalid token", body["message"])
}

func TestMiddleware_BearerValidAndCaseInsensitivePrefix(t *testing.T) {
	fx := newTestFixture(t)
	store := newTestStore()
	logger := noopLogger()

	tok := fx.mintValidToken(t, nil)

	for _, prefix := range []string{"Bearer ", "bearer ", "BEARER "} {
		router := gin.New()
		var gotUser string
		var gotToken string
		router.GET("/api/v1/test", Middleware(store, fx.validator, logger), func(c *gin.Context) {
			u, _ := c.Get("user_name")
			gotUser, _ = u.(string)
			raw, _ := c.Get("access_token")
			gotToken, _ = raw.(string)
			c.Status(http.StatusOK)
		})

		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
		req.Header.Set("Authorization", prefix+tok)
		router.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code, "prefix %q should succeed", prefix)
		assert.Equal(t, "alice", gotUser)
		assert.Equal(t, tok, gotToken)
	}
}

func TestMiddleware_BearerExpiredReturns401(t *testing.T) {
	fx := newTestFixture(t)
	store := newTestStore()
	logger := noopLogger()

	tok := fx.mintValidToken(t, func(c *UaaClaims) {
		c.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-5 * time.Minute))
	})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/test", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	c.Request = req

	Middleware(store, fx.validator, logger)(c)

	assert.True(t, c.IsAborted())
	assert.Equal(t, http.StatusUnauthorized, w.Code)
	var body map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "token has expired", body["message"])
}

func TestMiddleware_BearerForgedAttackerJKUReturns401WithoutLeakingDetails(t *testing.T) {
	fx := newTestFixture(t)
	store := newTestStore()
	logger := noopLogger()

	attackerKey, attackerSrv, attackerHits := newAttackerServer(t, "evil-kid")
	forged := signRS256(t, attackerKey, map[string]any{
		"alg": "RS256",
		"kid": "evil-kid",
		"jku": attackerSrv.URL + "/jwks.json",
	}, fx.validClaims())

	router := gin.New()
	router.DELETE("/api/v1/deliveryRequest/:id",
		Middleware(store, fx.validator, logger),
		RequireScope(testXSAppName)("DeliveryRequest.Write"),
		func(c *gin.Context) { c.Status(http.StatusNoContent) },
	)

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/deliveryRequest/42", nil)
	req.Header.Set("Authorization", "Bearer "+forged)
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Equal(t, int32(0), attackerHits.Load(), "middleware must NEVER fetch attacker JWKS")

	var body map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "invalid token", body["message"], "must not leak internal validation error details")
}

// ---------------------------------------------------------------------------
// RequireScope tests
// ---------------------------------------------------------------------------

func TestRequireScope_ExactXSAppNamePrefix(t *testing.T) {
	mw := RequireScope("delivery-orchestrator!t12345")("CpiTenant.Manage")

	t.Run("allows exact matching app scope", func(t *testing.T) {
		router := gin.New()
		router.GET("/protected", func(c *gin.Context) {
			c.Set("uaa_claim", UaaClaims{
				UserName: "admin",
				Scope:    []string{"delivery-orchestrator!t12345.CpiTenant.Manage"},
			})
		}, mw, func(c *gin.Context) { c.Status(http.StatusOK) })

		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/protected", nil))
		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("rejects same-suffix scope belonging to another application", func(t *testing.T) {
		router := gin.New()
		router.GET("/protected", func(c *gin.Context) {
			c.Set("uaa_claim", UaaClaims{
				UserName: "other-app-admin",
				Scope: []string{
					"delivery-orchestrator!t12345.CpiTenant.Read",
					"other-app!t12345.CpiTenant.Manage",
				},
			})
		}, mw, func(c *gin.Context) { c.Status(http.StatusOK) })

		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/protected", nil))
		assert.Equal(t, http.StatusForbidden, w.Code)
	})

	t.Run("rejects when xsAppName prefix is empty", func(t *testing.T) {
		emptyMw := RequireScope("")("CpiTenant.Manage")
		router := gin.New()
		router.GET("/protected", func(c *gin.Context) {
			c.Set("uaa_claim", UaaClaims{Scope: []string{".CpiTenant.Manage"}})
		}, emptyMw, func(c *gin.Context) { c.Status(http.StatusOK) })

		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/protected", nil))
		assert.Equal(t, http.StatusForbidden, w.Code)
	})
}

// ---------------------------------------------------------------------------
// SessionMiddleware tests
// ---------------------------------------------------------------------------

func TestSessionMiddleware_ValidSession(t *testing.T) {
	store := newTestStore()
	logger := noopLogger()

	token := fakeJWT(map[string]any{
		"user_name": "bob",
		"scope":     []string{"uaa.read"},
		"origin":    "sap.default",
	})
	cookie := store.Create(&SessionData{
		AccessToken: token,
		TokenExpiry: time.Now().Add(1 * time.Hour),
	})

	// Use a real router so that gin manages the handler chain and c.Next() works.
	nextCalled := false
	var capturedCtx *gin.Context

	router := gin.New()
	router.GET("/dashboard", SessionMiddleware(store, "/auth/login", logger), func(c *gin.Context) {
		nextCalled = true
		capturedCtx = c
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	req.AddCookie(&http.Cookie{Name: store.CookieName(), Value: cookie})
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code, "middleware should not abort for valid session")
	assert.True(t, nextCalled, "next handler should be called")

	require.NotNil(t, capturedCtx)
	userName, _ := capturedCtx.Get("user_name")
	assert.Equal(t, "bob", userName)

	at, _ := capturedCtx.Get("access_token")
	assert.Equal(t, token, at)
}

func TestSessionMiddleware_NoSession(t *testing.T) {
	store := newTestStore()
	logger := noopLogger()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/dashboard", nil)

	mw := SessionMiddleware(store, "/auth/login", logger)
	mw(c)

	assert.True(t, c.IsAborted(), "middleware should abort when no session")
	assert.Equal(t, http.StatusFound, w.Code)

	location := w.Header().Get("Location")
	assert.Contains(t, location, "/auth/login", "should redirect to login path")
	assert.Contains(t, location, "redirect=", "should include redirect param")
	assert.Contains(t, location, "%2Fdashboard", "redirect param should encode the original path")
}

func TestSessionMiddleware_InvalidCookie(t *testing.T) {
	store := newTestStore()
	logger := noopLogger()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	req.AddCookie(&http.Cookie{Name: store.CookieName(), Value: "tampered.value"})
	c.Request = req

	mw := SessionMiddleware(store, "/auth/login", logger)
	mw(c)

	assert.True(t, c.IsAborted())
	assert.Equal(t, http.StatusFound, w.Code)
}

func TestSessionMiddleware_ExpiredTokenRedirectsToLogin(t *testing.T) {
	store := newTestStore()
	logger := noopLogger()

	cookie := store.Create(&SessionData{
		AccessToken: fakeJWT(map[string]any{"user_name": "bob"}),
		TokenExpiry: time.Now().Add(-1 * time.Minute),
	})

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	req.AddCookie(&http.Cookie{Name: store.CookieName(), Value: cookie})
	c.Request = req

	SessionMiddleware(store, "/auth/login", logger)(c)

	assert.True(t, c.IsAborted())
	assert.Equal(t, http.StatusFound, w.Code)
	assert.Contains(t, w.Header().Get("Location"), "/auth/login")
	_, stillExists := store.Get(cookie)
	assert.False(t, stillExists)
}

// ---------------------------------------------------------------------------
// parseClaimsFromToken unit tests
// ---------------------------------------------------------------------------

func TestParseClaimsFromToken_Valid(t *testing.T) {
	token := fakeJWT(map[string]any{
		"user_name": "charlie",
		"scope":     []string{"cpi.deploy"},
		"origin":    "ldap",
		"user_id":   "u-999",
		"zid":       "zone-y",
	})

	claims, err := parseClaimsFromToken(token)
	require.NoError(t, err)
	assert.Equal(t, "charlie", claims.UserName)
	assert.Equal(t, []string{"cpi.deploy"}, claims.Scope)
	assert.Equal(t, "ldap", claims.Origin)
	assert.Equal(t, "u-999", claims.UserID)
	assert.Equal(t, "zone-y", claims.ZoneID)
}

func TestParseClaimsFromToken_InvalidFormat(t *testing.T) {
	_, err := parseClaimsFromToken("not.a.valid.jwt.parts")
	assert.Error(t, err)

	_, err = parseClaimsFromToken("onlytwoparts")
	assert.Error(t, err)
}

func TestParseClaimsFromToken_BadBase64(t *testing.T) {
	_, err := parseClaimsFromToken("header.!!!invaldb64!!!.sig")
	assert.Error(t, err)
}
