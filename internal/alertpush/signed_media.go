package alertpush

import (
	"context"
	"errors"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/apperr"
	"github.com/nikonikowuw/Zhulong/internal/filestore"
	"github.com/nikonikowuw/Zhulong/internal/httpmiddleware"
	"github.com/nikonikowuw/Zhulong/internal/httputil"
	"github.com/nikonikowuw/Zhulong/internal/mediafile"
)

// FaceImageReader opens a stored face image by its internal key.
//
// It is declared here, as the narrowest interface this package needs, so
// alertpush never imports internal/person: the domain that owns face templates
// keeps owning them, and the dispatcher-facing read is the only capability the
// signed-media route requires.
type FaceImageReader interface {
	OpenFaceImageByFaceID(ctx context.Context, faceID string) (filestore.ReadSeekCloser, filestore.ObjectInfo, error)
}

// SignedMediaHandler serves unauthenticated but signature-verified media requests.
type SignedMediaHandler struct {
	signer       *URLSigner
	mediaHandler *mediafile.Handler
	faceReader   FaceImageReader
	rateLimiter  *httpmiddleware.IPRateLimiter
	logger       *zap.Logger
}

// NewSignedMediaHandler constructs a SignedMediaHandler.
func NewSignedMediaHandler(
	signer *URLSigner,
	mediaHandler *mediafile.Handler,
	faceReader FaceImageReader,
	logger *zap.Logger,
) *SignedMediaHandler {
	if logger == nil {
		logger = zap.NewNop()
	}
	// Limit per IP: 120 req/min, burst 8
	limiter := httpmiddleware.NewIPRateLimiter(httpmiddleware.RateLimitConfig{
		PerMinute: 120,
		Burst:     8,
	})
	return &SignedMediaHandler{
		signer:       signer,
		mediaHandler: mediaHandler,
		faceReader:   faceReader,
		rateLimiter:  limiter,
		logger:       logger.Named("alertpush.signed_media"),
	}
}

// RegisterRoutes registers the public signed media endpoint.
func (h *SignedMediaHandler) RegisterRoutes(rg *gin.RouterGroup) {
	group := rg.Group("/media")
	group.Use(httpmiddleware.RateLimit(h.rateLimiter, h.logger))
	{
		group.GET("/signed/*path", h.ServeSignedMedia)
		group.HEAD("/signed/*path", h.ServeSignedMedia)
	}
}

// ServeSignedMedia handles signature verification and then delegates to the
// snapshots stream or the faces reader.
//
// @Summary      Serve signed media content
// @Description  Streams snapshot or face-image bytes verified by HMAC signature without cookie authentication. Snapshot paths are relative media paths; face paths are exactly faces/{faceId}.
// @Tags         media
// @Produce      image/jpeg
// @Param        path  path      string  true  "Signed path, e.g. snapshots/cam_01/2026-11-03/01J8Z.jpg or faces/01J8Z..."
// @Param        exp   query     int64   true  "Expiration Unix timestamp"
// @Param        sig   query     string  true  "Base64URL HMAC signature"
// @Success      200   {file}    binary
// @Failure      403   {object}  httputil.Response
// @Failure      404   {object}  httputil.Response
// @Router       /media/signed/{path} [get]
func (h *SignedMediaHandler) ServeSignedMedia(c *gin.Context) {
	relPath := strings.TrimPrefix(c.Param("path"), "/")
	expStr := c.Query("exp")
	sig := c.Query("sig")

	if expStr == "" || sig == "" {
		httputil.WriteError(
			c,
			apperr.PermissionDenied(CodeMediaURLInvalid, "Missing signature or expiration parameters", nil),
		)
		return
	}

	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil {
		httputil.WriteError(
			c,
			apperr.PermissionDenied(CodeMediaURLInvalid, "Invalid expiration format", err),
		)
		return
	}

	if h.signer == nil {
		httputil.WriteError(c, apperr.Internal("INTERNAL_ERROR", "URL signer unavailable", nil))
		return
	}

	if err := h.signer.Verify(relPath, exp, sig); err != nil {
		if errors.Is(err, ErrURLExpired) {
			httputil.WriteError(
				c,
				apperr.PermissionDenied(CodeMediaURLExpired, "Signed media URL has expired", err),
			)
			return
		}
		httputil.WriteError(
			c,
			apperr.PermissionDenied(CodeMediaURLInvalid, "Signed media URL signature is invalid", err),
		)
		return
	}

	if strings.HasPrefix(relPath, filestore.NamespaceFaces+"/") {
		h.serveFaceImage(c, relPath)
		return
	}

	if h.mediaHandler == nil {
		httputil.WriteError(c, apperr.Internal("INTERNAL_ERROR", "Media service unavailable", nil))
		return
	}

	h.mediaHandler.ServeContent(c, relPath)
}

// serveFaceImage streams a verified face image.
//
// The signature already pins the exact path, so this function only re-derives
// the identifier and hands it to the reader; it never touches the filesystem by
// path. Content typing goes through mediafile.SafeContentType for the same
// reason the snapshot route does: an enrolled photo is an attachment unless it
// is one of the four renderable image/video types, and nosniff is unconditional.
func (h *SignedMediaHandler) serveFaceImage(c *gin.Context, relPath string) {
	namespace, faceID := filestore.SplitKey(relPath)
	if namespace != filestore.NamespaceFaces || faceID == "" || strings.Contains(faceID, "/") {
		httputil.WriteError(
			c,
			apperr.PermissionDenied(CodeMediaURLInvalid, "Signed media URL signature is invalid", nil),
		)
		return
	}

	if h.faceReader == nil {
		httputil.WriteError(c, apperr.Internal("INTERNAL_ERROR", "Face image service unavailable", nil))
		return
	}

	reader, info, err := h.faceReader.OpenFaceImageByFaceID(c.Request.Context(), faceID)
	if err != nil {
		httputil.WriteError(c, err)
		return
	}
	defer func() {
		if closeErr := reader.Close(); closeErr != nil {
			h.logger.Warn("failed to close face image reader", zap.Error(closeErr))
		}
	}()

	contentType, inline := mediafile.SafeContentType(info.Name, info.ContentType)
	c.Header("Content-Type", contentType)
	c.Header("X-Content-Type-Options", "nosniff")
	if !inline {
		c.Header("Content-Disposition", mime.FormatMediaType(
			"attachment",
			map[string]string{"filename": info.Name},
		))
	}
	// No Cache-Control: a deleted face must stop resolving immediately, and the
	// signed URL itself carries its own expiry.
	http.ServeContent(
		c.Writer,
		c.Request,
		info.Name,
		info.ModifiedAt,
		reader,
	)
}
