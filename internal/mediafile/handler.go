package mediafile

import (
	"mime"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/nikonikowuw/Zhulong/internal/platform/httputil"
)

// octetStream is the fallback Content-Type for any media read whose type is not
// in the inline allowlist.
const octetStream = "application/octet-stream"

// Handler serves the media read endpoints.
type Handler struct {
	service *Service
}

// NewHandler creates the media file HTTP handler.
func NewHandler(service *Service) *Handler {
	return &Handler{service: service}
}

// RegisterRoutes mounts the media endpoints.
//
// There are exactly three, and none of them lists a directory. Listing,
// filtering, pagination and sorting are provided by the event domain through
// SQL, which is O(page) and returns a free total; the filesystem service only
// does the two things a filesystem can do in O(1): return metadata for one
// path, and stream bytes for one path.
func (h *Handler) RegisterRoutes(rg *gin.RouterGroup) {
	group := rg.Group("/media")
	{
		group.GET("/roots", h.GetRoots)
		group.GET("/entries/*path", h.GetEntry)
		// HEAD is registered explicitly. Gin does not derive HEAD from a GET
		// route: a HEAD request to a GET-only path falls through to NoMethod
		// and returns 404. Browsers and media clients issue HEAD to probe size
		// and range support before streaming, so without this route they would
		// conclude the file is missing. ServeContent already suppresses the
		// body for HEAD while keeping Content-Length and Accept-Ranges.
		group.GET("/content/*path", h.GetContent)
		group.HEAD("/content/*path", h.GetContent)
	}
}

// GetRoots godoc
// @Summary      Get media root status
// @Description  Reports media root availability, device identity, mount point and which media subdirectories exist.
// @Tags         media
// @Produce      json
// @Success      200  {object}  httputil.Response{data=MediaRootStatus}
// @Failure      401  {object}  httputil.Response
// @Failure      500  {object}  httputil.Response
// @Failure      503  {object}  httputil.Response
// @Router       /media/roots [get]
func (h *Handler) GetRoots(c *gin.Context) {
	info, err := h.service.GetRootInfo(c.Request.Context())
	if err != nil {
		httputil.WriteError(c, err)
		return
	}
	httputil.Success(c, info)
}

// GetEntry godoc
// @Summary      Get media entry metadata
// @Description  Returns size and modification time for a single media file addressed by its path relative to the media root. The path must start with recordings, snapshots or exports. Absolute paths are rejected with 422 MEDIA_PATH_INVALID.
// @Tags         media
// @Produce      json
// @Param        path  path      string  true  "Media path relative to the media root, e.g. snapshots/cam-01/2026-10-13/evt-1.jpg"
// @Success      200  {object}  httputil.Response{data=MediaEntryResponse}
// @Failure      401  {object}  httputil.Response
// @Failure      404  {object}  httputil.Response
// @Failure      422  {object}  httputil.Response
// @Failure      503  {object}  httputil.Response
// @Router       /media/entries/{path} [get]
func (h *Handler) GetEntry(c *gin.Context) {
	entry, err := h.service.GetEntry(c.Request.Context(), relativeMediaPath(c.Param("path")))
	if err != nil {
		httputil.WriteError(c, err)
		return
	}
	httputil.Success(c, entry)
}

// GetContent godoc
// @Summary      Stream media file bytes
// @Description  Streams the raw bytes of a media file with full RFC 7233 range support. The server performs byte transfer only: no decoding, demuxing, remuxing, transcoding or slicing. The successful response body is a raw byte stream, not the JSON envelope; error responses follow the standard envelope except for 416, which net/http writes as plain text.
// @Tags         media
// @Produce      application/octet-stream
// @Param        path   path      string  true  "Media path relative to the media root"
// @Param        Range  header    string  false  "Byte range, e.g. bytes=0-1023"
// @Success      200  {file}    binary
// @Success      206  {file}    binary
// @Success      302  {string}  string  "Redirect to the presigned backend URL"
// @Header       302  {string}  Location  "Presigned backend URL"
// @Failure      401  {object}  httputil.Response
// @Failure      404  {object}  httputil.Response
// @Failure      416  {string}  string  "Invalid range"
// @Failure      422  {object}  httputil.Response
// @Failure      500  {object}  httputil.Response
// @Failure      503  {object}  httputil.Response
// @Router       /media/content/{path} [get]
// @Router       /media/content/{path} [head]
func (h *Handler) GetContent(c *gin.Context) {
	h.ServeContent(c, relativeMediaPath(c.Param("path")))
}

// ServeContent streams raw bytes (or issues HTTP 302 redirect on GET when redirect
// delivery is enabled on a presignable remote backend) with Range and HEAD support.
// It applies mediafile's four-layer path protection and deterministic content typing.
func (h *Handler) ServeContent(c *gin.Context, relPath string) {
	h.ServeContentWithMaxRedirectTTL(c, relPath, 0)
}

// ServeContentWithMaxRedirectTTL behaves like ServeContent while capping any
// S3/MinIO redirect presign TTL to maxTTL when maxTTL > 0.
func (h *Handler) ServeContentWithMaxRedirectTTL(c *gin.Context, relPath string, maxTTL time.Duration) {
	// Every validation happens before writing headers or ServeContent. Once
	// ServeContent starts, it owns status line and Content-Length.
	//
	// Keep HEAD on OpenContent + ServeContent rather than redirecting to a GET-signed
	// S3 URL, which would fail signature validation if a client follows the redirect
	// with HEAD.
	if c.Request.Method != http.MethodHead {
		redirectURL, shouldRedirect, err := h.service.ResolveRedirectWithMaxTTL(
			c.Request.Context(),
			relPath,
			maxTTL,
		)
		if err != nil {
			httputil.WriteError(c, err)
			return
		}
		if shouldRedirect && redirectURL != "" {
			c.Header("Cache-Control", "no-store")
			c.Redirect(http.StatusFound, redirectURL)
			return
		}
	}

	reader, info, err := h.service.OpenContent(c.Request.Context(), relPath)
	if err != nil {
		httputil.WriteError(c, err)
		return
	}
	defer closeReadSeekCloser(reader)

	contentType, inline := SafeContentType(info.Name, info.ContentType)
	c.Header("Content-Type", contentType)
	// nosniff is unconditional: even for an allowlisted image type, a browser
	// must not second-guess the declared type and execute the bytes.
	c.Header("X-Content-Type-Options", "nosniff")
	if !inline {
		// Everything outside the inline allowlist is a download, never a
		// document rendered under this origin.
		c.Header("Content-Disposition", mime.FormatMediaType(
			"attachment",
			map[string]string{"filename": info.Name},
		))
	}
	// No Cache-Control: exports/ is pruned on a TTL, so a long max-age would
	// hand the browser a cached copy of a file that no longer exists.
	// ServeContent's Last-Modified plus If-Modified-Since is enough for files
	// that are immutable once written.
	http.ServeContent(
		c.Writer,
		c.Request,
		info.Name,
		info.ModifiedAt,
		reader,
	)
}

// relativeMediaPath converts a Gin wildcard parameter into the relative media
// path this service publishes.
//
// Gin leaves a leading slash on "*path" parameters, so the raw value for
// /media/content/recordings/a.mp4 is "/recordings/a.mp4". The conversion lives
// here, at the URL boundary, rather than inside the resolver: the resolver's
// contract is that it accepts a path relative to the media root, and letting it
// tolerate a leading slash would make an absolute path such as //etc/passwd
// indistinguishable from a legitimate relative path.
//
// A bare /media/content/ yields "/", which becomes the empty string and is
// rejected by the resolver with MEDIA_PATH_INVALID.
func relativeMediaPath(wildcard string) string {
	return strings.TrimPrefix(wildcard, "/")
}

// SafeContentType resolves the Content-Type for a media read, and reports
// whether the type may be rendered inline by the browser.
//
// The extension decides first because it is the server's own knowledge: a file
// stored under exports/ as .mp4 is an mp4 video. Only when the extension is
// unknown does the store-reported type get a say, and even then it must be one
// of the four types this endpoint is willing to render. Anything else —
// text/html, image/svg+xml, application/pdf — becomes an opaque download, so a
// crafted object cannot be stored once and executed in the operator's browser
// under this origin. The bool is the allowlist decision, not a guess.
func SafeContentType(name, provided string) (string, bool) {
	if byExtension := contentTypeForPath(name); byExtension != octetStream {
		return byExtension, isInlineContentType(byExtension)
	}

	normalized := normalizeMediaContentType(provided)
	if normalized != "" && isInlineContentType(normalized) {
		return normalized, true
	}

	return octetStream, false
}

// inlineContentTypes is the read-only allowlist of types the media endpoint may
// serve inline. It is deliberately tiny: these are the formats the product
// writes itself (recordings, snapshots) and every other type has no business
// being rendered from a media URL.
var inlineContentTypes = map[string]struct{}{
	"video/mp4":  {},
	"image/jpeg": {},
	"image/png":  {},
	"image/webp": {},
}

func isInlineContentType(mediaType string) bool {
	_, ok := inlineContentTypes[mediaType]
	return ok
}

// normalizeMediaContentType strips parameters ("; charset=binary") and casing so
// a store-reported type is compared as a media type, not a raw header value.
func normalizeMediaContentType(provided string) string {
	if idx := strings.IndexByte(provided, ';'); idx >= 0 {
		provided = provided[:idx]
	}
	return strings.ToLower(strings.TrimSpace(provided))
}

// contentTypeForPath maps a file extension to a deterministic content type.
//
// ServeContent would otherwise sniff the extension and fall back to
// http.DetectContentType, which can label arbitrary bytes as text/html and
// invite content-type confusion. Returning octetStream for anything unknown
// keeps the browser from guessing.
func contentTypeForPath(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".mp4":
		return "video/mp4"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	default:
		return octetStream
	}
}
