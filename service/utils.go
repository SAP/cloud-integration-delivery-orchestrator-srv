package service

import (
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/auth"
	"strconv"

	"github.com/gin-gonic/gin"
)

func UserEmail(ctx *gin.Context) string {
	email, _ := ctx.Get("user_name")
	return email.(string)
}
func UserID(ctx *gin.Context) string {
	claim, _ := ctx.Get("uaa_claim")
	uid := claim.(auth.UaaClaims).Subject
	return uid
}

func UaaOrigin(ctx *gin.Context) string {
	origin, _ := ctx.Get("origin")
	return origin.(string)
}

func UaaClaim(ctx *gin.Context) auth.UaaClaims {
	claim, _ := ctx.Get("uaa_claim")
	return claim.(auth.UaaClaims)
}

func Scope(ctx *gin.Context) []string {
	scope, _ := ctx.Get("scope")
	return scope.([]string)
}
func ToUint(s string) (uint, error) {
	v, err := strconv.ParseUint(s, 10, strconv.IntSize)
	return uint(v), err
}
