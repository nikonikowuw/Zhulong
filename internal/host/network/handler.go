package network

import (
	"net"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
	"github.com/nikonikowuw/Zhulong/internal/platform/httputil"
)

// SessionValidator reports whether the incoming request carries a valid authenticated session.
type SessionValidator func(c *gin.Context) bool

// ActionStatusResponse describes the outcome of a confirm or rollback operation.
type ActionStatusResponse struct {
	Status string `json:"status"`
}

// Handler handles HTTP requests for system network configuration.
type Handler struct {
	service           *NetworkService
	sessionValidator  SessionValidator
	publicRateLimiter gin.HandlerFunc
}

// NewHandler creates a new network Handler.
func NewHandler(service *NetworkService) *Handler {
	return &Handler{service: service}
}

func (h *Handler) setSessionValidator(fn SessionValidator) {
	h.sessionValidator = fn
}

func (h *Handler) setPublicRateLimiter(mw gin.HandlerFunc) {
	h.publicRateLimiter = mw
}

// RegisterProtectedRoutes mounts endpoints requiring authentication.
func (h *Handler) RegisterProtectedRoutes(rg *gin.RouterGroup) {
	group := rg.Group("/system/network")
	group.GET("/interfaces", h.ListInterfaces)
	group.POST("/interfaces/:name/apply", h.ApplyConfig)
	group.GET("/status", h.GetStatus)
	group.POST("/ping", h.Ping)
}

// RegisterRoutes implements the app.RouteRegistrar interface for protected routes.
func (h *Handler) RegisterRoutes(rg *gin.RouterGroup) {
	h.RegisterProtectedRoutes(rg)
}

type publicNetworkRegistrar struct {
	handler *Handler
}

func (r *publicNetworkRegistrar) RegisterRoutes(rg *gin.RouterGroup) {
	r.handler.RegisterPublicRoutes(rg)
}

// PublicRouteRegistrar returns a RouteRegistrar for public network endpoints.
func (h *Handler) PublicRouteRegistrar() RouteRegistrar {
	return &publicNetworkRegistrar{handler: h}
}

// RegisterPublicRoutes mounts endpoints that can be accessed with a valid confirmation token
// or an authenticated session.
func (h *Handler) RegisterPublicRoutes(rg *gin.RouterGroup) {
	group := rg.Group("/system/network")
	if h.publicRateLimiter != nil {
		group.Use(h.publicRateLimiter)
	}

	// Confirmation and rollback accept either a one-time token or an authenticated session.
	group.POST("/confirm", h.Confirm)
	group.POST("/rollback", h.Rollback)
}

// ListInterfaces godoc
// @Summary      List physical network interfaces
// @Description  Queries physical interfaces, marking the current one only when identified unambiguously.
// @Tags         network
// @Produce      json
// @Success      200  {object}  httputil.Response{data=[]InterfaceInfo}
// @Failure      500  {object}  httputil.Response
// @Router       /system/network/interfaces [get]
func (h *Handler) ListInterfaces(c *gin.Context) {
	origin := RequestOrigin{
		Host:     c.Request.Host,
		ClientIP: c.ClientIP(),
	}
	if localAddr, ok := c.Request.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		origin.LocalAddr = localAddr.String()
	}
	if origin.LocalAddr == "" {
		origin.LocalAddr = origin.Host
	}

	ifaces, err := h.service.ListInterfaces(c.Request.Context(), origin)
	if err != nil {
		httputil.WriteError(c, err)
		return
	}
	httputil.Success(c, ifaces)
}

// ApplyConfig godoc
// @Summary      Apply interface configuration
// @Description  Arms a two-phase watchdog transaction, returns a confirmation token and starts delayed reconfiguration
// @Tags         network
// @Accept       json
// @Produce      json
// @Param        name  path      string           true  "Interface identifier, e.g. eth0"
// @Param        body  body      InterfaceConfig  true  "Configuration payload"
// @Success      200   {object}  httputil.Response{data=ApplyResponse}
// @Failure      400   {object}  httputil.Response
// @Failure      403   {object}  httputil.Response
// @Failure      404   {object}  httputil.Response
// @Failure      409   {object}  httputil.Response
// @Failure      422   {object}  httputil.Response
// @Failure      500   {object}  httputil.Response
// @Router       /system/network/interfaces/{name}/apply [post]
func (h *Handler) ApplyConfig(c *gin.Context) {
	iface := c.Param("name")

	var req InterfaceConfig
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.HandleBindError(c, err)
		return
	}

	resp, err := h.service.ApplyConfig(c.Request.Context(), iface, req, c.Request.Host)
	if err != nil {
		httputil.WriteError(c, err)
		return
	}

	httputil.Success(c, resp)
}

// extractToken reads the confirmation token from the JSON body, header, or query string.
// Preferring the body/header keeps secrets out of plaintext request URLs when clients send them there.
func extractToken(c *gin.Context) string {
	var req ConfirmRequest
	if err := c.ShouldBindJSON(&req); err == nil {
		if token := strings.TrimSpace(req.Token); token != "" {
			return token
		}
	}

	if token := strings.TrimSpace(c.GetHeader("X-Confirm-Token")); token != "" {
		return token
	}

	return strings.TrimSpace(c.Query("token"))
}

func (h *Handler) hasValidSession(c *gin.Context) bool {
	if h.sessionValidator == nil {
		return false
	}
	return h.sessionValidator(c)
}

func errTokenRequired() error {
	return apperr.New(
		apperr.KindPermissionDenied,
		"TOKEN_REQUIRED",
		"Authentication or valid confirmation token required",
		nil,
	)
}

// Confirm godoc
// @Summary      Confirm network trial configuration
// @Description  Solidifies the trial configuration and disarms the watchdog timer. Accepts a session or token.
// @Tags         network
// @Accept       json
// @Produce      json
// @Param        token  query     string          false  "Confirmation token"
// @Param        body   body      ConfirmRequest  false  "Confirmation token payload"
// @Success      200    {object}  httputil.Response{data=ActionStatusResponse}
// @Failure      403    {object}  httputil.Response
// @Failure      404    {object}  httputil.Response
// @Failure      409    {object}  httputil.Response
// @Failure      429    {object}  httputil.Response
// @Router       /system/network/confirm [post]
func (h *Handler) Confirm(c *gin.Context) {
	token := extractToken(c)
	var err error
	switch {
	case token != "":
		err = h.service.Confirm(c.Request.Context(), token)
	case h.hasValidSession(c):
		err = h.service.ConfirmBySession(c.Request.Context())
	default:
		err = errTokenRequired()
	}
	if err != nil {
		httputil.WriteError(c, err)
		return
	}

	httputil.Success(c, ActionStatusResponse{Status: "confirmed"})
}

// Rollback godoc
// @Summary      Rollback network trial configuration
// @Description  Cancels the trial configuration and restores the previous state. Accepts a session or token.
// @Tags         network
// @Accept       json
// @Produce      json
// @Param        token  query     string           false  "Confirmation token"
// @Param        body   body      RollbackRequest  false  "Rollback payload"
// @Success      200    {object}  httputil.Response{data=ActionStatusResponse}
// @Failure      403    {object}  httputil.Response
// @Failure      404    {object}  httputil.Response
// @Failure      409    {object}  httputil.Response
// @Failure      429    {object}  httputil.Response
// @Failure      500    {object}  httputil.Response
// @Router       /system/network/rollback [post]
func (h *Handler) Rollback(c *gin.Context) {
	token := extractToken(c)
	var err error
	switch {
	case token != "":
		err = h.service.Rollback(c.Request.Context(), token)
	case h.hasValidSession(c):
		err = h.service.RollbackBySession(c.Request.Context())
	default:
		err = errTokenRequired()
	}
	if err != nil {
		httputil.WriteError(c, err)
		return
	}

	httputil.Success(c, ActionStatusResponse{Status: "rolled_back"})
}

// GetStatus godoc
// @Summary      Get active network transaction status
// @Description  Returns active watchdog transaction state if a network trial is currently running, or null when idle.
// @Tags         network
// @Produce      json
// @Success      200  {object}  httputil.Response{data=TransactionState}
// @Router       /system/network/status [get]
func (h *Handler) GetStatus(c *gin.Context) {
	httputil.Success(c, h.service.GetTransactionStatus())
}

// Ping godoc
// @Summary      Probe network target connectivity
// @Description  Performs lightweight ICMP ping probe against gateway or IP address
// @Tags         network
// @Accept       json
// @Produce      json
// @Param        body  body      PingRequest  true  "Ping request payload"
// @Success      200   {object}  httputil.Response{data=PingResponse}
// @Failure      400   {object}  httputil.Response
// @Failure      422   {object}  httputil.Response
// @Router       /system/network/ping [post]
func (h *Handler) Ping(c *gin.Context) {
	var req PingRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.HandleBindError(c, err)
		return
	}

	resp, err := h.service.Ping(c.Request.Context(), req.Target)
	if err != nil {
		httputil.WriteError(c, err)
		return
	}

	httputil.Success(c, resp)
}
