package auth

import (
	"fmt"
	"strings"

	cfenv "github.com/cloudfoundry-community/go-cfenv"
)

// XsuaaConfig is the single representation of bound XSUAA application-plan
// credentials used for both OAuth2 Authorization Code Flow and Bearer JWT validation.
// redirect_uri is NOT stored here — it is derived dynamically from each request
// (same behavior as SAP Approuter).
type XsuaaConfig struct {
	ClientID        string
	ClientSecret    string
	AuthURL         string // base URL, e.g. https://<subdomain>.authentication.<region>.hana.ondemand.com
	UaaDomain       string // trusted XSUAA domain, e.g. authentication.<region>.hana.ondemand.com
	XSAppName       string // bound XSUAA app ID, e.g. <app-name>!t<tenant-id>
	ZoneID          string // bound subaccount/zone UUID (zid)
	TenantMode      string // only "dedicated" is supported (empty defaults to "dedicated")
	VerificationKey string // optional PEM RSA public key fallback from VCAP_SERVICES
}

func (c *XsuaaConfig) AuthorizeURL() string { return c.AuthURL + "/oauth/authorize" }
func (c *XsuaaConfig) TokenURL() string     { return c.AuthURL + "/oauth/token" }
func (c *XsuaaConfig) LogoutURL() string    { return c.AuthURL + "/logout.do" }
func (c *XsuaaConfig) UserInfoURL() string  { return c.AuthURL + "/userinfo" }
func (c *XsuaaConfig) JWKSURL() string      { return c.AuthURL + "/token_keys" }

// LoadXsuaaConfig parses and validates the bound xsuaa (plan="application")
// credentials from the CF runtime VCAP environment.
func LoadXsuaaConfig(appEnv *cfenv.App) (*XsuaaConfig, error) {
	// 1. Locate the xsuaa (plan="application") service binding.
	if appEnv == nil {
		return nil, fmt.Errorf("auth: CF application environment is not initialized")
	}
	services, err := appEnv.Services.WithLabel("xsuaa")
	if err != nil || len(services) == 0 {
		return nil, fmt.Errorf("auth: failed to find xsuaa service binding")
	}

	var appSvc *cfenv.Service
	for i := range services {
		if services[i].Plan == "application" {
			appSvc = &services[i]
			break
		}
	}
	if appSvc == nil {
		return nil, fmt.Errorf("auth: failed to find xsuaa service binding with plan 'application'")
	}

	// 2. Read and normalize credentials from the binding.
	clientID, _ := appSvc.CredentialString("clientid")
	clientSecret, _ := appSvc.CredentialString("clientsecret")
	authURL, _ := appSvc.CredentialString("url")
	uaaDomain, _ := appSvc.CredentialString("uaadomain")
	xsAppName, _ := appSvc.CredentialString("xsappname")
	// CF XSUAA bindings expose the same subaccount UUID under zoneid/tenantid/identityzoneid;
	// fallback covers older broker or Kyma bindings that only populate tenantid or identityzoneid.
	zoneID, _ := appSvc.CredentialString("zoneid")
	if zoneID == "" {
		zoneID, _ = appSvc.CredentialString("tenantid")
	}
	if zoneID == "" {
		zoneID, _ = appSvc.CredentialString("identityzoneid")
	}
	tenantModeRaw, _ := appSvc.CredentialString("tenantmode")
	verificationKey, _ := appSvc.CredentialString("verificationkey")

	tenantMode := strings.ToLower(strings.TrimSpace(tenantModeRaw))
	if tenantMode == "" {
		tenantMode = "dedicated"
	}

	cfg := &XsuaaConfig{
		ClientID:        strings.TrimSpace(clientID),
		ClientSecret:    strings.TrimSpace(clientSecret),
		AuthURL:         strings.TrimRight(strings.TrimSpace(authURL), "/"),
		UaaDomain:       strings.ToLower(strings.TrimSpace(uaaDomain)),
		XSAppName:       strings.TrimSpace(xsAppName),
		ZoneID:          strings.TrimSpace(zoneID),
		TenantMode:      tenantMode,
		VerificationKey: strings.TrimSpace(verificationKey),
	}

	// 3. Enforce required fields and dedicated-only tenant mode (fail-closed).
	if cfg.ClientID == "" || cfg.ClientSecret == "" || cfg.AuthURL == "" || cfg.UaaDomain == "" || cfg.XSAppName == "" {
		return nil, fmt.Errorf("auth: incomplete XSUAA application-plan credentials (require clientid, clientsecret, url, uaadomain, xsappname)")
	}
	if cfg.TenantMode != "dedicated" {
		return nil, fmt.Errorf("auth: unsupported XSUAA tenantmode %q (only 'dedicated' is supported)", cfg.TenantMode)
	}
	if cfg.ZoneID == "" {
		return nil, fmt.Errorf("auth: XSUAA application-plan credentials missing zoneid/tenantid for dedicated tenant mode")
	}
	return cfg, nil
}
