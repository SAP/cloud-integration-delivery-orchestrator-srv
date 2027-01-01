package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/lestrrat-go/jwx/jwk"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testUaaDomain = "authentication.example.com"
	testAuthURL   = "https://tenant.authentication.example.com"
	testXSAppName = "delivery-orchestrator!t12345"
	testClientID  = "sb-delivery-orchestrator!t12345"
	testZoneID    = "11111111-2222-3333-4444-555555555555"
	testIssuer    = testAuthURL + "/oauth/token"
	testKeyID     = "key-id-1"
)

type validatorTestFixture struct {
	key        *rsa.PrivateKey
	jwksServer *httptest.Server
	httpClient *http.Client
	cfg        *XsuaaConfig
	validator  *TokenValidator

	mu       sync.RWMutex
	keys     map[string]*rsa.PublicKey
	failNext bool
	redirect string
	hits     atomic.Int32
}

type testFixtureConfig struct {
	refreshInterval time.Duration
	leeway          time.Duration
}

func newTestFixture(t *testing.T, configure ...func(*testFixtureConfig)) *validatorTestFixture {
	t.Helper()

	fc := testFixtureConfig{
		refreshInterval: defaultJWKSRefreshInterval,
		leeway:          defaultClockSkewLeeway,
	}
	for _, fn := range configure {
		if fn != nil {
			fn(&fc)
		}
	}

	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	fx := &validatorTestFixture{
		key:  privKey,
		keys: map[string]*rsa.PublicKey{testKeyID: &privKey.PublicKey},
	}

	fx.jwksServer = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fx.hits.Add(1)
		fx.mu.RLock()
		fail := fx.failNext
		redir := fx.redirect
		keysCopy := make(map[string]*rsa.PublicKey, len(fx.keys))
		maps.Copy(keysCopy, fx.keys)
		fx.mu.RUnlock()

		if redir != "" {
			http.Redirect(w, r, redir, http.StatusFound)
			return
		}
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		set := jwk.NewSet()
		for kid, pub := range keysCopy {
			k, kErr := jwk.New(pub)
			require.NoError(t, kErr)
			require.NoError(t, k.Set(jwk.KeyIDKey, kid))
			require.NoError(t, k.Set(jwk.AlgorithmKey, "RS256"))
			require.NoError(t, k.Set(jwk.KeyUsageKey, "sig"))
			set.Add(k)
		}
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(set))
	}))
	t.Cleanup(fx.jwksServer.Close)

	// Route test HTTPS requests for testAuthURL to the local TLS test server
	// without relaxing production https/hostname validation.
	addr := fx.jwksServer.Listener.Addr().String()
	fx.httpClient = &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: noRedirect,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, addr)
			},
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // test-only self-signed httptest cert
		},
	}

	fx.cfg = &XsuaaConfig{
		ClientID:        testClientID,
		ClientSecret:    "secret",
		AuthURL:         testAuthURL,
		UaaDomain:       testUaaDomain,
		XSAppName:       testXSAppName,
		ZoneID:          testZoneID,
		TenantMode:      "dedicated",
		VerificationKey: encodePKIXPublicKeyPEM(t, &privKey.PublicKey),
	}

	v, err := buildTokenValidator(fx.cfg)
	require.NoError(t, err)
	v.leeway = fc.leeway
	v.startAutoRefresh(t.Context(), fx.httpClient, fc.refreshInterval)
	fx.validator = v
	return fx
}

func (fx *validatorTestFixture) validClaims() *UaaClaims {
	return &UaaClaims{
		UserName: "alice",
		UserID:   "user-001",
		Origin:   "ldap",
		ZoneID:   testZoneID,
		Scope: []string{
			testXSAppName + ".CpiTenant.Read",
			testXSAppName + ".DeliveryRequest.Write",
		},
		AuthorizedParty: testClientID,
		ClientID:        testClientID,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    testIssuer,
			Subject:   "user-001",
			Audience:  jwt.ClaimStrings{testXSAppName, "uaa"},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(1 * time.Hour)),
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-1 * time.Minute)),
		},
	}
}

func (fx *validatorTestFixture) mintValidToken(t *testing.T, mutate func(*UaaClaims)) string {
	t.Helper()
	claims := fx.validClaims()
	if mutate != nil {
		mutate(claims)
	}
	return signRS256(t, fx.key, map[string]any{
		"alg": "RS256",
		"typ": "JWT",
		"kid": testKeyID,
		"jku": testAuthURL + "/token_keys",
	}, claims)
}

func signRS256(t *testing.T, key *rsa.PrivateKey, header map[string]any, claims jwt.Claims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	maps.Copy(tok.Header, header)
	signed, err := tok.SignedString(key)
	require.NoError(t, err)
	return signed
}

func encodePKIXPublicKeyPEM(t *testing.T, pub *rsa.PublicKey) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(pub)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// newAttackerServer spins up an attacker-controlled JWKS server hosting the
// attacker's own RSA public key and counts any incoming requests.
func newAttackerServer(t *testing.T, kid string) (*rsa.PrivateKey, *httptest.Server, *atomic.Int32) {
	t.Helper()
	attackerKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		k, kErr := jwk.New(&attackerKey.PublicKey)
		require.NoError(t, kErr)
		require.NoError(t, k.Set(jwk.KeyIDKey, kid))
		set := jwk.NewSet()
		set.Add(k)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(set)
	}))
	t.Cleanup(srv.Close)
	return attackerKey, srv, &hits
}

// ---------------------------------------------------------------------------
// Vulnerability PoC regression tests
// ---------------------------------------------------------------------------

func TestTokenValidator_BlocksAttackerJKUForgeAndSSRF(t *testing.T) {
	fx := newTestFixture(t)
	attackerKey, attackerSrv, attackerHits := newAttackerServer(t, "attacker-kid")

	forged := signRS256(t, attackerKey, map[string]any{
		"alg": "RS256",
		"kid": "attacker-kid",
		"jku": attackerSrv.URL + "/jwks.json",
	}, fx.validClaims())

	_, err := fx.validator.validateToken(context.Background(), forged)
	require.Error(t, err)
	assert.Equal(t, int32(0), attackerHits.Load(), "validator must NEVER contact attacker JKU")
	assert.Equal(t, int32(0), fx.hits.Load(), "untrusted JKU should fail before JWKS fetch")
}

func TestTokenValidator_TrustedDomainDifferentSubdomainJKUStillUsesPinnedJWKS(t *testing.T) {
	fx := newTestFixture(t)
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	// Syntactically valid JKU on trusted uaadomain (different subdomain) passes validateJKU,
	// yet key lookup MUST still use the pinned bound JWKS and reject the foreign signature.
	forged := signRS256(t, otherKey, map[string]any{
		"alg": "RS256",
		"kid": testKeyID,
		"jku": "https://other-tenant." + testUaaDomain + "/token_keys",
	}, fx.validClaims())

	_, err = fx.validator.validateToken(context.Background(), forged)
	require.Error(t, err)
	assert.Equal(t, int32(1), fx.hits.Load(), "must verify against pinned JWKS endpoint")
}

func TestTokenValidator_JKUBypassVariantsRejected(t *testing.T) {
	fx := newTestFixture(t)

	badJKUs := []struct {
		name string
		jku  any
	}{
		{"attacker domain", "https://attacker.example/token_keys"},
		{"suffix spoofing", "https://authentication.example.com.attacker.example/token_keys"},
		{"multi-label subdomain", "https://evil.sub.authentication.example.com/token_keys"},
		{"userinfo trick", "https://tenant.authentication.example.com@attacker.example/token_keys"},
		{"plain http", "http://tenant.authentication.example.com/token_keys"},
		{"wrong path", "https://tenant.authentication.example.com/jwks.json"},
		{"query string", "https://tenant.authentication.example.com/token_keys?foo=bar"},
		{"fragment", "https://tenant.authentication.example.com/token_keys#frag"},
		{"non-standard port", "https://tenant.authentication.example.com:8443/token_keys"},
		{"percent encoded", "https://tenant.authentication.example.com/%74oken_keys"},
		{"control char", "https://tenant.authentication.example.com/token_keys\n"},
		{"non-string header", 12345},
	}

	for _, tc := range badJKUs {
		t.Run(tc.name, func(t *testing.T) {
			tok := signRS256(t, fx.key, map[string]any{
				"alg": "RS256",
				"kid": testKeyID,
				"jku": tc.jku,
			}, fx.validClaims())

			_, err := fx.validator.validateToken(context.Background(), tok)
			require.Error(t, err, "jku %v must be rejected", tc.jku)
		})
	}
}

func TestTokenValidator_AcceptsValidTokenWithAndWithoutJKU(t *testing.T) {
	fx := newTestFixture(t)

	t.Run("standard XSUAA token with subdomain jku", func(t *testing.T) {
		tok := fx.mintValidToken(t, nil)
		claims, err := fx.validator.validateToken(context.Background(), tok)
		require.NoError(t, err)
		assert.Equal(t, "alice", claims.UserName)
		assert.Equal(t, testZoneID, claims.ZoneID)
	})

	t.Run("valid token with bare uaadomain jku", func(t *testing.T) {
		tok := signRS256(t, fx.key, map[string]any{
			"alg": "RS256",
			"kid": testKeyID,
			"jku": "https://" + testUaaDomain + "/token_keys",
		}, fx.validClaims())
		_, err := fx.validator.validateToken(context.Background(), tok)
		require.NoError(t, err)
	})

	t.Run("valid token omitting jku still verifies via pinned JWKS", func(t *testing.T) {
		tok := signRS256(t, fx.key, map[string]any{
			"alg": "RS256",
			"kid": testKeyID,
		}, fx.validClaims())
		_, err := fx.validator.validateToken(context.Background(), tok)
		require.NoError(t, err)
	})
}

// ---------------------------------------------------------------------------
// Algorithm & signature restrictions
// ---------------------------------------------------------------------------

func TestTokenValidator_AlgorithmRestrictions(t *testing.T) {
	fx := newTestFixture(t)

	t.Run("rejects alg=none", func(t *testing.T) {
		tok := jwt.NewWithClaims(jwt.SigningMethodNone, fx.validClaims())
		tok.Header["kid"] = testKeyID
		signed, err := tok.SignedString(jwt.UnsafeAllowNoneSignatureType)
		require.NoError(t, err)

		_, err = fx.validator.validateToken(context.Background(), signed)
		require.Error(t, err)
	})

	t.Run("rejects HS256 algorithm confusion using RSA public key PEM", func(t *testing.T) {
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, fx.validClaims())
		tok.Header["kid"] = testKeyID
		signed, err := tok.SignedString([]byte(fx.cfg.VerificationKey))
		require.NoError(t, err)

		_, err = fx.validator.validateToken(context.Background(), signed)
		require.Error(t, err)
	})

	t.Run("rejects RS384", func(t *testing.T) {
		tok := jwt.NewWithClaims(jwt.SigningMethodRS384, fx.validClaims())
		tok.Header["kid"] = testKeyID
		signed, err := tok.SignedString(fx.key)
		require.NoError(t, err)

		_, err = fx.validator.validateToken(context.Background(), signed)
		require.Error(t, err)
	})

	t.Run("rejects RS256 signed with wrong private key", func(t *testing.T) {
		otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
		require.NoError(t, err)
		tok := signRS256(t, otherKey, map[string]any{
			"alg": "RS256",
			"kid": testKeyID,
			"jku": testAuthURL + "/token_keys",
		}, fx.validClaims())

		_, err = fx.validator.validateToken(context.Background(), tok)
		require.Error(t, err)
	})

	t.Run("rejects missing kid", func(t *testing.T) {
		tok := signRS256(t, fx.key, map[string]any{
			"alg": "RS256",
			"jku": testAuthURL + "/token_keys",
		}, fx.validClaims())
		_, err := fx.validator.validateToken(context.Background(), tok)
		require.Error(t, err)
	})
}

// ---------------------------------------------------------------------------
// Timestamp, issuer, zone, and audience checks
// ---------------------------------------------------------------------------

func TestTokenValidator_Timestamps(t *testing.T) {
	fx := newTestFixture(t, func(fc *testFixtureConfig) { fc.leeway = 5 * time.Second })

	t.Run("rejects missing exp", func(t *testing.T) {
		tok := fx.mintValidToken(t, func(c *UaaClaims) { c.ExpiresAt = nil })
		_, err := fx.validator.validateToken(context.Background(), tok)
		require.Error(t, err)
	})

	t.Run("rejects expired token", func(t *testing.T) {
		tok := fx.mintValidToken(t, func(c *UaaClaims) {
			c.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-1 * time.Minute))
		})
		_, err := fx.validator.validateToken(context.Background(), tok)
		require.ErrorIs(t, err, jwt.ErrTokenExpired)
	})

	t.Run("rejects future nbf beyond leeway", func(t *testing.T) {
		tok := fx.mintValidToken(t, func(c *UaaClaims) {
			c.NotBefore = jwt.NewNumericDate(time.Now().Add(5 * time.Minute))
		})
		_, err := fx.validator.validateToken(context.Background(), tok)
		require.Error(t, err)
	})
}

func TestTokenValidator_IssuerAndZoneValidation(t *testing.T) {
	fx := newTestFixture(t)

	t.Run("rejects missing iss", func(t *testing.T) {
		tok := fx.mintValidToken(t, func(c *UaaClaims) { c.Issuer = "" })
		_, err := fx.validator.validateToken(context.Background(), tok)
		require.Error(t, err)
	})

	t.Run("rejects untrusted iss domain", func(t *testing.T) {
		tok := fx.mintValidToken(t, func(c *UaaClaims) { c.Issuer = "https://attacker.example/oauth/token" })
		_, err := fx.validator.validateToken(context.Background(), tok)
		require.Error(t, err)
	})

	t.Run("rejects other tenant iss in dedicated mode", func(t *testing.T) {
		tok := fx.mintValidToken(t, func(c *UaaClaims) {
			c.Issuer = "https://other-tenant." + testUaaDomain + "/oauth/token"
		})
		_, err := fx.validator.validateToken(context.Background(), tok)
		require.Error(t, err)
	})

	t.Run("rejects unexpected iss path", func(t *testing.T) {
		tok := fx.mintValidToken(t, func(c *UaaClaims) {
			c.Issuer = testAuthURL + "/evil/path"
		})
		_, err := fx.validator.validateToken(context.Background(), tok)
		require.Error(t, err)
	})

	t.Run("rejects missing zid", func(t *testing.T) {
		tok := fx.mintValidToken(t, func(c *UaaClaims) { c.ZoneID = "" })
		_, err := fx.validator.validateToken(context.Background(), tok)
		require.Error(t, err)
	})

	t.Run("rejects cross-tenant zid in dedicated mode", func(t *testing.T) {
		tok := fx.mintValidToken(t, func(c *UaaClaims) { c.ZoneID = "99999999-8888-7777-6666-555555555555" })
		_, err := fx.validator.validateToken(context.Background(), tok)
		require.Error(t, err)
	})
}

func TestTokenValidator_AudienceValidation(t *testing.T) {
	fx := newTestFixture(t)

	t.Run("accepts namespaced xsappname in aud", func(t *testing.T) {
		tok := fx.mintValidToken(t, func(c *UaaClaims) {
			c.Audience = jwt.ClaimStrings{testXSAppName + ".CpiTenant"}
			c.AuthorizedParty = ""
			c.ClientID = ""
		})
		_, err := fx.validator.validateToken(context.Background(), tok)
		require.NoError(t, err)
	})

	t.Run("accepts clientid in aud", func(t *testing.T) {
		tok := fx.mintValidToken(t, func(c *UaaClaims) {
			c.Audience = jwt.ClaimStrings{testClientID}
			c.AuthorizedParty = ""
			c.ClientID = ""
		})
		_, err := fx.validator.validateToken(context.Background(), tok)
		require.NoError(t, err)
	})

	t.Run("accepts azp matching clientid", func(t *testing.T) {
		tok := fx.mintValidToken(t, func(c *UaaClaims) {
			c.Audience = jwt.ClaimStrings{"uaa"}
			c.AuthorizedParty = testClientID
			c.ClientID = ""
		})
		_, err := fx.validator.validateToken(context.Background(), tok)
		require.NoError(t, err)
	})

	t.Run("accepts cid matching clientid", func(t *testing.T) {
		tok := fx.mintValidToken(t, func(c *UaaClaims) {
			c.Audience = jwt.ClaimStrings{"uaa"}
			c.AuthorizedParty = ""
			c.ClientID = testClientID
		})
		_, err := fx.validator.validateToken(context.Background(), tok)
		require.NoError(t, err)
	})

	t.Run("accepts scope prefix fallback when aud is omitted", func(t *testing.T) {
		tok := fx.mintValidToken(t, func(c *UaaClaims) {
			c.Audience = nil
			c.AuthorizedParty = ""
			c.ClientID = ""
			c.Scope = []string{testXSAppName + ".CpiTenant.Read"}
		})
		_, err := fx.validator.validateToken(context.Background(), tok)
		require.NoError(t, err)
	})

	t.Run("rejects token issued for another application", func(t *testing.T) {
		tok := fx.mintValidToken(t, func(c *UaaClaims) {
			c.Audience = jwt.ClaimStrings{"other-app!t12345", "uaa"}
			c.AuthorizedParty = "sb-other-app!t12345"
			c.ClientID = "sb-other-app!t12345"
			c.Scope = []string{"other-app!t12345.CpiTenant.Manage"}
		})
		_, err := fx.validator.validateToken(context.Background(), tok)
		require.Error(t, err)
	})
}

// ---------------------------------------------------------------------------
// JWKS AutoRefresh caching, key rotation, redirects, and fallback key
// ---------------------------------------------------------------------------

func TestTokenValidator_JWKSAutoRefreshCachingAndKeyRotation(t *testing.T) {
	fx := newTestFixture(t, func(fc *testFixtureConfig) { fc.refreshInterval = 80 * time.Millisecond })

	// First call populates AutoRefresh cache.
	tok1 := fx.mintValidToken(t, nil)
	_, err := fx.validator.validateToken(context.Background(), tok1)
	require.NoError(t, err)
	hitsAfterFirst := fx.hits.Load()
	assert.Equal(t, int32(1), hitsAfterFirst)

	// Immediate second call hits in-memory cache without another HTTP request.
	_, err = fx.validator.validateToken(context.Background(), tok1)
	require.NoError(t, err)
	assert.Equal(t, hitsAfterFirst, fx.hits.Load())

	// Unknown kid fails fast without triggering synchronous JWKS refetch (DoS protection).
	unknownTok := signRS256(t, fx.key, map[string]any{
		"alg": "RS256",
		"kid": "nonexistent-kid",
	}, fx.validClaims())
	_, err = fx.validator.validateToken(context.Background(), unknownTok)
	require.Error(t, err)
	assert.Equal(t, hitsAfterFirst, fx.hits.Load(), "unknown kid must not trigger synchronous refetch")

	// Simulate XSUAA key rotation: publish key-id-2 and wait for background AutoRefresh.
	rotatedKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	fx.mu.Lock()
	fx.keys["key-id-2"] = &rotatedKey.PublicKey
	fx.mu.Unlock()

	tok2 := signRS256(t, rotatedKey, map[string]any{
		"alg": "RS256",
		"kid": "key-id-2",
		"jku": testAuthURL + "/token_keys",
	}, fx.validClaims())
	require.Eventually(t, func() bool {
		_, vErr := fx.validator.validateToken(context.Background(), tok2)
		return vErr == nil
	}, 2*time.Second, 25*time.Millisecond, "rotated key must verify after background AutoRefresh")
	assert.GreaterOrEqual(t, fx.hits.Load(), int32(2))

	// If XSUAA later fails with 500, AutoRefresh keeps serving last good cached JWKS without blocking.
	fx.mu.Lock()
	fx.failNext = true
	fx.mu.Unlock()
	_, err = fx.validator.validateToken(context.Background(), tok2)
	require.NoError(t, err, "cached JWKS must continue serving during transient XSUAA outage")
}

func TestTokenValidator_FallbackToVerificationKeyOnJWKSOutage(t *testing.T) {
	fx := newTestFixture(t)
	fx.mu.Lock()
	fx.failNext = true
	fx.mu.Unlock()

	// Valid token signed by bound XSUAA key succeeds via VCAP verificationkey fallback.
	tok := fx.mintValidToken(t, nil)
	claims, err := fx.validator.validateToken(context.Background(), tok)
	require.NoError(t, err)
	assert.Equal(t, "alice", claims.UserName)

	// Forged token signed by attacker key STILL fails under fallback key.
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	forged := signRS256(t, otherKey, map[string]any{
		"alg": "RS256",
		"kid": testKeyID,
	}, fx.validClaims())
	_, err = fx.validator.validateToken(context.Background(), forged)
	require.Error(t, err)
}

func TestTokenValidator_DisablesRedirectsOnJWKSFetch(t *testing.T) {
	fx := newTestFixture(t)
	// Remove fallback key so a blocked redirect fails cleanly.
	noFallbackCfg := *fx.cfg
	noFallbackCfg.VerificationKey = ""
	v, err := buildTokenValidator(&noFallbackCfg)
	require.NoError(t, err)
	v.startAutoRefresh(t.Context(), fx.httpClient, defaultJWKSRefreshInterval)

	attackerKey, attackerSrv, attackerHits := newAttackerServer(t, testKeyID)
	_ = attackerKey
	fx.mu.Lock()
	fx.redirect = attackerSrv.URL + "/jwks.json"
	fx.mu.Unlock()

	tok := fx.mintValidToken(t, nil)
	_, err = v.validateToken(context.Background(), tok)
	require.Error(t, err)
	assert.Equal(t, int32(0), attackerHits.Load(), "JWKS client must NOT follow redirects")
}

// ---------------------------------------------------------------------------
// Startup fail-closed configuration validation
// ---------------------------------------------------------------------------

func TestNewTokenValidator_FailClosedConfig(t *testing.T) {
	base := XsuaaConfig{
		ClientID:   testClientID,
		AuthURL:    testAuthURL,
		UaaDomain:  testUaaDomain,
		XSAppName:  testXSAppName,
		ZoneID:     testZoneID,
		TenantMode: "dedicated",
	}

	_, err := NewTokenValidator(nil)
	require.Error(t, err)

	cases := []struct {
		name   string
		mutate func(*XsuaaConfig)
	}{
		{"missing uaadomain", func(c *XsuaaConfig) { c.UaaDomain = "" }},
		{"non-https auth url", func(c *XsuaaConfig) { c.AuthURL = "http://tenant." + testUaaDomain }},
		{"auth url outside uaadomain", func(c *XsuaaConfig) { c.AuthURL = "https://evil.example" }},
		{"missing xsappname", func(c *XsuaaConfig) { c.XSAppName = "" }},
		{"missing clientid", func(c *XsuaaConfig) { c.ClientID = "" }},
		{"missing zoneid in dedicated mode", func(c *XsuaaConfig) { c.ZoneID = "" }},
		{"shared tenantmode rejected fail-closed", func(c *XsuaaConfig) { c.TenantMode = "shared" }},
		{"unsupported tenantmode", func(c *XsuaaConfig) { c.TenantMode = "invalid" }},
		{"malformed verificationkey", func(c *XsuaaConfig) { c.VerificationKey = "not-a-pem" }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.mutate(&cfg)
			_, err := NewTokenValidator(&cfg)
			require.Error(t, err)
		})
	}
}
