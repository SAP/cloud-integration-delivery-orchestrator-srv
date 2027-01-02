package handler

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/resource"
)

// maxResourceBody caps declarative resource YAML/JSON request bodies at 1 MiB
// (RFC 032 P7 Decision 2).
const maxResourceBody = 1 << 20

// parseResourceWriteOpts validates dryRun, allowMissing and baseRevision query
// parameters for PUT /<resource>/:name.
//
// Contract (P7 Decision 2):
//   - allowMissing=false (default): baseRevision is required and must be > 0.
//   - allowMissing=true: baseRevision is optional (must be > 0 if supplied).
func parseResourceWriteOpts(ctx *gin.Context) (resource.WriteOptions, bool) {
	opts := resource.WriteOptions{
		DryRun:       ctx.Query("dryRun") == "true",
		AllowMissing: ctx.Query("allowMissing") == "true",
	}
	raw := ctx.Query("baseRevision")
	if raw == "" {
		if !opts.AllowMissing {
			Fail(ctx, http.StatusBadRequest, "baseRevision query parameter is required")
			return resource.WriteOptions{}, false
		}
		return opts, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		Fail(ctx, http.StatusBadRequest, "baseRevision must be a positive integer")
		return resource.WriteOptions{}, false
	}
	opts.HasBaseRev = true
	opts.BaseRevision = n
	return opts, true
}

// readResourceBody reads up to maxResourceBody bytes from ctx.Request.Body.
// Exceeding the limit aborts with 413 and the caller-supplied error code.
func readResourceBody(ctx *gin.Context, tooLargeCode string) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(ctx.Writer, ctx.Request.Body, maxResourceBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			FailCode(ctx, http.StatusRequestEntityTooLarge, tooLargeCode, err.Error())
		} else {
			Fail(ctx, http.StatusBadRequest, "cannot read request body: "+err.Error())
		}
		return nil, false
	}
	return body, true
}

type resourceDecodeCodes struct {
	TooLarge      string
	ParseError    string
	DocumentCount string
	Invalid       string
}

// bindResourceDocument is the unified HTTP wire-format decoder for declarative
// resource endpoints (application/json, application/yaml, application/x-yaml).
// Stream/format errors and strict decode errors are handled directly at the
// HTTP boundary so the service layer only ever sees pure Go structs.
func bindResourceDocument[T any](
	ctx *gin.Context,
	codes resourceDecodeCodes,
	expectedKind string,
	expectedSchemaVersion int,
	isEmpty func(T) bool,
	header func(T) (kind string, schemaVersion int),
	dryRun bool,
	wrapDecodeErr func(dryRun bool, violations, warnings []resource.Issue) any,
) (T, []resource.Issue, bool) {
	var zero T
	body, ok := readResourceBody(ctx, codes.TooLarge)
	if !ok {
		return zero, nil, false
	}
	decoded, err := resource.DecodeSingleYAML(body, expectedKind, expectedSchemaVersion, isEmpty, header)
	if err != nil {
		if errors.Is(err, resource.ErrDocumentCountInvalid) {
			FailCode(ctx, http.StatusBadRequest, codes.DocumentCount, err.Error())
		} else {
			FailCode(ctx, http.StatusBadRequest, codes.ParseError, err.Error())
		}
		return zero, nil, false
	}
	if len(decoded.Errors) > 0 {
		violations := resource.NonNilIssues(decoded.Errors)
		warnings := resource.NonNilIssues(decoded.Warnings)
		var payload any
		if wrapDecodeErr != nil {
			payload = wrapDecodeErr(dryRun, violations, warnings)
		} else {
			payload = resource.WriteResult[any]{
				DryRun:     dryRun,
				Changed:    false,
				Violations: violations,
				Warnings:   warnings,
			}
		}
		if dryRun {
			OK(ctx, payload)
		} else {
			FailCodeErrors(ctx, http.StatusBadRequest, codes.Invalid, "resource definition failed decoding", payload)
		}
		return zero, nil, false
	}
	return decoded.Doc, decoded.Warnings, true
}

func writeYAMLDownload(ctx *gin.Context, doc any, filename string) {
	out, err := resource.EncodeYAML(doc)
	if err != nil {
		Fail(ctx, http.StatusInternalServerError, err.Error())
		return
	}
	ctx.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename + ".yaml"}))
	ctx.Data(http.StatusOK, "application/yaml; charset=utf-8", out)
}
