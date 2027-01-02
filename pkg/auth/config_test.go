package auth

import (
	"testing"

	cfenv "github.com/cloudfoundry-community/go-cfenv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestXsuaaConfig_URLs(t *testing.T) {
	cfg := &XsuaaConfig{
		ClientID:     "test-client",
		ClientSecret: "test-secret",
		AuthURL:      "https://tenant.authentication.example.com",
	}

	assert.Equal(t, "https://tenant.authentication.example.com/oauth/authorize", cfg.AuthorizeURL())
	assert.Equal(t, "https://tenant.authentication.example.com/oauth/token", cfg.TokenURL())
	assert.Equal(t, "https://tenant.authentication.example.com/logout.do", cfg.LogoutURL())
	assert.Equal(t, "https://tenant.authentication.example.com/userinfo", cfg.UserInfoURL())
	assert.Equal(t, "https://tenant.authentication.example.com/token_keys", cfg.JWKSURL())
}

func TestLoadXsuaaConfig(t *testing.T) {
	t.Run("parses full application-plan credentials and ignores apiaccess", func(t *testing.T) {
		appEnv := &cfenv.App{
			Services: cfenv.Services{
				"xsuaa": []cfenv.Service{
					{
						Label: "xsuaa",
						Plan:  "apiaccess",
						Credentials: map[string]any{
							"clientid":     "api-client",
							"clientsecret": "api-secret",
							"url":          "https://tenant.authentication.example.com",
						},
					},
					{
						Label: "xsuaa",
						Plan:  "application",
						Credentials: map[string]any{
							"clientid":        "sb-app!t12345",
							"clientsecret":    "app-secret",
							"url":             "https://tenant.authentication.example.com/",
							"uaadomain":       "Authentication.Example.Com",
							"xsappname":       "delivery-orchestrator!t12345",
							"zoneid":          "zone-uuid-1234",
							"tenantmode":      "dedicated",
							"verificationkey": "-----BEGIN PUBLIC KEY-----\nMIIB...\n-----END PUBLIC KEY-----",
						},
					},
				},
			},
		}

		cfg, err := LoadXsuaaConfig(appEnv)
		require.NoError(t, err)
		assert.Equal(t, "sb-app!t12345", cfg.ClientID)
		assert.Equal(t, "app-secret", cfg.ClientSecret)
		assert.Equal(t, "https://tenant.authentication.example.com", cfg.AuthURL)
		assert.Equal(t, "authentication.example.com", cfg.UaaDomain)
		assert.Equal(t, "delivery-orchestrator!t12345", cfg.XSAppName)
		assert.Equal(t, "zone-uuid-1234", cfg.ZoneID)
		assert.Equal(t, "dedicated", cfg.TenantMode)
		assert.Contains(t, cfg.VerificationKey, "BEGIN PUBLIC KEY")
	})

	t.Run("falls back to tenantid and identityzoneid when zoneid is absent", func(t *testing.T) {
		for key, expected := range map[string]string{
			"tenantid":       "tenant-uuid-5678",
			"identityzoneid": "iz-uuid-9999",
		} {
			appEnv := &cfenv.App{
				Services: cfenv.Services{
					"xsuaa": []cfenv.Service{
						{
							Label: "xsuaa",
							Plan:  "application",
							Credentials: map[string]any{
								"clientid":     "sb-app!t12345",
								"clientsecret": "app-secret",
								"url":          "https://tenant.authentication.example.com",
								"uaadomain":    "authentication.example.com",
								"xsappname":    "delivery-orchestrator!t12345",
								key:            expected,
							},
						},
					},
				},
			}
			cfg, err := LoadXsuaaConfig(appEnv)
			require.NoError(t, err)
			assert.Equal(t, expected, cfg.ZoneID)
			assert.Equal(t, "dedicated", cfg.TenantMode, "empty tenantmode should default to dedicated")
		}
	})

	t.Run("fails closed on missing env, missing plan, or incomplete credentials", func(t *testing.T) {
		_, err := LoadXsuaaConfig(nil)
		require.Error(t, err)

		_, err = LoadXsuaaConfig(&cfenv.App{Services: cfenv.Services{}})
		require.Error(t, err)

		// Only apiaccess plan bound.
		_, err = LoadXsuaaConfig(&cfenv.App{
			Services: cfenv.Services{
				"xsuaa": []cfenv.Service{{Label: "xsuaa", Plan: "apiaccess"}},
			},
		})
		require.Error(t, err)

		// Dedicated mode missing zoneid/tenantid.
		_, err = LoadXsuaaConfig(&cfenv.App{
			Services: cfenv.Services{
				"xsuaa": []cfenv.Service{
					{
						Label: "xsuaa",
						Plan:  "application",
						Credentials: map[string]any{
							"clientid":     "sb-app!t12345",
							"clientsecret": "app-secret",
							"url":          "https://tenant.authentication.example.com",
							"uaadomain":    "authentication.example.com",
							"xsappname":    "delivery-orchestrator!t12345",
						},
					},
				},
			},
		})
		require.Error(t, err)

		// Shared mode is rejected fail-closed (single-tenant DB has no multi-tenant isolation).
		_, err = LoadXsuaaConfig(&cfenv.App{
			Services: cfenv.Services{
				"xsuaa": []cfenv.Service{
					{
						Label: "xsuaa",
						Plan:  "application",
						Credentials: map[string]any{
							"clientid":     "sb-app!t12345",
							"clientsecret": "app-secret",
							"url":          "https://tenant.authentication.example.com",
							"uaadomain":    "authentication.example.com",
							"xsappname":    "delivery-orchestrator!t12345",
							"zoneid":       "zone-uuid-1234",
							"tenantmode":   "shared",
						},
					},
				},
			},
		})
		require.Error(t, err)
	})
}
