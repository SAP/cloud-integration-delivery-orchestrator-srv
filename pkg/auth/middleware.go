package auth

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"
)

// Middleware authenticates API requests via two mechanisms in priority order:
//
//  1. Authorization: Bearer <token> — verified by TokenValidator against the
//     bound XSUAA credentials (pinned JWKS URL, RS256, exp/nbf, jku, iss, zid, aud).
//  2. Session cookie — the access token stored in the session is decoded (it was
//     obtained directly from the bound XSUAA token endpoint during login) and
//     checked for expiry before populating the same context keys.
//
// If neither mechanism provides a valid identity the request is aborted with 401.
func Middleware(sessions *SessionStore, validator *TokenValidator, logger *zap.SugaredLogger) gin.HandlerFunc {
	return func(c *gin.Context) {
		// 1. Try Bearer token first.
		// Auth scheme is case-insensitive per RFC 9110 §11.1 / RFC 6750.
		authHeader := c.GetHeader("Authorization")
		if len(authHeader) > 7 && strings.EqualFold(authHeader[:7], "Bearer ") {
			if validator == nil {
				logger.Warnw("bearer token rejected: token validator is not configured")
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"message": "invalid token"})
				return
			}
			tokenStr := strings.TrimSpace(authHeader[7:])
			claims, err := validator.validateToken(c.Request.Context(), tokenStr)
			if err != nil {
				logger.Warnw("bearer token validation failed", "error", err)
				if errors.Is(err, jwt.ErrTokenExpired) {
					c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"message": "token has expired"})
					return
				}
				c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"message": "invalid token"})
				return
			}

			setClaims(c, claims, tokenStr)
			c.Next()
			return
		}

		// 2. Try session cookie (SessionStore.Get enforces both maxAge and TokenExpiry).
		cookieVal, err := c.Cookie(sessions.CookieName())
		if err == nil && cookieVal != "" {
			if data, ok := sessions.Get(cookieVal); ok {
				claims, err := parseClaimsFromToken(data.AccessToken)
				if err != nil {
					logger.Warnw("failed to parse claims from session token", "error", err)
					c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"message": "invalid session token"})
					return
				}
				setClaims(c, claims, data.AccessToken)
				c.Next()
				return
			}
		}

		// 3. No valid auth.
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"message": "authentication required"})
	}
}

// RequireScope returns a Gin middleware factory that checks whether the
// authenticated user holds the exact "<xsAppName>.<requiredScope>" scope.
// Matching the bound xsAppName prefix prevents cross-application scope confusion.
func RequireScope(xsAppName string) func(string) gin.HandlerFunc {
	prefix := strings.TrimSpace(xsAppName)
	return func(requiredScope string) gin.HandlerFunc {
		expected := prefix + "." + requiredScope
		return func(c *gin.Context) {
			claims, exists := c.Get("uaa_claim")
			if !exists {
				c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
					"message": "No authentication claims found in request",
				})
				return
			}
			uaaClaims, ok := claims.(UaaClaims)
			if !ok {
				c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
					"message": "No authentication claims found in request",
				})
				return
			}
			if prefix == "" {
				c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
					"message": "Application scope prefix is not configured",
				})
				return
			}
			if slices.Contains(uaaClaims.Scope, expected) {
				c.Next()
				return
			}
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"message": fmt.Sprintf("User '%s' does not have the required scope '%s'. Contact your administrator to assign the appropriate Role Collection.", uaaClaims.UserName, requiredScope),
			})
		}
	}
}

// SessionMiddleware authenticates browser-facing routes that require a session.
// Unlike Middleware it does not accept Bearer tokens — it is intended for HTML
// routes where an unauthenticated user should be redirected to the OAuth login
// page rather than receiving a JSON error.
//
// If a valid session cookie is present the request proceeds normally.
// Otherwise the user is redirected to oauthLoginPath with a "redirect" query
// parameter set to the requested path, so the OAuth callback can send them to
// the right place after login.
func SessionMiddleware(sessions *SessionStore, oauthLoginPath string, logger *zap.SugaredLogger) gin.HandlerFunc {
	return func(c *gin.Context) {
		cookieVal, err := c.Cookie(sessions.CookieName())
		if err == nil && cookieVal != "" {
			if data, ok := sessions.Get(cookieVal); ok {
				claims, err := parseClaimsFromToken(data.AccessToken)
				if err != nil {
					logger.Warnw("failed to parse claims from session token", "error", err)
					// Fall through to redirect below.
				} else {
					setClaims(c, claims, data.AccessToken)
					c.Next()
					return
				}
			}
		}

		redirectTo := oauthLoginPath + "?redirect=" + url.QueryEscape(c.Request.URL.Path)
		c.Redirect(http.StatusFound, redirectTo)
		c.Abort()
	}
}

// setClaims writes the standard UAA context keys used by downstream handlers.
// Access token is stored so that handlers (e.g. /user-api) can forward it.
func setClaims(c *gin.Context, claims *UaaClaims, rawToken string) {
	c.Set("user_name", claims.UserName)
	c.Set("scope", claims.Scope)
	c.Set("origin", claims.Origin)
	c.Set("uaa_claim", *claims)
	c.Set("access_token", rawToken)
}

// parseClaimsFromToken decodes the payload of a JWT without verifying its
// signature.  This is intentional: tokens stored in the session were retrieved
// directly from the issuer's token endpoint, so we already trust them.
func parseClaimsFromToken(tokenStr string) (*UaaClaims, error) {
	parts := strings.Split(tokenStr, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("invalid token format")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("failed to decode token payload: %w", err)
	}
	var claims UaaClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, fmt.Errorf("failed to unmarshal claims: %w", err)
	}
	return &claims, nil
}
