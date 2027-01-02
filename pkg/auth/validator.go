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
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/lestrrat-go/jwx/jwa"
	"github.com/lestrrat-go/jwx/jwk"
)

const (
	// Aligns with @sap/xssec v4 ResponseCache.DEFAULT_REFRESH_PERIOD (15 minutes).
	defaultJWKSRefreshInterval = 15 * time.Minute
	defaultJWKSFetchTimeout    = 10 * time.Second
	defaultClockSkewLeeway     = 1 * time.Minute
)

// TokenValidator verifies XSUAA RS256 Bearer JWTs against the bound XSUAA
// service credentials from VCAP_SERVICES.
//
// Security properties:
//   - Never fetches JWKS from the untrusted token "jku" header; signing keys
//     are always retrieved via jwk.AutoRefresh from the pinned JWKS URL derived
//     from the bound XSUAA credentials (AuthURL + "/token_keys"), with optional
//     fallback to the bound VCAP verificationkey PEM on fetch failure.
//   - If a "jku" header is present, rejects any value that is not an HTTPS
//     "/token_keys" URL under the bound trusted uaadomain.
//   - Restricts signing algorithm strictly to RS256.
//   - Requires and validates exp (and nbf if present) with bounded clock skew.
//   - Validates iss against the bound dedicated XSUAA tenant URL.
//   - Validates aud (plus azp/cid and scope fallback per SAP XSUAA rules)
//     against the bound xsappname and clientid.
//   - Enforces exact zid match against the bound dedicated zoneid.
type TokenValidator struct {
	authHost     string
	uaaDomain    string
	xsAppName    string
	clientID     string
	zoneID       string
	jwksURL      string
	fallbackKey  *rsa.PublicKey
	fetchTimeout time.Duration
	leeway       time.Duration
	autoRefresh  *jwk.AutoRefresh
}

func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// NewTokenValidator constructs a TokenValidator pinned to the bound XSUAA credentials
// and starts background JWKS auto-refresh against the bound XSUAA /token_keys endpoint.
func NewTokenValidator(cfg *XsuaaConfig) (*TokenValidator, error) {
	v, err := buildTokenValidator(cfg)
	if err != nil {
		return nil, err
	}
	v.startAutoRefresh(context.Background(), &http.Client{
		Timeout:       defaultJWKSFetchTimeout,
		CheckRedirect: noRedirect,
	}, defaultJWKSRefreshInterval)
	return v, nil
}

func buildTokenValidator(cfg *XsuaaConfig) (*TokenValidator, error) {
	if cfg == nil {
		return nil, errors.New("auth: XsuaaConfig is required for token validation")
	}

	uaaDomain := strings.ToLower(strings.TrimSpace(cfg.UaaDomain))
	if uaaDomain == "" || hasSuspiciousChars(uaaDomain) || strings.Contains(uaaDomain, "/") || strings.Contains(uaaDomain, ":") {
		return nil, fmt.Errorf("auth: invalid or missing XSUAA uaadomain %q", cfg.UaaDomain)
	}

	authURLStr := strings.TrimRight(strings.TrimSpace(cfg.AuthURL), "/")
	parsedAuth, err := parseCleanHTTPSURL(authURLStr)
	if err != nil || (parsedAuth.Path != "" && parsedAuth.Path != "/") {
		return nil, fmt.Errorf("auth: XSUAA url must be a clean https origin URL, got %q", cfg.AuthURL)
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
	if tenantMode != "dedicated" {
		return nil, fmt.Errorf("auth: unsupported XSUAA tenantmode %q (only 'dedicated' is supported)", cfg.TenantMode)
	}

	zoneID := strings.TrimSpace(cfg.ZoneID)
	if zoneID == "" {
		return nil, errors.New("auth: XSUAA zoneid is required in dedicated tenant mode")
	}

	var fallbackKey *rsa.PublicKey
	if vk := strings.TrimSpace(cfg.VerificationKey); vk != "" {
		fallbackKey, err = parseRSAPublicKeyPEM(vk)
		if err != nil {
			return nil, fmt.Errorf("auth: invalid XSUAA verificationkey: %w", err)
		}
	}

	return &TokenValidator{
		authHost:     authHost,
		uaaDomain:    uaaDomain,
		xsAppName:    xsAppName,
		clientID:     clientID,
		zoneID:       zoneID,
		jwksURL:      authURLStr + "/token_keys",
		fallbackKey:  fallbackKey,
		fetchTimeout: defaultJWKSFetchTimeout,
		leeway:       defaultClockSkewLeeway,
	}, nil
}

func (v *TokenValidator) startAutoRefresh(ctx context.Context, client *http.Client, interval time.Duration) {
	ar := jwk.NewAutoRefresh(ctx)
	ar.Configure(
		v.jwksURL,
		jwk.WithHTTPClient(client),
		jwk.WithRefreshInterval(interval),
	)
	v.autoRefresh = ar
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
// managed by jwk.AutoRefresh, falling back to the bound VCAP verificationkey
// only when the JWKS cannot be fetched.
func (v *TokenValidator) lookupKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	fetchCtx, cancel := context.WithTimeout(ctx, v.fetchTimeout)
	defer cancel()

	set, err := v.autoRefresh.Fetch(fetchCtx, v.jwksURL)
	if err != nil {
		if v.fallbackKey != nil {
			return v.fallbackKey, nil
		}
		return nil, fmt.Errorf("failed to fetch JWKS from pinned endpoint: %w", err)
	}

	return extractRSAKey(set, kid)
}

func extractRSAKey(set jwk.Set, kid string) (*rsa.PublicKey, error) {
	key, ok := set.LookupKeyID(kid)
	if !ok {
		return nil, fmt.Errorf("kid %q not found in pinned JWKS", kid)
	}
	if key.KeyType() != jwa.RSA {
		return nil, fmt.Errorf("jwk for kid %q has non-RSA key type %q", kid, key.KeyType())
	}
	var rsaPubKey rsa.PublicKey
	if err := key.Raw(&rsaPubKey); err != nil {
		return nil, fmt.Errorf("failed to extract RSA public key for kid %q: %w", kid, err)
	}
	return &rsaPubKey, nil
}

// parseCleanHTTPSURL validates common HTTPS URL hygiene (no control/encoded chars,
// https scheme, non-empty host, no userinfo/query/fragment, no non-standard port).
func parseCleanHTTPSURL(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, errors.New("empty URL")
	}
	if hasSuspiciousChars(raw) {
		return nil, errors.New("contains invalid characters")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("must be a valid https URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("userinfo, query, and fragment not allowed")
	}
	if port := u.Port(); port != "" && port != "443" {
		return nil, errors.New("non-standard port not allowed")
	}
	return u, nil
}

// validateJKU ensures any jku header present in the token is a clean HTTPS
// /token_keys URL hosted on the trusted XSUAA uaadomain (or a single subdomain label).
func validateJKU(rawJKU, trustedDomain string) error {
	u, err := parseCleanHTTPSURL(rawJKU)
	if err != nil {
		return fmt.Errorf("untrusted jku: %w", err)
	}
	if u.Path != "/token_keys" {
		return errors.New("untrusted jku: path must be /token_keys")
	}
	if !isTrustedDomain(u.Hostname(), trustedDomain) {
		return errors.New("untrusted jku: host is not within trusted uaadomain")
	}
	return nil
}

// validateIssuer verifies the JWT iss claim matches the bound dedicated XSUAA host.
func (v *TokenValidator) validateIssuer(rawIss string) error {
	if rawIss == "" {
		return errors.New("missing iss claim")
	}
	u, err := parseCleanHTTPSURL(rawIss)
	if err != nil {
		return fmt.Errorf("invalid iss claim: %w", err)
	}
	if u.Path != "/oauth/token" && u.Path != "" && u.Path != "/" {
		return errors.New("invalid iss claim: unexpected path")
	}

	host := strings.ToLower(u.Hostname())
	if host != v.authHost {
		return fmt.Errorf("invalid iss claim: host %q does not match bound XSUAA host", host)
	}
	return nil
}

// validateZoneID enforces exact match against the bound dedicated XSUAA zone ID.
func (v *TokenValidator) validateZoneID(zid string) error {
	zid = strings.TrimSpace(zid)
	if zid == "" {
		return errors.New("missing zid claim")
	}
	if zid != v.zoneID {
		return errors.New("invalid zid claim: token tenant does not match bound zone")
	}
	return nil
}

// validateAudience verifies that the token is intended for this application
// (matching SAP cloud-security Java JwtAudienceValidator and @sap/xssec v4 rules).
func (v *TokenValidator) validateAudience(claims *UaaClaims) error {
	if slices.ContainsFunc(claims.Audience, v.matchesAppAudience) ||
		v.matchesAppAudience(claims.AuthorizedParty) ||
		v.matchesAppAudience(claims.ClientID) {
		return nil
	}
	// Fallback: XSUAA tokens without an explicit aud claim encode app IDs as scope prefixes.
	if len(claims.Audience) == 0 && slices.ContainsFunc(claims.Scope, v.matchesAppAudience) {
		return nil
	}
	return errors.New("invalid aud claim: token is not issued for this application")
}

func (v *TokenValidator) matchesAppAudience(candidate string) bool {
	candidate = strings.TrimSpace(candidate)
	return candidate == v.xsAppName ||
		candidate == v.clientID ||
		strings.HasPrefix(candidate, v.xsAppName+".") ||
		strings.HasPrefix(candidate, v.clientID+".")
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
