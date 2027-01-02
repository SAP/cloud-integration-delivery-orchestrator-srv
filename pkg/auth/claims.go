package auth

import "github.com/golang-jwt/jwt/v5"

// UaaClaims represents the verified JWT claims issued by SAP BTP XSUAA.
type UaaClaims struct {
	UserName string   `json:"user_name"`
	Scope    []string `json:"scope"`
	jwt.RegisteredClaims
	Origin          string `json:"origin"` // e.g. ldap or <idp>.accounts400.ondemand.com
	UserID          string `json:"user_id"`
	ZoneID          string `json:"zid"`
	AuthorizedParty string `json:"azp,omitempty"`
	ClientID        string `json:"cid,omitempty"`
}
