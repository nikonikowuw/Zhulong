package alertpush

// HTTP route registration and CRUD/test handlers for alert destinations.

import (
	"errors"
	"fmt"
	"strings"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	audithttp "github.com/nikonikowuw/Zhulong/internal/modules/audit/http"
	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
	"github.com/nikonikowuw/Zhulong/internal/platform/httpmiddleware"
	"github.com/nikonikowuw/Zhulong/internal/platform/httputil"
)

const (
	DefaultTestRateLimitPerMin = 30
	DefaultTestRateLimitBurst  = 10

	maxAuditTargetNameLen = 64
)

var errTestTargetStoreFailure = errors.New("load test destination from store")

// Handler implements HTTP REST API for alert destinations.
type Handler struct {
	service     *Service
	store       *Store
	testLimiter *httpmiddleware.IPRateLimiter
	logger      *zap.Logger
}

// NewHandler constructs a Handler with default connectivity-test rate limiting.
func NewHandler(service *Service, store *Store, logger *zap.Logger) *Handler {
	return NewHandlerWithTestLimiter(service, store, defaultTestRateLimiter(), logger)
}

// NewHandlerWithTestLimiter constructs a Handler with a caller-supplied test rate limiter.
func NewHandlerWithTestLimiter(
	service *Service,
	store *Store,
	testLimiter *httpmiddleware.IPRateLimiter,
	logger *zap.Logger,
) *Handler {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Handler{
		service:     service,
		store:       store,
		testLimiter: testLimiter,
		logger:      logger.Named("alertpush.handler"),
	}
}

func defaultTestRateLimiter() *httpmiddleware.IPRateLimiter {
	return httpmiddleware.NewIPRateLimiter(httpmiddleware.RateLimitConfig{
		PerMinute:                DefaultTestRateLimitPerMin,
		Burst:                    DefaultTestRateLimitBurst,
		ProcessRequestsPerMinute: DefaultTestRateLimitPerMin * 4,
		ProcessMaxInFlight:       16,
		PerIPCode:                CodeAlertTestRateLimited,
		BudgetExhaustedCode:      CodeAlertTestRateLimited,
		ConcurrencyLimitCode:     CodeAlertTestRateLimited,
		LogScope:                 "alert push test",
	})
}

func (h *Handler) allowLoopback() bool {
	return h.service != nil && h.service.config.AllowLoopback
}

// RegisterRoutes registers the protected CRUD routes.
func (h *Handler) RegisterRoutes(rg *gin.RouterGroup) {
	group := rg.Group("/alert-destinations")
	{
		group.GET("", h.List)
		group.POST("", h.Create)
		group.PUT("/:id", h.Update)
		group.DELETE("/:id", h.Delete)
		group.POST("/:id/enable", h.Enable)
		group.POST("/:id/disable", h.Disable)
		group.POST("/test", httpmiddleware.RateLimit(h.testLimiter, h.logger), h.Test)
	}
}

// List godoc
// @Summary      List alert destinations
// @Description  Returns list of configured alert push destinations with real-time operational status.
// @Tags         alertpush
// @Produce      json
// @Success      200  {object}  httputil.Response{data=AlertDestinationListResponse}
// @Failure      401  {object}  httputil.Response
// @Failure      500  {object}  httputil.Response
// @Router       /alert-destinations [get]
func (h *Handler) List(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	items, err := h.store.List(c.Request.Context())
	if err != nil {
		httputil.WriteError(
			c,
			apperr.Internal("INTERNAL_ERROR", "Failed to list alert destinations", err),
		)
		return
	}

	responses := make([]AlertDestinationResponse, len(items))
	for i, dest := range items {
		status := h.service.dispatcher.GetStatus(dest.ID, dest.Enabled)
		resp, err := h.toResponse(dest, status)
		if err != nil {
			httputil.WriteError(c, apperr.Internal("INTERNAL_ERROR", "Failed to project destination", err))
			return
		}
		responses[i] = resp
	}

	httputil.Success(c, AlertDestinationListResponse{Items: responses})
}

// Create godoc
// @Summary      Create alert destination
// @Description  Creates a new webhook or mqtt alert destination.
// @Tags         alertpush
// @Accept       json
// @Produce      json
// @Param        payload  body      CreateAlertDestinationRequest  true  "Destination configuration"
// @Success      200      {object}  httputil.Response{data=AlertDestinationResponse}
// @Failure      400      {object}  httputil.Response
// @Failure      401      {object}  httputil.Response
// @Failure      409      {object}  httputil.Response
// @Failure      422      {object}  httputil.Response
// @Failure      500      {object}  httputil.Response
// @Router       /alert-destinations [post]
func (h *Handler) Create(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	audithttp.Tag(
		c,
		ActionAlertDestinationCreate,
		"destination:new",
		"Create alert destination",
	)

	var req CreateAlertDestinationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.HandleBindError(c, err)
		return
	}

	if safeName := sanitizeAuditName(req.Name); safeName != "" {
		audithttp.TagTarget(c, "destination:"+safeName)
		audithttp.TagDetail(c, "Create alert destination "+safeName)
	}

	ctx := c.Request.Context()
	dest, secretRaw, err := h.parseCreateRequest(req)
	if err != nil {
		h.writeValidationError(c, err)
		return
	}

	if err := h.service.Create(ctx, dest, secretRaw); err != nil {
		if errors.Is(err, ErrDestinationNameConflict) {
			httputil.WriteError(
				c,
				apperr.Conflict(CodeAlertDestinationNameConflict, "Destination name already exists", err),
			)
			return
		}
		if errors.Is(err, ErrClientIDConflict) {
			httputil.WriteError(
				c,
				apperr.Conflict(CodeAlertDestinationClientIDConflict, "MQTT ClientID already exists", err),
			)
			return
		}
		if errors.Is(err, ErrMaxDestinationsReached) {
			httputil.WriteError(
				c,
				apperr.Invalid(
					CodeAlertMaxDestinationsReached,
					fmt.Sprintf("Maximum destination limit (%d) reached", MaxDestinations),
					err,
				),
			)
			return
		}
		h.writeValidationError(c, err)
		return
	}

	audithttp.TagTarget(c, "destination:"+dest.ID)

	status := h.service.dispatcher.GetStatus(dest.ID, dest.Enabled)
	resp, err := h.toResponse(dest, status)
	if err != nil {
		httputil.WriteError(c, apperr.Internal("INTERNAL_ERROR", "Failed to project destination", err))
		return
	}
	httputil.Success(c, resp)
}

// Update godoc
// @Summary      Update alert destination
// @Description  Updates an existing destination configuration.
// @Tags         alertpush
// @Accept       json
// @Produce      json
// @Param        id       path      string                         true  "Destination ID"
// @Param        payload  body      UpdateAlertDestinationRequest  true  "Update payload"
// @Success      200      {object}  httputil.Response{data=AlertDestinationResponse}
// @Failure      400      {object}  httputil.Response
// @Failure      401      {object}  httputil.Response
// @Failure      404      {object}  httputil.Response
// @Failure      409      {object}  httputil.Response
// @Failure      422      {object}  httputil.Response
// @Failure      500      {object}  httputil.Response
// @Router       /alert-destinations/{id} [put]
func (h *Handler) Update(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	id := c.Param("id")
	audithttp.Tag(
		c,
		ActionAlertDestinationUpdate,
		"destination:"+id,
		"Update alert destination "+id,
	)

	var req UpdateAlertDestinationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.HandleBindError(c, err)
		return
	}

	ctx := c.Request.Context()
	existing, err := h.store.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, ErrDestinationNotFound) {
			httputil.WriteError(
				c,
				apperr.NotFound(CodeAlertDestinationNotFound, "Alert destination not found", err),
			)
			return
		}
		httputil.WriteError(c, apperr.Internal("INTERNAL_ERROR", "Failed to get destination", err))
		return
	}

	params, err := h.parseUpdateRequest(existing, req)
	if err != nil {
		h.writeValidationError(c, err)
		return
	}

	if err := h.service.Update(ctx, existing, params); err != nil {
		if errors.Is(err, ErrDestinationNameConflict) {
			httputil.WriteError(
				c,
				apperr.Conflict(CodeAlertDestinationNameConflict, "Destination name already exists", err),
			)
			return
		}
		if errors.Is(err, ErrClientIDConflict) {
			httputil.WriteError(
				c,
				apperr.Conflict(CodeAlertDestinationClientIDConflict, "MQTT ClientID already exists", err),
			)
			return
		}
		h.writeValidationError(c, err)
		return
	}

	status := h.service.dispatcher.GetStatus(existing.ID, existing.Enabled)
	resp, err := h.toResponse(existing, status)
	if err != nil {
		httputil.WriteError(c, apperr.Internal("INTERNAL_ERROR", "Failed to project destination", err))
		return
	}
	httputil.Success(c, resp)
}

// Delete godoc
// @Summary      Delete alert destination
// @Description  Removes an alert destination by ID.
// @Tags         alertpush
// @Produce      json
// @Param        id   path      string  true  "Destination ID"
// @Success      200  {object}  httputil.Response
// @Failure      401  {object}  httputil.Response
// @Failure      404  {object}  httputil.Response
// @Failure      500  {object}  httputil.Response
// @Router       /alert-destinations/{id} [delete]
func (h *Handler) Delete(c *gin.Context) {
	id := c.Param("id")
	audithttp.Tag(
		c,
		ActionAlertDestinationDelete,
		"destination:"+id,
		"Delete alert destination "+id,
	)

	if err := h.service.Delete(c.Request.Context(), id); err != nil {
		if errors.Is(err, ErrDestinationNotFound) {
			httputil.WriteError(
				c,
				apperr.NotFound(CodeAlertDestinationNotFound, "Alert destination not found", err),
			)
			return
		}
		httputil.WriteError(c, apperr.Internal("INTERNAL_ERROR", "Failed to delete destination", err))
		return
	}
	httputil.Success(c, nil)
}

// Enable godoc
// @Summary      Enable alert destination
// @Description  Enables an alert destination.
// @Tags         alertpush
// @Produce      json
// @Param        id   path      string  true  "Destination ID"
// @Success      200  {object}  httputil.Response{data=AlertDestinationResponse}
// @Failure      401  {object}  httputil.Response
// @Failure      404  {object}  httputil.Response
// @Failure      500  {object}  httputil.Response
// @Router       /alert-destinations/{id}/enable [post]
func (h *Handler) Enable(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	id := c.Param("id")
	audithttp.Tag(
		c,
		ActionAlertDestinationEnable,
		"destination:"+id,
		"Enable alert destination "+id,
	)

	h.setDestinationEnabled(c, id, true)
}

// Disable godoc
// @Summary      Disable alert destination
// @Description  Disables an alert destination.
// @Tags         alertpush
// @Produce      json
// @Param        id   path      string  true  "Destination ID"
// @Success      200  {object}  httputil.Response{data=AlertDestinationResponse}
// @Failure      401  {object}  httputil.Response
// @Failure      404  {object}  httputil.Response
// @Failure      500  {object}  httputil.Response
// @Router       /alert-destinations/{id}/disable [post]
func (h *Handler) Disable(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	id := c.Param("id")
	audithttp.Tag(
		c,
		ActionAlertDestinationDisable,
		"destination:"+id,
		"Disable alert destination "+id,
	)

	h.setDestinationEnabled(c, id, false)
}

func (h *Handler) setDestinationEnabled(c *gin.Context, id string, enabled bool) {
	ctx := c.Request.Context()
	if err := h.service.SetEnabled(ctx, id, enabled); err != nil {
		if errors.Is(err, ErrDestinationNotFound) {
			httputil.WriteError(
				c,
				apperr.NotFound(CodeAlertDestinationNotFound, "Alert destination not found", err),
			)
			return
		}
		httputil.WriteError(
			c,
			apperr.Internal("INTERNAL_ERROR", "Failed to update destination enabled state", err),
		)
		return
	}

	dest, err := h.store.GetByID(ctx, id)
	if err != nil {
		httputil.WriteError(c, apperr.Internal("INTERNAL_ERROR", "Failed to load destination", err))
		return
	}
	status := h.service.dispatcher.GetStatus(id, enabled)
	resp, err := h.toResponse(dest, status)
	if err != nil {
		httputil.WriteError(c, apperr.Internal("INTERNAL_ERROR", "Failed to project destination", err))
		return
	}
	httputil.Success(c, resp)
}

// Test godoc
// @Summary      Test alert destination connectivity
// @Description  Validates connectivity for draft or saved destinations.
// @Tags         alertpush
// @Accept       json
// @Produce      json
// @Param        payload  body      TestAlertDestinationRequest  true  "Test parameters"
// @Success      200      {object}  httputil.Response{data=TestAlertDestinationResponse}
// @Failure      400      {object}  httputil.Response
// @Failure      401      {object}  httputil.Response
// @Failure      404      {object}  httputil.Response
// @Failure      422      {object}  httputil.Response
// @Failure      429      {object}  httputil.Response
// @Failure      500      {object}  httputil.Response
// @Router       /alert-destinations/test [post]
func (h *Handler) Test(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	audithttp.Tag(
		c,
		ActionAlertDestinationTest,
		"test",
		"Test alert destination connectivity",
	)

	var req TestAlertDestinationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.HandleBindError(c, err)
		return
	}

	if req.ID != "" {
		audithttp.TagTarget(c, "destination:"+req.ID)
	} else if ch := strings.TrimSpace(req.ChannelType); ch != "" {
		audithttp.TagTarget(c, "test:"+ch)
	}

	ctx := c.Request.Context()
	dest, secretRaw, isDraft, err := h.resolveTestTarget(ctx, req)
	if err != nil {
		if errors.Is(err, ErrDestinationNotFound) {
			httputil.WriteError(
				c,
				apperr.NotFound(CodeAlertDestinationNotFound, "Alert destination not found", err),
			)
			return
		}
		if errors.Is(err, errTestTargetStoreFailure) {
			httputil.WriteError(c, apperr.Internal("INTERNAL_ERROR", "Failed to get destination", err))
			return
		}
		h.writeValidationError(c, err)
		return
	}

	res, err := h.service.TestWithOptions(ctx, dest, secretRaw, !isDraft)
	if err != nil {
		h.writeValidationError(c, err)
		return
	}

	if !res.OK {
		reason := res.Reason
		if reason == "" {
			reason = "connectivity test failed"
		}
		audithttp.TagError(c, "ALERT_TEST_FAILED", reason)
	}

	httputil.Success(c, TestAlertDestinationResponse{
		OK:        res.OK,
		LatencyMs: res.LatencyMs,
		Reason:    res.Reason,
	})
}
