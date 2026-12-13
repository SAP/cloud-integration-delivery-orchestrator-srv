package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/service"
)

// add approvers to delivery request
func (h *Handler) HandleRequestApproval(ctx *gin.Context) {
	var approvalReq struct {
		Approvers []string `json:"approvers"`
		DrID      uint     `json:"deliveryRequestId"`
		Comment   string   `json:"comment"`
	}
	if err := ctx.ShouldBindJSON(&approvalReq); err != nil {
		Fail(ctx, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(approvalReq.Approvers) == 0 {
		Fail(ctx, http.StatusBadRequest, "no approvers provided")
		return
	}
	user := service.UserID(ctx)
	if err := h.svc.RequestApproval(approvalReq.DrID, user, approvalReq.Approvers, approvalReq.Comment); err != nil {
		Fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}
	OK(ctx, "approval request submitted")
}

func (h *Handler) HandleApproveDeliveryRequest(ctx *gin.Context) {
	var approvalReq struct {
		DrID       uint   `json:"deliveryRequestId"`
		Comment    string `json:"comment"`
		ContentSeq *int   `json:"contentSeq"`
	}
	if err := ctx.ShouldBindJSON(&approvalReq); err != nil {
		Fail(ctx, http.StatusBadRequest, "invalid request body")
		return
	}
	if approvalReq.ContentSeq == nil {
		Fail(ctx, http.StatusBadRequest, "contentSeq is required")
		return
	}
	user := service.UserID(ctx)
	dr, err := h.svc.Approve(ctx.Request.Context(), approvalReq.DrID, user, *approvalReq.ContentSeq)
	if err != nil {
		FailErr(ctx, err)
		return
	}
	OK(ctx, dr)
}
