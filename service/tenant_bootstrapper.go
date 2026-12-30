package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/db"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/cf"
	"github.com/SAP/cloud-integration-delivery-orchestrator-srv/pkg/lifecycle"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ── Public service entry points ───────────────────────────────────────────────

// PreviewBootstrap runs a read-only inspection of the tenant's local
// prerequisites and returns a BootstrapPreview that describes what is present,
// what is missing, and what would be created by ApplyBootstrap.
//
// It does NOT create a TenantBootstrapJob row — preview is lightweight and
// read-only.  The result is returned directly to the caller (handler).
func (s *Service) PreviewBootstrap(ctx context.Context, tenantName, cfToken string) (*BootstrapPreview, error) {
	var tenant db.CpiTenant
	if err := s.DB.WithContext(ctx).Where("name = ?", tenantName).First(&tenant).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("%w (%q): %w", ErrTenantNotFound, tenantName, err)
		}
		return nil, fmt.Errorf("fetch tenant %q: %w", tenantName, err)
	}

	inspector, err := newInspector(&tenant, cfToken)
	if err != nil {
		return nil, fmt.Errorf("preview: %w: %w", ErrBootstrapPreconditionFailed, err)
	}

	result, err := inspector.InspectCfSubaccount(ctx, &tenant)
	if err != nil {
		return nil, fmt.Errorf("preview: inspect: %w", err)
	}

	return buildPreview(&tenant, result), nil
}

// ApplyBootstrap synchronously inspects the tenant's prerequisites, then
// creates a new "apply" TenantBootstrapJob and launches the apply goroutine.
// Returns the created job ID so the caller can poll GetBootstrapStatus.
//
// Inspection is run synchronously so that permission blocks and waiting-user-action
// items are surfaced immediately in the HTTP response rather than requiring the
// caller to poll job status.  Only if inspection passes (no blocking issues) is
// the goroutine launched.
//
// cfToken is the short-lived CF Bearer token provided by the Operator.  It is
// forwarded to the goroutine and never persisted.
func (s *Service) ApplyBootstrap(ctx context.Context, tenantName, cfToken string) (uint, error) {
	// ── Phase 1: Atomically claim readying state ──────────────────────────────
	// Read the full tenant under SELECT FOR UPDATE so that the snapshot used by
	// Phase 2 and the goroutine is guaranteed consistent with the state transition.
	// No separate pre-read (R5): Phase 1's First handles 404 and acquires the row lock.
	// Guard: reject if TMS extension bootstrap is running (only one job at a time).
	// Only claims mutual exclusion — prereq reset is deferred to Phase 3 (§2.1.1).
	var tenant db.CpiTenant
	if err := s.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("name = ?", tenantName).First(&tenant).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w (%q): %w", ErrTenantNotFound, tenantName, err)
			}
			return err
		}
		if tenant.TmsExtensionState == lifecycle.TmsBootstrapping {
			return fmt.Errorf("%w: TMS extension bootstrap is running; only one bootstrap job at a time", ErrBootstrapConflict)
		}
		return s.transitionLifecycleWithTx(tx, tenant.ID, EventBootstrapStarted)
	}); err != nil {
		return 0, fmt.Errorf("apply: %w", err)
	}
	tenantID := tenant.ID

	// ── Phase 2: Synchronous inspect ─────────────────────────────────────────
	// State is now readying.  Any failure from here must roll back to configured
	// so the operator can issue another ApplyBootstrap.
	inspector, err := newInspector(&tenant, cfToken)
	if err != nil {
		s.failPhase2(tenantID, lifecycle.ReasonInspectFailed)
		return 0, fmt.Errorf("apply: build inspector: %w: %w", ErrBootstrapPreconditionFailed, err)
	}
	result, err := inspector.InspectCfSubaccount(ctx, &tenant)
	if err != nil {
		s.failPhase2(tenantID, lifecycle.ReasonInspectFailed)
		return 0, fmt.Errorf("apply: inspect: %w", err)
	}
	if len(result.PermissionIssues) > 0 {
		s.failPhase2(tenantID, lifecycle.ReasonPermissionBlocked)
		return 0, fmt.Errorf("apply: %w: permission issues: %v", ErrBootstrapPreconditionFailed, result.PermissionIssues)
	}
	if len(result.WaitingUserAction) > 0 {
		s.failPhase2(tenantID, lifecycle.ReasonWaitingUserAction)
		return 0, fmt.Errorf("apply: %w: waiting user action: %v", ErrBootstrapPreconditionFailed, result.WaitingUserAction)
	}

	// ── Phase 3: Reset prereqs, create job row, and launch goroutine ─────────
	// Prereq reset and job creation in one transaction (§2.1.1 推论 4).
	// If this fails, roll back so the operator can retry.
	missingJSON, _ := json.Marshal(result.MissingItems)
	job := &db.TenantBootstrapJob{
		CpiTenantID:          tenantID,
		Layer:                lifecycle.LayerBase,
		JobType:              lifecycle.JobTypeApply,
		State:                lifecycle.JobRunning,
		MissingPrerequisites: missingJSON,
		StartedAt:            time.Now(),
	}
	if err := s.DB.Transaction(func(tx *gorm.DB) error {
		if err := resetBasePrereqs(tx, tenantID, ""); err != nil {
			return err
		}
		return tx.Create(job).Error
	}); err != nil {
		s.failPhase2(tenantID, lifecycle.ReasonApplyStartFailed)
		return 0, fmt.Errorf("apply: create job: %w", err)
	}

	go s.runBootstrap(&tenant, job.ID, cfToken, result)
	return job.ID, nil
}

// GetBootstrapStatus returns the most recent BASE TenantBootstrapJob for the tenant.
func (s *Service) GetBootstrapStatus(ctx context.Context, tenantName string) (*db.TenantBootstrapJob, error) {
	tenantID, err := s.resolveTenantID(ctx, tenantName)
	if err != nil {
		return nil, err
	}
	var job db.TenantBootstrapJob
	err = s.DB.WithContext(ctx).Where("cpi_tenant_id = ? AND layer = ?", tenantID, lifecycle.LayerBase).
		Order("created_at DESC").
		First(&job).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("bootstrap status: %w: %w", ErrBootstrapJobNotFound, err)
		}
		return nil, fmt.Errorf("bootstrap status: %w", err)
	}
	return &job, nil
}

// ResetBootstrap rolls the tenant's base bootstrap back to configured state,
// clearing all bootstrap product fields (PIR status, URL, destination name).
//
// Allowed from: configured (idempotent), ready.
// Rejected by state machine for: draft (no EventReset edge), readying (no EventReset edge — §2.1.1).
//
// All writes are atomic in a single transaction. The state transition runs
// first (SELECT FOR UPDATE), so readying/draft are rejected before any
// field cleanup or job marking occurs.
func (s *Service) ResetBootstrap(ctx context.Context, tenantName string) error {
	tenantID, err := s.resolveTenantID(ctx, tenantName)
	if err != nil {
		return err
	}
	if err := s.DB.Transaction(func(tx *gorm.DB) error {
		// State transition first: validates state + acquires row lock.
		// draft/readying are rejected here → rollback, zero side effects.
		if err := s.transitionLifecycleWithTx(tx, tenantID, EventReset); err != nil {
			return fmt.Errorf("reset: %w", err)
		}

		// Clear bootstrap prerequisite and product fields.
		if err := resetBasePrereqs(tx, tenantID, lifecycle.ReasonOperatorReset); err != nil {
			return fmt.Errorf("reset: %w", err)
		}
		if err := tx.Model(&db.CpiTenant{}).Where("id = ?", tenantID).Updates(map[string]any{
			"pir_api_url":              "",
			"pir_api_destination_name": "",
		}).Error; err != nil {
			return fmt.Errorf("reset: clear bootstrap product fields: %w", err)
		}

		// Defensive: mark any stale running BASE jobs as failed.
		now := time.Now()
		if err := tx.Model(&db.TenantBootstrapJob{}).
			Where("cpi_tenant_id = ? AND layer = ? AND state = ?", tenantID, lifecycle.LayerBase, lifecycle.JobRunning).
			Updates(map[string]any{
				"state":        lifecycle.JobFailed,
				"failure_type": lifecycle.FailureRemoteSystemError,
				"ended_at":     &now,
				"error_detail": "reset by operator",
			}).Error; err != nil {
			return fmt.Errorf("reset: mark stale jobs failed: %w", err)
		}

		return nil
	}); err != nil {
		return err
	}
	// PIR binding cleared — invalidate cached CPI client (§5.2).
	s.CPI.Invalidate(tenantID)
	return nil
}

// ── BootstrapPreview ──────────────────────────────────────────────────────────

// BootstrapPreview is the read-only result of a PreviewBootstrap call.
// It describes what was found in the subscriber subaccount and what would
// happen during an apply.  Callers inspect InspectionResult.MissingItems for
// the list of resources that ApplyBootstrap would create.
type BootstrapPreview struct {
	TenantID         uint              `json:"tenantId"`
	InspectionResult *InspectionResult `json:"inspection"`
}

func buildPreview(tenant *db.CpiTenant, result *InspectionResult) *BootstrapPreview {
	return &BootstrapPreview{
		TenantID:         tenant.ID,
		InspectionResult: result,
	}
}

// ── Bootstrap goroutine ───────────────────────────────────────────────────────

// runBootstrap is the async apply phase.  It receives the InspectionResult
// already produced by the synchronous inspect phase in ApplyBootstrap — it
// does NOT re-run InspectCfSubaccount.
//
// runBootstrap must NOT be called directly — use ApplyBootstrap.
func (s *Service) runBootstrap(tenant *db.CpiTenant, jobID uint, cfToken string, result *InspectionResult) {
	ctx := context.Background()

	fail := func(failureType lifecycle.BootstrapFailureType, step, reason string) {
		state := lifecycle.JobFailed
		if failureType == lifecycle.FailureWaitingUserAction {
			state = lifecycle.JobWaitingUserAction
		}
		now := time.Now()
		// Job state and lifecycle transition are atomic: if either fails the
		// tenant stays in readying and the operator can use ResetBootstrap.
		if err := s.DB.Transaction(func(tx *gorm.DB) error {
			if err := tx.Model(&db.TenantBootstrapJob{}).Where("id = ?", jobID).Updates(map[string]any{
				"state":        state,
				"failure_type": failureType,
				"current_step": step,
				"ended_at":     &now,
				"error_detail": reason,
			}).Error; err != nil {
				return fmt.Errorf("update job state: %w", err)
			}
			return s.transitionLifecycleWithTx(tx, tenant.ID, EventBootstrapFailed)
		}); err != nil {
			s.L(ctx).Errorw("failed to record job failure; tenant may be stuck in readying",
				"component", "bootstrap", "tenant_id", tenant.ID, "jobID", jobID, "error", err)
		}
		// blocking_reason is display-only; persist best-effort outside the
		// transaction so its failure cannot roll back the critical state writes above.
		if err := s.DB.Model(&db.CpiTenant{}).Where("id = ?", tenant.ID).
			Update("blocking_reason", reason).Error; err != nil {
			s.L(ctx).Errorw("failed to persist blocking_reason",
				"component", "bootstrap", "tenant_id", tenant.ID, "jobID", jobID, "error", err)
		}
	}

	finish := func() {
		now := time.Now()
		if err := s.DB.Transaction(func(tx *gorm.DB) error {
			if err := tx.Model(&db.TenantBootstrapJob{}).Where("id = ?", jobID).Updates(map[string]any{
				"state":    lifecycle.JobFinished,
				"ended_at": &now,
			}).Error; err != nil {
				return fmt.Errorf("update job state: %w", err)
			}
			return s.transitionLifecycleWithTx(tx, tenant.ID, EventBootstrapFinished)
		}); err != nil {
			s.L(ctx).Errorw("failed to record job completion; tenant may be stuck in readying",
				"component", "bootstrap", "tenant_id", tenant.ID, "jobID", jobID, "error", err)
		}
	}

	setStep := func(step string) {
		if err := s.DB.Model(&db.TenantBootstrapJob{}).Where("id = ?", jobID).
			Update("current_step", step).Error; err != nil {
			s.L(ctx).Errorw("failed to update job step",
				"component", "bootstrap", "tenant_id", tenant.ID, "jobID", jobID, "step", step, "error", err)
		}
	}

	markReady := func(field string) {
		if err := s.DB.Model(&db.CpiTenant{}).Where("id = ?", tenant.ID).
			Update(field, lifecycle.PrereqReady).Error; err != nil {
			s.L(ctx).Errorw("failed to update prereq status",
				"component", "bootstrap", "tenant_id", tenant.ID, "field", field, "error", err)
		}
	}

	// ── Apply missing items ───────────────────────────────────────────────────

	bootstrapper, err := newBootstrapApplier(tenant, cfToken, result, s.ProviderDest)
	if err != nil {
		fail(lifecycle.FailureRemoteSystemError, "", fmt.Sprintf("build applier: %s", err))
		return
	}

	var credentialActions []credentialAction

	// ── BASE bootstrap: PIR only ─────────────────────────────────────────────

	// CHECK_PIR_API → create instance + service key if missing
	setStep(StepCheckPirApi)
	acts, err := bootstrapper.ensureInstanceAndKey(ctx, offeringPIR, planPirApi,
		instanceNamePirApi, keyNamePirApi,
		missingCodePirApi, &result.PirApiInstanceGUID, result,
		map[string]any{
			"grant-types":   []string{"client_credentials", "password"},
			"redirect-uris": []string{},
			"roles":         []string{"AuthGroup_IntegrationDeveloper", "WorkspacePackagesTransport"},
		})
	if err != nil {
		fail(lifecycle.FailureRemoteSystemError, StepCheckPirApi, err.Error())
		return
	}
	credentialActions = append(credentialActions, acts...)
	if result.PirApiInstanceGUID != "" {
		markReady("pir_api_status")
	}

	// Rule 3 (RFC 032 §5.4).
	s.invalidateTmsOnPirKeyChange(ctx, tenant.ID, acts)

	// ENSURE_PIR_PROVIDER_DEST → write CPIDELIVERY_PIR_{id} into provider Destination Service
	setStep(StepEnsurePirProviderDest)
	if s.ProviderDest == nil {
		fail(lifecycle.FailureRemoteSystemError, StepEnsurePirProviderDest,
			"ProviderDest is nil — provider Destination Service client was not injected at startup")
		return
	}
	provActs, err := bootstrapper.ensurePirProviderDestination(ctx, tenant, result)
	if err != nil {
		fail(lifecycle.FailureRemoteSystemError, StepEnsurePirProviderDest, err.Error())
		return
	}
	credentialActions = append(credentialActions, provActs...)
	// Destination written successfully — invalidate cached CPI client so the next
	// Get rebuilds with the new credentials (§5.2: write succeeds → must invalidate).
	s.CPI.Invalidate(tenant.ID)

	// Persist credential action log (audit-only; failure is best-effort).
	actsJSON, _ := json.Marshal(credentialActions)
	if err := s.DB.Model(&db.TenantBootstrapJob{}).Where("id = ?", jobID).
		Update("credential_actions", actsJSON).Error; err != nil {
		s.L(ctx).Errorw("failed to persist credential_actions",
			"component", "bootstrap", "tenant_id", tenant.ID, "jobID", jobID, "error", err)
	}

	// Persist provider-side PIR destination name on tenant.
	persistUpdates := map[string]any{
		"pir_api_destination_name": tenant.PirApiDestinationName,
		"pir_api_url":              tenant.PirApiUrl,
	}
	if err := s.DB.Model(&db.CpiTenant{}).Where("id = ?", tenant.ID).Updates(persistUpdates).Error; err != nil {
		fail(lifecycle.FailureRemoteSystemError, StepEnsurePirProviderDest,
			fmt.Sprintf("persist destination names: %s", err))
		return
	}

	finish()
}

// ── bootstrapApplier ─────────────────────────────────────────────────────────

// bootstrapApplier performs the mutation phase of a bootstrap job.
// It is constructed after the read-only InspectCfSubaccount phase completes.
type bootstrapApplier struct {
	cfClient     *cf.CFClient
	tenant       *db.CpiTenant
	orgGUID      string
	spaceGUID    string
	result       *InspectionResult
	providerDest *cf.DestinationServiceClient // provider-side Destination Service for CPIDELIVERY_* destinations
}

type credentialAction struct {
	DestinationName string `json:"destinationName"`
	ActionType      string `json:"actionType"` // "created" | "updated" | "skipped"
}

func newBootstrapApplier(tenant *db.CpiTenant, cfToken string, result *InspectionResult, providerDest *cf.DestinationServiceClient) (*bootstrapApplier, error) {
	cfcl, err := cf.NewCFClient(tenant.CfApiURL(), cfToken)
	if err != nil {
		return nil, fmt.Errorf("bootstrapApplier: CF client: %w", err)
	}
	return &bootstrapApplier{
		cfClient:     cfcl,
		tenant:       tenant,
		orgGUID:      result.OrgGUID,
		spaceGUID:    tenant.CfSpace,
		result:       result,
		providerDest: providerDest,
	}, nil
}

// ensureServiceInstance creates a managed service instance if one does not yet
// exist.  Returns the instance GUID (existing or newly created).
//
// Lookup is by instanceName (not by plan) so that cpi-delivery's dedicated
// instance is found unambiguously, even if other instances of the same plan
// exist in the subscriber's space.
//
// parameters is forwarded verbatim to the CF service broker (equivalent to
// `cf create-service … -c '{…}'`).  Pass nil when no parameters are required.
func (b *bootstrapApplier) ensureServiceInstance(ctx context.Context, offering, plan, instanceName string, parameters map[string]any) (string, error) {
	// Look up the cpi-delivery–owned instance by its fixed name.
	existing, err := b.cfClient.GetServiceInstanceByName(ctx, b.spaceGUID, instanceName)
	if err != nil {
		return "", fmt.Errorf("check instance (name=%s): %w", instanceName, err)
	}
	if existing != nil {
		return existing.GUID, nil
	}

	planGUID, err := b.cfClient.GetServicePlanGUID(ctx, b.orgGUID, offering, plan)
	if err != nil {
		return "", fmt.Errorf("get plan GUID (offering=%s, plan=%s): %w", offering, plan, err)
	}

	guid, err := b.cfClient.CreateManagedServiceInstance(ctx, b.spaceGUID, planGUID, instanceName, parameters)
	if err != nil {
		return "", fmt.Errorf("create instance %q: %w", instanceName, err)
	}
	return guid, nil
}

// ensureInstanceAndKey creates a service instance (if missing) and a service
// key (if missing) for the given offering/plan.  Updates result.ServiceKeyGUIDs.
// Returns the credential actions taken.
//
// parameters is forwarded to the CF service broker on instance creation.
// Pass nil when no broker parameters are required.
func (b *bootstrapApplier) ensureInstanceAndKey(
	ctx context.Context,
	offering, plan string,
	instanceName, keyName string,
	missingCode string,
	instanceGUIDPtr *string,
	result *InspectionResult,
	parameters map[string]any,
) ([]credentialAction, error) {
	// Ensure instance exists.
	if *instanceGUIDPtr == "" {
		guid, err := b.ensureServiceInstance(ctx, offering, plan, instanceName, parameters)
		if err != nil {
			return nil, err
		}
		*instanceGUIDPtr = guid
	}
	instanceGUID := *instanceGUIDPtr

	// Ensure service key exists.
	if _, hasKey := result.ServiceKeyGUIDs[instanceGUID]; hasKey {
		return nil, nil // already present; nothing to do
	}

	keyGUID, err := b.cfClient.CreateServiceKey(ctx, instanceGUID, keyName)
	if err != nil {
		return nil, fmt.Errorf("create service key (%s): %w", missingCode, err)
	}
	result.ServiceKeyGUIDs[instanceGUID] = keyGUID

	return []credentialAction{{DestinationName: keyName, ActionType: "created"}}, nil
}

// ensurePirProviderDestination writes CPIDELIVERY_PIR_{id} into the provider-side
// Destination Service.  This is the only provider destination written by the BASE
// bootstrap; CPIDELIVERY_CAS_{id} is written by the TMS extension bootstrap.
func (b *bootstrapApplier) ensurePirProviderDestination(ctx context.Context, tenant *db.CpiTenant, result *InspectionResult) ([]credentialAction, error) {
	if b.providerDest == nil {
		return nil, fmt.Errorf("ensurePirProviderDestination: ProviderDest is nil")
	}

	tenant.PirApiDestinationName = fmt.Sprintf("CPIDELIVERY_PIR_%d", tenant.ID)

	if result.PirApiInstanceGUID == "" {
		return nil, fmt.Errorf("ensurePirProviderDestination: PIR API instance not found")
	}
	pirKeyGUID, ok := result.ServiceKeyGUIDs[result.PirApiInstanceGUID]
	if !ok {
		return nil, fmt.Errorf("ensurePirProviderDestination: no service key GUID for PIR instance %q", result.PirApiInstanceGUID)
	}
	pirCreds, err := b.cfClient.GetServiceKeyCredentials(ctx, pirKeyGUID)
	if err != nil {
		return nil, fmt.Errorf("get PIR api key credentials for provider dest: %w", err)
	}
	pirDest, err := buildOAuthDestination(tenant.PirApiDestinationName, nil, tenant.ID, pirCreds)
	if err != nil {
		return nil, err
	}
	if err := b.providerDest.UpsertDestination(ctx, pirDest); err != nil {
		return nil, fmt.Errorf("upsert provider dest %q: %w", pirDest.Name, err)
	}
	if pirDest.URL == "" {
		return nil, fmt.Errorf("ensurePirProviderDestination: PIR destination %q has empty URL", pirDest.Name)
	}
	tenant.PirApiUrl = pirDest.URL

	return []credentialAction{{DestinationName: pirDest.Name, ActionType: "upserted"}}, nil
}

// transportModuleURL appends the fixed CPI Transport Module path to a PIR api
// root URL.  CAS reads the CloudIntegration destination and calls this endpoint
// to hand off the assembled MTAR for transport.
func transportModuleURL(rootURL string) string {
	// Trim any trailing slash before appending the fixed path.
	for len(rootURL) > 0 && rootURL[len(rootURL)-1] == '/' {
		rootURL = rootURL[:len(rootURL)-1]
	}
	return rootURL + "/api/1.0/transportmodule/Transport"
}

// buildOAuthDestination constructs a cf.Destination for OAuth2ClientCredentials
// authentication from a service key credentials map.
//
// SAP BTP service key credential structures vary by service:
//   - it-rt/api nests everything under "oauth":
//     {"oauth": {"url": "<service>", "tokenurl": "<token>", "clientid": "...", "clientsecret": "..."}}
//   - content-agent uses top-level "url" + "uaa" nested OAuth fields:
//     {"url": "<service>", "uaa": {"clientid": "...", "clientsecret": "...", "url": "<token-base>"}}
//
// Resolution order: flat top-level → "uaa" nested → "oauth" nested.
//
// urlTransform is an optional function applied to the resolved service URL before it
// is written to the destination.  Pass nil to use the credential URL as-is.
//
// Returns an error if required credential fields cannot be resolved.
func buildOAuthDestination(name string, urlTransform func(string) string, tenantID uint, creds map[string]any) (cf.Destination, error) {
	// Service base URL: top-level "url" (preferred) or "uri".
	rawURL, _ := creds["url"].(string)
	if rawURL == "" {
		rawURL, _ = creds["uri"].(string)
	}

	// OAuth fields: try flat top-level first, then fall back to nested "uaa".
	tokenURL, _ := creds["tokenurl"].(string)
	clientID, _ := creds["clientid"].(string)
	clientSecret, _ := creds["clientsecret"].(string)

	if tokenURL == "" || clientID == "" || clientSecret == "" {
		if uaa, ok := creds["uaa"].(map[string]any); ok {
			if tokenURL == "" {
				tokenURL, _ = uaa["tokenurl"].(string)
				if tokenURL == "" {
					// content-agent puts the UAA base URL in uaa.url (no tokenurl field).
					tokenURL, _ = uaa["url"].(string)
				}
			}
			if clientID == "" {
				clientID, _ = uaa["clientid"].(string)
			}
			if clientSecret == "" {
				clientSecret, _ = uaa["clientsecret"].(string)
			}
		}
	}

	// it-rt/api nests url + tokenurl + clientid + clientsecret under "oauth".
	if rawURL == "" || tokenURL == "" || clientID == "" || clientSecret == "" {
		if oauth, ok := creds["oauth"].(map[string]any); ok {
			if rawURL == "" {
				rawURL, _ = oauth["url"].(string)
			}
			if tokenURL == "" {
				tokenURL, _ = oauth["tokenurl"].(string)
			}
			if clientID == "" {
				clientID, _ = oauth["clientid"].(string)
			}
			if clientSecret == "" {
				clientSecret, _ = oauth["clientsecret"].(string)
			}
		}
	}

	if rawURL == "" || tokenURL == "" || clientID == "" || clientSecret == "" {
		return cf.Destination{}, fmt.Errorf(
			"build destination %q: incomplete service key credentials (url=%v tokenurl=%v clientid=%v clientsecret=%v)",
			name, rawURL != "", tokenURL != "", clientID != "", clientSecret != "",
		)
	}

	// Service key UAA credentials often supply only the base host without the
	// /oauth/token path (e.g. content-agent uaa.url).  Normalise before writing
	// so that the BTP Destination Service entry is always a valid token endpoint.
	tokenURL = cf.NormaliseTokenURL(tokenURL)

	destURL := rawURL
	if urlTransform != nil {
		destURL = urlTransform(rawURL)
	}

	return cf.Destination{
		Name:                name,
		Description:         fmt.Sprintf("DO NOT MODIFY. %s for tenant %d. Created by cpi-delivery bootstrap.", name, tenantID),
		Type:                "HTTP",
		URL:                 destURL,
		Authentication:      "OAuth2ClientCredentials",
		ProxyType:           "Internet",
		TokenServiceURL:     tokenURL,
		TokenServiceURLType: "Dedicated",
		ClientId:            clientID,
		ClientSecret:        clientSecret,
	}, nil
}

// ── Helpers ───────────────────────────────────────────────────────────────────

// resetBasePrereqs clears BASE layer detail statuses to missing and sets blocking_reason.
// Called by ApplyBootstrap (Phase 3, reason="") and ResetBootstrap (reason=lifecycle.ReasonOperatorReset).
func resetBasePrereqs(tx *gorm.DB, tenantID uint, blockingReason string) error {
	return tx.Model(&db.CpiTenant{}).Where("id = ?", tenantID).Updates(map[string]any{
		"blocking_reason": blockingReason,
		"pir_api_status":  lifecycle.PrereqMissing,
	}).Error
}

// failPhase2 atomically rolls back LifecycleState and writes blocking_reason
// when Phase 2 (synchronous inspect) fails.
func (s *Service) failPhase2(tenantID uint, reason string) {
	if err := s.DB.Transaction(func(tx *gorm.DB) error {
		if err := s.transitionLifecycleWithTx(tx, tenantID, EventBootstrapFailed); err != nil {
			return err
		}
		return tx.Model(&db.CpiTenant{}).Where("id = ?", tenantID).
			Update("blocking_reason", reason).Error
	}); err != nil {
		s.Logger.Errorw("failPhase2: rollback failed; tenant may be stuck in readying until restart recovery",
			"component", "bootstrap", "tenant_id", tenantID, "reason", reason, "error", err)
	}
}

// invalidateTmsOnPirKeyChange implements Rule 3 (RFC 032 §5.4): if a PIR key
// was newly created during bootstrap (old key deleted externally), the
// subscriber-side CloudIntegration destination holds stale credentials. Attempt
// to transition bootstrapped → node_confirmed with reason PIR_KEY_CHANGED. The
// state machine rejects non-bootstrapped states, which is expected (no stale
// destination in earlier states). Rule 3 never aborts BASE bootstrap.
func (s *Service) invalidateTmsOnPirKeyChange(ctx context.Context, tenantID uint, acts []credentialAction) {
	pirKeyCreated := false
	for _, a := range acts {
		if a.ActionType == "created" {
			pirKeyCreated = true
			break
		}
	}
	if !pirKeyCreated {
		return
	}
	if err := s.DB.Transaction(func(tx *gorm.DB) error {
		if err := s.transitionTmsWithTx(tx, tenantID, TmsEventInvalidated); err != nil {
			return err
		}
		return tx.Model(&db.CpiTenant{}).Where("id = ?", tenantID).
			Update("tms_blocking_reason", lifecycle.TmsReasonPirKeyChanged).Error
	}); err != nil {
		// TmsEventInvalidated only has an edge from bootstrapped → node_confirmed.
		// Other states (not_started, node_confirmed) are rejected by the state machine,
		// meaning no stale CloudIntegration destination exists — safe to ignore.
		// bootstrapping is impossible here due to mutual exclusion (Phase 1 checks).
		s.L(ctx).Debugw("rule 3: PIR key recreated but TMS invalidation not applicable",
			"component", "bootstrap", "tenant_id", tenantID, "info", err)
	}
}

func newInspector(tenant *db.CpiTenant, cfToken string) (*TenantInspector, error) {
	return NewTenantInspector(tenant.CfApiURL(), cfToken)
}
