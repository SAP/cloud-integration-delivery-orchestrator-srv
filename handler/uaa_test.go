package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/auth"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetCurrentUserScopes_FiltersByBoundXSAppName(t *testing.T) {
	gin.SetMode(gin.TestMode)

	h := &Handler{}
	h.SetXSAppName("delivery-orchestrator!t12345")

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/currentUser/scopes", nil)
	c.Set("uaa_claim", auth.UaaClaims{
		Origin: "idp.example.com",
		Scope: []string{
			"openid",
			"uaa.user",
			"delivery-orchestrator!t12345.CpiTenant.Read",
			"delivery-orchestrator!t12345.DeliveryRequest.Operate",
			"other-app!t12345.CpiTenant.Manage",
		},
	})

	h.GetCurrentUserScopes(c)

	require.Equal(t, http.StatusOK, w.Code)
	var resp struct {
		Data struct {
			Scopes []string `json:"scopes"`
			Origin string   `json:"origin"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "idp.example.com", resp.Data.Origin)
	assert.Equal(t, []string{"CpiTenant.Read", "DeliveryRequest.Operate"}, resp.Data.Scopes)
}

func TestGetCurrentUserScopes_FailsClosedWithoutXSAppName(t *testing.T) {
	gin.SetMode(gin.TestMode)

	h := &Handler{}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/currentUser/scopes", nil)
	c.Set("uaa_claim", auth.UaaClaims{
		Origin: "idp.example.com",
		Scope:  []string{"delivery-orchestrator!t12345.CpiTenant.Read"},
	})

	h.GetCurrentUserScopes(c)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

func TestGetCurrentUserScopes_InvalidClaimTypeReturns403(t *testing.T) {
	gin.SetMode(gin.TestMode)

	h := &Handler{}
	h.SetXSAppName("delivery-orchestrator!t12345")

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/currentUser/scopes", nil)
	c.Set("uaa_claim", "unexpected-type")

	h.GetCurrentUserScopes(c)

	assert.Equal(t, http.StatusForbidden, w.Code)
}
