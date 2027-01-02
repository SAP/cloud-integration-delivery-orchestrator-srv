package handler

import (
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/auth"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/service"
	"strings"

	"github.com/gin-gonic/gin"
)

func (h *Handler) HandleUaaUserEmailSearch(c *gin.Context) {
	email := c.Param("email")
	origin := service.UaaOrigin(c)
	document, err := h.xsuaa.SearchByEmail(c, email, origin)
	if err != nil {
		Fail(c, 500, err.Error())
		return
	}
	OK(c, document)
}

func (h *Handler) HandleUaaUserIDSearch(c *gin.Context) {
	uid := c.Param("id")
	// Synthetic user IDs (e.g. background sync) are not real UAA users
	if uid == "system" {
		OK(c, gin.H{"userName": "system", "email": "System"})
		return
	}
	userInfo, err := h.xsuaa.UserInfo(c, uid)
	if err != nil {
		Fail(c, 500, err.Error())
		return
	}
	OK(c, userInfo)
}

// GetCurrentUserScopes returns the current user's scopes from the JWT token,
// with the $XSAPPNAME prefix stripped for readability.
func (h *Handler) GetCurrentUserScopes(c *gin.Context) {
	claims, exists := c.Get("uaa_claim")
	if !exists {
		Fail(c, 403, "no authentication claims found")
		return
	}
	uaaClaims, ok := claims.(auth.UaaClaims)
	if !ok {
		Fail(c, 403, "no authentication claims found")
		return
	}

	if h.xsAppName == "" {
		Fail(c, 500, "application scope prefix is not configured")
		return
	}

	// Strip the bound xsappname prefix (e.g. "<app-name>!t<id>.DeliveryRequest.Read" → "DeliveryRequest.Read")
	// and ignore scopes belonging to other applications.
	scopes := make([]string, 0, len(uaaClaims.Scope))
	prefix := h.xsAppName + "."
	for _, s := range uaaClaims.Scope {
		if stripped, ok := strings.CutPrefix(s, prefix); ok {
			scopes = append(scopes, stripped)
		}
	}

	OK(c, gin.H{
		"scopes": scopes,
		"origin": uaaClaims.Origin,
	})
}
