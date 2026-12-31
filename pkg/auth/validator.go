package auth

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/lestrrat-go/jwx/jwa"
	"github.com/lestrrat-go/jwx/jwk"
)

const (
	defaultJWKSCacheTTL       = 15 * time.Minute
	defaultMinRefreshInterval = 30 * time.Second
	defaultJWKSFetchTimeout   = 10 * time.Second
	defaultClockSkewLeeway    = 1 * time.Minute
)

// TokenValidator verifies XSUAA RS256 Bearer JWTs against the bound XSUAA
// service credentials from VCAP_SERVICES.
//
// Security properties:
//   - Never fetches JWKS from the untrusted token "jku" header; signing keys
//     are always retrieved from the pinned JWKS URL derived from the bound
//     XSUAA credentials (AuthURL + "/token_keys"), with optional fallback to
//     the bound VCAP verificationkey PEM on transient fetch failure.
//   - If a "jku" header is present, rejects any value that is not an HTTPS
//     "/token_keys" URL under the bound trusted uaadomain.
//   - Restricts signing algorithm strictly to RS256.
//   - Requires and validates exp (and nbf if present) with bounded clock skew.
//   - Validates iss against the bound XSUAA tenant URL / uaadomain.
//   - Validates aud (and azp/scope fallback per SAP XSUAA rules) against the
//     bound xsappname and clientid.
//   - Enforces zid presence, and exact match against the bound zoneid in
//     dedicated tenant mode.
type TokenValidator struct {
	authHost           string
	uaaDomain          string
	xsAppName          string
	clientID           string
	zoneID             string
	tenantMode         string
	jwksURL            string
	fallbackKey        *rsa.PublicKey
	httpClient         *http.Client
	cacheTTL           time.Duration
	minRefreshInterval time.Duration
	fetchTimeout       time.Duration
	leeway             time.Duration

	mu        sync.RWMutex
	cachedSet jwk.Set
	lastFetch time.Time

	fetchMu sync.Mutex
}

// validatorOption customizes TokenValidator behavior for package-internal tests.
type validatorOption func(*TokenValidator)

// withHTTPClient overrides the HTTP client used to fetch the pinned JWKS endpoint.
// Redirects remain disabled unless the provided client explicitly defines CheckRedirect.
func withHTTPClient(client *http.Client) validatorOption {
	return func(v *TokenValidator) {
		if client == nil {
			return
		}
		cloned := *client
		if cloned.CheckRedirect == nil {
			cloned.CheckRedirect = noRedirect
		}
		if cloned.Timeout == 0 {
			cloned.Timeout = defaultJWKSFetchTimeout
		}
		v.httpClient = &cloned
	}
}

// withCacheTTL sets the in-memory JWKS cache TTL.
func withCacheTTL(ttl time.Duration) validatorOption {
	return func(v *TokenValidator) {
		if ttl > 0 {
			v.cacheTTL = ttl
		}
	}
}

// withMinRefreshInterval sets the minimum interval between forced JWKS refreshes on kid miss.
func withMinRefreshInterval(d time.Duration) validatorOption {
	return func(v *TokenValidator) {
		if d >= 0 {
			v.minRefreshInterval = d
		}
	}
}

// withLeeway sets the clock-skew leeway used when validating exp/nbf claims.
func withLeeway(d time.Duration) validatorOption {
	return func(v *TokenValidator) {
		if d >= 0 {
			v.leeway = d
		}
	}
}

func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// NewTokenValidator constructs a TokenValidator pinned to the bound XSUAA credentials.
func NewTokenValidator(cfg *XsuaaConfig) (*TokenValidator, error) {
	return newTokenValidator(cfg)
}

func newTokenValidator(cfg *XsuaaConfig, opts ...validatorOption) (*TokenValidator, error) {
	if cfg == nil {
		return nil, errors.New("auth: XsuaaConfig is required for token validation")
	}

	uaaDomain := strings.ToLower(strings.TrimSpace(cfg.UaaDomain))
	if uaaDomain == "" || hasSuspiciousChars(uaaDomain) || strings.Contains(uaaDomain, "/") || strings.Contains(uaaDomain, ":") {
		return nil, fmt.Errorf("auth: invalid or missing XSUAA uaadomain %q", cfg.UaaDomain)
	}

	authURLStr := strings.TrimRight(strings.TrimSpace(cfg.AuthURL), "/")
	if authURLStr == "" || hasSuspiciousChars(authURLStr) {
		return nil, errors.New("auth: invalid or missing XSUAA url")
	}
	parsedAuth, err := url.Parse(authURLStr)
	if err != nil || parsedAuth.Scheme != "https" || parsedAuth.Host == "" ||
		parsedAuth.User != nil || parsedAuth.RawQuery != "" || parsedAuth.Fragment != "" ||
		(parsedAuth.Path != "" && parsedAuth.Path != "/") {
		return nil, fmt.Errorf("auth: XSUAA url must be a clean https origin URL, got %q", cfg.AuthURL)
	}
	if port := parsedAuth.Port(); port != "" && port != "443" {
		return nil, fmt.Errorf("auth: XSUAA url uses unsupported port %q", port)
	}
	authHost := strings.ToLower(parsedAuth.Hostname())
	if !isTrustedDomain(authHost, uaaDomain) {
		return nil, fmt.Errorf("auth: XSUAA url host %q is not within uaadomain %q", authHost, uaaDomain)
	}

	xsAppName := strings.TrimSpace(cfg.XSAppName)
	clientID := strings.TrimSpace(cfg.ClientID)
	if xsAppName == "" || clientID == "" {
		return nil, errors.New("auth: XSUAA xsappname and clientid are required for audience validation")
	}

	tenantMode := strings.ToLower(strings.TrimSpace(cfg.TenantMode))
	if tenantMode == "" {
		tenantMode = "dedicated"
	}
	if tenantMode != "dedicated" && tenantMode != "shared" {
		return nil, fmt.Errorf("auth: unsupported XSUAA tenantmode %q", cfg.TenantMode)
	}

	zoneID := strings.TrimSpace(cfg.ZoneID)
	if tenantMode == "dedicated" && zoneID == "" {
		return nil, errors.New("auth: XSUAA zoneid is required in dedicated tenant mode")
	}

	var fallbackKey *rsa.PublicKey
	if vk := strings.TrimSpace(cfg.VerificationKey); vk != "" {
		fallbackKey, err = parseRSAPublicKeyPEM(vk)
		if err != nil {
			return nil, fmt.Errorf("auth: invalid XSUAA verificationkey: %w", err)
		}
	}

	v := &TokenValidator{
		authHost:           authHost,
		uaaDomain:          uaaDomain,
		xsAppName:          xsAppName,
		clientID:           clientID,
		zoneID:             zoneID,
		tenantMode:         tenantMode,
		jwksURL:            authURLStr + "/token_keys",
		fallbackKey:        fallbackKey,
		cacheTTL:           defaultJWKSCacheTTL,
		minRefreshInterval: defaultMinRefreshInterval,
		fetchTimeout:       defaultJWKSFetchTimeout,
		leeway:             defaultClockSkewLeeway,
		httpClient: &http.Client{
			Timeout:       defaultJWKSFetchTimeout,
			CheckRedirect: noRedirect,
		},
	}

	for _, opt := range opts {
		if opt != nil {
			opt(v)
		}
	}

	return v, nil
}

// validateToken verifies the JWT signature, algorithm, timestamps, jku header (if present),
// issuer, tenant zone ID, and audience, returning the verified UAA claims.
func (v *TokenValidator) validateToken(ctx context.Context, tokenStr string) (*UaaClaims, error) {
	tokenStr = strings.TrimSpace(tokenStr)
	if tokenStr == "" {
		return nil, errors.New("empty bearer token")
	}

	claims := &UaaClaims{}
	token, err := jwt.ParseWithClaims(
		tokenStr,
		claims,
		func(t *jwt.Token) (any, error) {
			// Defense-in-depth algorithm check (in addition to jwt.WithValidMethods).
			if _, ok := t.Method.(*jwt.SigningMethodRSA); !ok || t.Method.Alg() != jwt.SigningMethodRS256.Alg() {
				return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
			}

			// If jku is present in the header, validate that it belongs to the trusted
			// uaadomain, but NEVER fetch keys from it — keys are always fetched from
			// the pinned JWKS URL derived from VCAP_SERVICES.
			if rawJKU, exists := t.Header["jku"]; exists && rawJKU != nil {
				jku, ok := rawJKU.(string)
				if !ok {
					return nil, errors.New("invalid jku header type")
				}
				if jku != "" {
					if err := validateJKU(jku, v.uaaDomain); err != nil {
						return nil, err
					}
				}
			}

			kid, ok := t.Header["kid"].(string)
			if !ok || strings.TrimSpace(kid) == "" {
				return nil, errors.New("missing kid in token header")
			}

			return v.lookupKey(ctx, kid)
		},
		jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()}),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(v.leeway),
	)
	if err != nil {
		return nil, err
	}
	if !token.Valid {
		return nil, errors.New("token signature or claims invalid")
	}

	if err := v.validateIssuer(claims.Issuer); err != nil {
		return nil, err
	}
	if err := v.validateZoneID(claims.ZoneID); err != nil {
		return nil, err
	}
	if err := v.validateAudience(claims); err != nil {
		return nil, err
	}

	return claims, nil
}

// lookupKey returns the RSA public key for kid from the pinned JWKS endpoint
// (using an in-memory TTL cache with rate-limited refresh on key rotation),
// falling back to the bound VCAP verificationkey only on JWKS fetch failure.
func (v *TokenValidator) lookupKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	// Fast path: check fresh cache under read lock.
	v.mu.RLock()
	if v.cachedSet != nil && time.Since(v.lastFetch) < v.cacheTTL {
		if pubKey, ok, err := extractRSAKey(v.cachedSet, kid); ok {
			v.mu.RUnlock()
			return pubKey, err
		}
	}
	v.mu.RUnlock()

	// Slow path: serialize refreshes to prevent thundering herd / kid-miss DoS.
	v.fetchMu.Lock()
	defer v.fetchMu.Unlock()

	// Re-check cache after acquiring fetchMu.
	v.mu.RLock()
	set := v.cachedSet
	lastFetch := v.lastFetch
	v.mu.RUnlock()

	cacheFresh := set != nil && time.Since(lastFetch) < v.cacheTTL
	if cacheFresh {
		if pubKey, ok, err := extractRSAKey(set, kid); ok {
			return pubKey, err
		}
	}

	// Refresh from pinned JWKS URL if cache is stale/empty or enough time passed since last fetch.
	shouldRefresh := !cacheFresh || time.Since(lastFetch) >= v.minRefreshInterval
	if shouldRefresh {
		fetchCtx, cancel := context.WithTimeout(ctx, v.fetchTimeout)
		defer cancel()

		fetched, err := jwk.Fetch(fetchCtx, v.jwksURL, jwk.WithHTTPClient(v.httpClient))
		if err != nil {
			if v.fallbackKey != nil {
				return v.fallbackKey, nil
			}
			return nil, fmt.Errorf("failed to fetch JWKS from pinned endpoint: %w", err)
		}

		v.mu.Lock()
		v.cachedSet = fetched
		v.lastFetch = time.Now()
		v.mu.Unlock()
		set = fetched
	}

	if set != nil {
		if pubKey, ok, err := extractRSAKey(set, kid); ok {
			return pubKey, err
		}
	}
	return nil, fmt.Errorf("kid %q not found in pinned JWKS", kid)
}

func extractRSAKey(set jwk.Set, kid string) (*rsa.PublicKey, bool, error) {
	key, ok := set.LookupKeyID(kid)
	if !ok {
		return nil, false, nil
	}
	if key.KeyType() != jwa.RSA {
		return nil, true, fmt.Errorf("jwk for kid %q has non-RSA key type %q", kid, key.KeyType())
	}
	var rsaPubKey rsa.PublicKey
	if err := key.Raw(&rsaPubKey); err != nil {
		return nil, true, fmt.Errorf("failed to extract RSA public key for kid %q: %w", kid, err)
	}
	return &rsaPubKey, true, nil
}

// validateJKU ensures any jku header present in the token is a clean HTTPS
// /token_keys URL hosted on the trusted XSUAA uaadomain (or a single subdomain label).
func validateJKU(rawJKU, trustedDomain string) error {
	if hasSuspiciousChars(rawJKU) {
		return errors.New("untrusted jku: contains invalid characters")
	}
	u, err := url.Parse(rawJKU)
	if err != nil {
		return errors.New("untrusted jku: malformed URL")
	}
	if u.Scheme != "https" {
		return errors.New("untrusted jku: scheme must be https")
	}
	if u.User != nil {
		return errors.New("untrusted jku: userinfo not allowed")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("untrusted jku: query and fragment not allowed")
	}
	if port := u.Port(); port != "" && port != "443" {
		return errors.New("untrusted jku: non-standard port not allowed")
	}
	if u.Path != "/token_keys" {
		return errors.New("untrusted jku: path must be /token_keys")
	}
	if !isTrustedDomain(u.Hostname(), trustedDomain) {
		return errors.New("untrusted jku: host is not within trusted uaadomain")
	}
	return nil
}

// validateIssuer verifies the JWT iss claim against the bound XSUAA issuer.
// In dedicated mode, iss host must match the bound tenant's XSUAA host exactly.
// In shared mode, iss host must be within the bound uaadomain.
func (v *TokenValidator) validateIssuer(rawIss string) error {
	if rawIss == "" {
		return errors.New("missing iss claim")
	}
	if hasSuspiciousChars(rawIss) {
		return errors.New("invalid iss claim: contains forbidden characters")
	}
	u, err := url.Parse(rawIss)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("invalid iss claim: must be an https URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("invalid iss claim: userinfo, query, and fragment not allowed")
	}
	if port := u.Port(); port != "" && port != "443" {
		return errors.New("invalid iss claim: non-standard port not allowed")
	}
	if u.Path != "/oauth/token" && u.Path != "" && u.Path != "/" {
		return errors.New("invalid iss claim: unexpected path")
	}

	host := strings.ToLower(u.Hostname())
	if v.tenantMode == "dedicated" {
		if host != v.authHost {
			return fmt.Errorf("invalid iss claim: host %q does not match bound XSUAA host", host)
		}
		return nil
	}
	if !isTrustedDomain(host, v.uaaDomain) {
		return fmt.Errorf("invalid iss claim: host %q is not within trusted uaadomain", host)
	}
	return nil
}

// validateZoneID enforces presence of zid and, in dedicated mode, exact match
// against the bound XSUAA tenant zone ID.
func (v *TokenValidator) validateZoneID(zid string) error {
	zid = strings.TrimSpace(zid)
	if zid == "" {
		return errors.New("missing zid claim")
	}
	if v.tenantMode == "dedicated" && zid != v.zoneID {
		return errors.New("invalid zid claim: token tenant does not match bound zone")
	}
	return nil
}

// validateAudience verifies that the token is intended for this application
// (matching SAP cloud-security JwtAudienceValidator rules for XSUAA).
func (v *TokenValidator) validateAudience(claims *UaaClaims) error {
	audiences := make(map[string]struct{})
	for _, rawAud := range claims.Audience {
		aud := strings.TrimSpace(rawAud)
		if aud == "" {
			continue
		}
		audiences[aud] = struct{}{}
		if prefix, _, ok := strings.Cut(aud, "."); ok {
			if p := strings.TrimSpace(prefix); p != "" {
				audiences[p] = struct{}{}
			}
		}
	}
	if azp := strings.TrimSpace(claims.AuthorizedParty); azp != "" {
		audiences[azp] = struct{}{}
	}
	// Fallback: XSUAA tokens without an explicit aud claim encode app IDs as scope prefixes.
	if len(claims.Audience) == 0 {
		for _, s := range claims.Scope {
			if prefix, _, ok := strings.Cut(s, "."); ok {
				if p := strings.TrimSpace(prefix); p != "" {
					audiences[p] = struct{}{}
				}
			}
		}
	}

	trusted := []string{v.xsAppName, v.clientID}
	for _, t := range trusted {
		if _, ok := audiences[t]; ok {
			return nil
		}
		// Support XSUAA broker clone audience format ("<clone>|<clientid>").
		if strings.Contains(t, "!b") {
			suffix := "|" + t
			for aud := range audiences {
				if strings.HasSuffix(aud, suffix) {
					return nil
				}
			}
		}
	}

	return errors.New("invalid aud claim: token is not issued for this application")
}

func isTrustedDomain(host, trustedDomain string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	trustedDomain = strings.ToLower(strings.TrimSpace(trustedDomain))
	if host == "" || trustedDomain == "" {
		return false
	}
	if host == trustedDomain {
		return true
	}
	sub, ok := strings.CutSuffix(host, "."+trustedDomain)
	if !ok {
		return false
	}
	return isValidDNSLabel(sub)
}

func isValidDNSLabel(label string) bool {
	if len(label) == 0 || len(label) > 63 {
		return false
	}
	if label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for i := 0; i < len(label); i++ {
		c := label[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '-' {
			return false
		}
	}
	return true
}

func hasSuspiciousChars(s string) bool {
	if strings.Contains(s, "%") {
		return true
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c == 0x7f {
			return true
		}
	}
	return false
}

func parseRSAPublicKeyPEM(pemStr string) (*rsa.PublicKey, error) {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, errors.New("failed to decode PEM block")
	}
	if pub, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		rsaPub, ok := pub.(*rsa.PublicKey)
		if !ok {
			return nil, fmt.Errorf("expected RSA public key, got %T", pub)
		}
		return rsaPub, nil
	}
	if rsaPub, err := x509.ParsePKCS1PublicKey(block.Bytes); err == nil {
		return rsaPub, nil
	}
	return nil, errors.New("unsupported RSA public key PEM format")
}
