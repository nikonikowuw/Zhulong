package auth

import (
	"errors"
	"fmt"

	"github.com/gin-gonic/gin"
	"github.com/nikonikowuw/Zhulong/internal/modules/audit"
	audithttp "github.com/nikonikowuw/Zhulong/internal/modules/audit/http"
	"github.com/nikonikowuw/Zhulong/internal/platform/httputil"
)

// Handler handles HTTP requests for authentication and identity.
type Handler struct {
	service AuthService
}

// NewHandler constructs an authentication HTTP Handler.
func NewHandler(service AuthService) *Handler {
	return &Handler{service: service}
}

// RegisterRoutes mounts auth endpoints onto the provided gin.RouterGroup.
//
// init and login declare their audit intent before HandleJSON binds the body, so
// a malformed or rejected payload still leaves a record. logout is tagged
// directly because it has no request body.
func (h *Handler) RegisterRoutes(rg *gin.RouterGroup) {
	authGroup := rg.Group("/auth")
	authGroup.GET("/status", httputil.Handle(h.statusHandler))
	authGroup.POST(
		"/init",
		audithttp.TagMiddleware(audit.ActionAuthInit, "system", "Initialize administrator"),
		httputil.HandleJSON(h.initHandler),
	)
	authGroup.POST(
		"/login",
		audithttp.TagMiddleware(audit.ActionAuthLogin, "user:", "Login"),
		httputil.HandleJSON(h.loginHandler),
	)
	// logout clears the cookie itself, so RequireAuth must not re-issue it first.
	authGroup.POST(
		"/logout",
		withoutCookieRenewal(),
		RequireAuth(h.service),
		httputil.Handle(h.logoutHandler),
	)
	authGroup.GET("/me", RequireAuth(h.service), httputil.Handle(h.meHandler))
}

// statusHandler godoc
// @Summary      Get system initialization status
// @Tags         auth
// @Produce      json
// @Success      200  {object}  httputil.Response{data=AuthStatusResponse}
// @Router       /auth/status [get]
func (h *Handler) statusHandler(c *gin.Context) (AuthStatusResponse, error) {
	return h.service.GetStatus(c.Request.Context())
}

// initHandler godoc
// @Summary      Initialize administrator account
// @Tags         auth
// @Accept       json
// @Produce      json
// @Param        request body InitAdminRequest true "Admin credentials"
// @Success      200  {object}  httputil.Response{data=UserResponse}
// @Failure      403  {object}  httputil.Response
// @Failure      422  {object}  httputil.Response
// @Failure      413  {object}  httputil.Response
// @Router       /auth/init [post]
func (h *Handler) initHandler(c *gin.Context, req InitAdminRequest) (UserResponse, error) {
	// The attempted username is only a target hint; the audit actor stays
	// anonymous until initialization actually succeeds.
	audithttp.TagTarget(c, "user:"+req.Username)

	user, token, err := h.service.InitAdmin(c.Request.Context(), req)
	if err != nil {
		return UserResponse{}, err
	}
	h.completeAuthSession(c, user, token)
	return user, nil
}

// loginHandler godoc
// @Summary      Login as administrator
// @Tags         auth
// @Accept       json
// @Produce      json
// @Param        request body LoginRequest true "Login credentials"
// @Success      200  {object}  httputil.Response{data=UserResponse}
// @Failure      401  {object}  httputil.Response
// @Failure      429  {object}  httputil.Response
// @Failure      413  {object}  httputil.Response
// @Router       /auth/login [post]
func (h *Handler) loginHandler(c *gin.Context, req LoginRequest) (UserResponse, error) {
	// A failed login keeps the anonymous actor; the attempted username is only
	// a target hint and never an authenticated identity.
	audithttp.TagTarget(c, "user:"+req.Username)

	user, token, err := h.service.Login(c.Request.Context(), c.ClientIP(), req)
	if err != nil {
		return UserResponse{}, err
	}
	h.completeAuthSession(c, user, token)
	return user, nil
}

// completeAuthSession records the now-authenticated identity and hands the
// session cookie to the client. Shared by init and login so the audit tags cannot
// drift apart: a missing TagActor is a silent gap in the audit trail.
func (h *Handler) completeAuthSession(c *gin.Context, user UserResponse, token string) {
	audithttp.TagActor(c, user.Username)
	audithttp.TagTarget(c, "user:"+user.Username)
	writeSessionCookie(c, token, sessionCookieMaxAge(h.service))
}

// logoutHandler godoc
// @Summary      Logout administrator session
// @Tags         auth
// @Produce      json
// @Success      200  {object}  httputil.Response{data=LogoutResponse}
// @Failure      401  {object}  httputil.Response
// @Router       /auth/logout [post]
func (h *Handler) logoutHandler(c *gin.Context) (LogoutResponse, error) {
	username, token := h.sessionIdentity(c)
	h.service.Logout(token)

	target := "user:" + username
	audithttp.Tag(
		c,
		audit.ActionAuthLogout,
		target,
		"Logout",
	)
	if username != "" {
		audithttp.TagActor(c, username)
	}

	clearSessionCookie(c)
	return LogoutResponse{LoggedOut: true}, nil
}

// sessionIdentity resolves the account name and token for the audit record.
// RequireAuth already populated the Gin context, so ValidateSession is only used
// as a fallback when a caller invokes the handler without the middleware.
func (h *Handler) sessionIdentity(c *gin.Context) (string, string) {
	var username string
	if user, ok := GetCurrentUser(c); ok {
		username = user.Username
	}
	token := GetSessionToken(c)
	if username == "" && token != "" {
		if session, ok := h.service.ValidateSession(token); ok && session.Username != "" {
			username = session.Username
		}
	}
	return username, token
}

// meHandler godoc
// @Summary      Get currently authenticated user
// @Tags         auth
// @Produce      json
// @Success      200  {object}  httputil.Response{data=UserResponse}
// @Failure      401  {object}  httputil.Response
// @Router       /auth/me [get]
func (h *Handler) meHandler(c *gin.Context) (UserResponse, error) {
	sessionUser, ok := GetCurrentUser(c)
	if !ok {
		return UserResponse{}, errUnauthorized
	}

	user, err := h.service.GetCurrentUser(c.Request.Context(), sessionUser.ID)
	if errors.Is(err, errUserNotFound) {
		// The account vanished between the session lookup and this query: drop the
		// dangling session instead of leaving the client half authenticated.
		h.service.Logout(GetSessionToken(c))
		clearSessionCookie(c)
		return UserResponse{}, errUnauthorized
	}
	if err != nil {
		return UserResponse{}, fmt.Errorf("load current user: %w", err)
	}
	return user, nil
}
