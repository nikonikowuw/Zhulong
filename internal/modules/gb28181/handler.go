package gb28181

import (
	"strings"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	audithttp "github.com/nikonikowuw/Zhulong/internal/modules/audit/http"
	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
	"github.com/nikonikowuw/Zhulong/internal/platform/httputil"
)

// The godoc annotations below deliberately exceed the 120-column guideline: swaggo
// parses them line by line, and a wrapped @Description or @Failure is silently dropped
// from the generated spec. Do not reflow them.

// Handler exposes the protected GB28181 endpoints.
type Handler struct {
	service *Service
	logger  *zap.Logger
}

// NewHandler creates the HTTP handler.
func NewHandler(service *Service, logger *zap.Logger) *Handler {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Handler{service: service, logger: logger}
}

// RegisterRoutes mounts the GB28181 endpoints on the protected route group.
// Configuration is persisted here; nothing in this package applies it at runtime.
func (h *Handler) RegisterRoutes(rg *gin.RouterGroup) {
	group := rg.Group("/gb28181")
	{
		group.GET("/config", h.GetConfig)
		group.PUT("/config", h.UpdateConfig)
		group.GET("/runtime", h.GetRuntime)
		group.GET("/devices", h.ListDevices)
		group.PUT("/devices/:deviceId", h.UpsertDevice)
		group.DELETE("/devices/:deviceId", h.DeleteDevice)
		group.POST("/devices/:deviceId/catalog", h.SyncCatalog)
		group.GET("/devices/:deviceId/channels", h.ListChannels)
		group.POST("/devices/:deviceId/channels/:channelId/camera", h.AddChannelAsCamera)
	}
}

// GetConfig godoc
// @Summary      Get GB28181 configuration
// @Description  Returns the persisted GB28181 target configuration plus the configuration the running process actually loaded, its state and whether a restart is required.
// @Tags         gb28181
// @Produce      json
// @Success      200  {object}  httputil.Response{data=ConfigResponse}
// @Failure      500  {object}  httputil.Response  "DATABASE_ERROR"
// @Router       /gb28181/config [get]
func (h *Handler) GetConfig(c *gin.Context) {
	resp, err := h.service.GetConfig(c.Request.Context())
	if err != nil {
		httputil.WriteError(c, err)
		return
	}
	httputil.Success(c, resp)
}

// UpdateConfig godoc
// @Summary      Update GB28181 configuration
// @Description  Validates and atomically persists the GB28181 configuration. The running SIP listener is not reconfigured; the response reports restartRequired until the process is restarted. An empty mediaAdvertisedIp opts into single-address inference and assumes no NAT; NAT deployments must provide an explicit reachable address.
// @Tags         gb28181
// @Accept       json
// @Produce      json
// @Param        body  body      UpdateConfigRequest  true  "Complete target configuration"
// @Success      200   {object}  httputil.Response{data=ConfigResponse}
// @Failure      422   {object}  httputil.Response  "VALIDATION_FAILED, GB28181_CONFIG_INVALID, GB28181_PORT_RANGE_INVALID, GB28181_ADDRESS_UNRESOLVABLE, GB28181_PROFILE_UNSUPPORTED, GB28181_REGISTERED_DEVICE_REQUIRED"
// @Failure      500   {object}  httputil.Response  "DATABASE_ERROR, GB28181_ADDRESS_PROBE_FAILED"
// @Router       /gb28181/config [put]
func (h *Handler) UpdateConfig(c *gin.Context) {
	audithttp.Tag(
		c,
		ActionConfigUpdate,
		"gb28181",
		"Update GB28181 configuration",
	)

	var req UpdateConfigRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.HandleBindError(c, err)
		return
	}

	resp, err := h.service.UpdateConfig(c.Request.Context(), req.ToConfig())
	if err != nil {
		httputil.WriteError(c, err)
		return
	}
	// Only the security-relevant summary is logged; the row never contains secrets,
	// but the point is to keep this endpoint's log footprint deliberate.
	h.logger.Info("gb28181 configuration saved",
		zap.Bool("enabled", resp.Config.Enabled),
		zap.String("sip_transport", resp.Config.SIPTransport),
		zap.Int("media_capacity", resp.Runtime.MediaCapacity),
		zap.Bool("restart_required", resp.Runtime.RestartRequired),
	)
	httputil.Success(c, resp)
}

// GetRuntime godoc
// @Summary      Get GB28181 runtime snapshot
// @Description  Reports live counters for operators: device totals, active sessions, media port pool usage, exhausted-port hits and the inbound/outbound signalling protection counters.
// @Tags         gb28181
// @Produce      json
// @Success      200  {object}  httputil.Response{data=RuntimeSnapshotStatus}
// @Failure      500  {object}  httputil.Response  "DATABASE_ERROR"
// @Router       /gb28181/runtime [get]
func (h *Handler) GetRuntime(c *gin.Context) {
	httputil.Success(c, h.service.Snapshot(c.Request.Context()))
}

// ListDevices godoc
// @Summary      List provisioned GB28181 devices
// @Description  Returns the device allowlist with online state. Digest passwords are never included.
// @Tags         gb28181
// @Produce      json
// @Success      200  {object}  httputil.Response{data=DeviceListResponse}
// @Failure      500  {object}  httputil.Response  "DATABASE_ERROR"
// @Router       /gb28181/devices [get]
func (h *Handler) ListDevices(c *gin.Context) {
	devices, err := h.service.ListDevices(c.Request.Context())
	if err != nil {
		httputil.WriteError(c, err)
		return
	}
	items := make([]DeviceResponse, 0, len(devices))
	for _, device := range devices {
		items = append(items, toDeviceResponse(device))
	}
	httputil.Success(c, DeviceListResponse{Items: items})
}

// UpsertDevice godoc
// @Summary      Provision or update a GB28181 device
// @Description  Adds a device to the registration allowlist or updates its metadata and Digest password. Omitting password keeps the stored credential. The password is encrypted before storage and is never returned.
// @Tags         gb28181
// @Accept       json
// @Produce      json
// @Param        deviceId  path      string               true  "20-digit GB28181 device identity"
// @Param        body      body      UpsertDeviceRequest  true  "Device metadata and optional password"
// @Success      200       {object}  httputil.Response{data=DeviceResponse}
// @Failure      422       {object}  httputil.Response  "VALIDATION_FAILED, GB28181_DEVICE_ID_INVALID, GB28181_TRANSPORT_INVALID, GB28181_PASSWORD_REQUIRED"
// @Failure      500       {object}  httputil.Response  "DATABASE_ERROR, GB28181_RUNTIME_NOT_READY"
// @Router       /gb28181/devices/{deviceId} [put]
func (h *Handler) UpsertDevice(c *gin.Context) {
	// The device identity is in the path, so the audit target names the concrete
	// device: a forensics query for "who rotated this device's secret" would
	// otherwise only see a generic entity name.
	deviceID := strings.TrimSpace(c.Param("deviceId"))
	target := "gb28181_device"
	if deviceID != "" {
		target = "gb28181_device:" + deviceID
	}
	audithttp.Tag(
		c,
		ActionDeviceUpsert,
		target,
		"Provision or update GB28181 device",
	)

	if deviceID == "" {
		httputil.WriteError(
			c,
			apperr.Invalid(CodeDeviceIDInvalid, "deviceId must not be empty", nil),
		)
		return
	}

	var req UpsertDeviceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.HandleBindError(c, err)
		return
	}

	device, err := h.service.UpsertDevice(c.Request.Context(), req.ToUpsert(deviceID))
	if err != nil {
		httputil.WriteError(c, err)
		return
	}
	// Deliberately no password, no ciphertext, and no request body in this line.
	h.logger.Info("gb28181 device provisioned",
		zap.String("device_id", device.DeviceID),
		zap.String("transport", device.Transport),
		zap.Bool("password_rotated", req.Password != nil),
	)
	httputil.Success(c, toDeviceResponse(*device))
}

// DeleteDevice godoc
// @Summary      Delete GB28181 device
// @Description  Deletes a pre-provisioned GB28181 device. If any of its channels are bound to a camera, deletion is rejected until the camera is unbound or deleted.
// @Tags         gb28181
// @Produce      json
// @Param        deviceId  path      string  true  "20-digit device ID"
// @Success      200       {object}  httputil.Response
// @Failure      404       {object}  httputil.Response  "GB28181_DEVICE_NOT_FOUND"
// @Failure      409       {object}  httputil.Response  "GB28181_CAMERA_BOUND"
// @Router       /gb28181/devices/{deviceId} [delete]
func (h *Handler) DeleteDevice(c *gin.Context) {
	deviceID, ok := requireDeviceID(c)
	if !ok {
		return
	}
	audithttp.Tag(
		c,
		ActionDeviceDelete,
		deviceID,
		"Delete GB28181 device",
	)

	if err := h.service.DeleteDevice(c.Request.Context(), deviceID); err != nil {
		httputil.WriteError(c, err)
		return
	}
	h.logger.Info("gb28181 device deleted", zap.String("device_id", deviceID))
	httputil.Success(c, DeleteDeviceResponse{Deleted: true})
}

// SyncCatalog godoc
// @Summary      Synchronize GB28181 device catalog
// @Description  Sends a SIP Catalog query to an online GB28181 device, reassembles the channel fragments, and reconciles the local catalog: channels the device no longer reports are removed unless a camera is still bound to them.
// @Tags         gb28181
// @Produce      json
// @Param        deviceId  path      string  true  "20-digit device ID"
// @Success      200       {object}  httputil.Response{data=SyncCatalogResponse}
// @Failure      404       {object}  httputil.Response  "GB28181_DEVICE_NOT_FOUND"
// @Failure      412       {object}  httputil.Response  "GB28181_DEVICE_FLOW_CLOSED"
// @Failure      422       {object}  httputil.Response  "GB28181_DEVICE_OFFLINE, GB28181_CATALOG_TIMEOUT, GB28181_CATALOG_SYNC_FAILED"
// @Router       /gb28181/devices/{deviceId}/catalog [post]
func (h *Handler) SyncCatalog(c *gin.Context) {
	deviceID, ok := requireDeviceID(c)
	if !ok {
		return
	}
	audithttp.Tag(
		c,
		ActionCatalogSync,
		deviceID,
		"Synchronize GB28181 device catalog",
	)

	resp, err := h.service.SyncCatalog(c.Request.Context(), deviceID)
	if err != nil {
		httputil.WriteError(c, err)
		return
	}
	h.logger.Info("gb28181 catalog synchronized",
		zap.String("device_id", deviceID),
		zap.Int("total", resp.Total),
	)
	httputil.Success(c, resp)
}

// ListChannels godoc
// @Summary      List GB28181 device channels
// @Description  Returns all imported video channels for a GB28181 device.
// @Tags         gb28181
// @Produce      json
// @Param        deviceId  path      string  true  "20-digit device ID"
// @Success      200       {object}  httputil.Response{data=ChannelListResponse}
// @Failure      404       {object}  httputil.Response  "GB28181_DEVICE_NOT_FOUND"
// @Router       /gb28181/devices/{deviceId}/channels [get]
func (h *Handler) ListChannels(c *gin.Context) {
	deviceID, ok := requireDeviceID(c)
	if !ok {
		return
	}

	resp, err := h.service.ListChannels(c.Request.Context(), deviceID)
	if err != nil {
		httputil.WriteError(c, err)
		return
	}
	httputil.Success(c, resp)
}

// AddChannelAsCamera godoc
// @Summary      Add GB28181 channel as camera
// @Description  Creates a camera entity from an imported GB28181 channel, bypassing RTSP probe gates and assigning protocol gb28181.
// @Tags         gb28181
// @Produce      json
// @Param        deviceId   path      string  true  "20-digit device ID"
// @Param        channelId  path      string  true  "20-digit channel ID"
// @Success      200        {object}  httputil.Response{data=AddChannelAsCameraResponse}
// @Failure      404        {object}  httputil.Response  "GB28181_CHANNEL_NOT_FOUND"
// @Failure      409        {object}  httputil.Response  "GB28181_CHANNEL_ALREADY_BOUND"
// @Failure      422        {object}  httputil.Response  "GB28181_DEVICE_ID_INVALID, GB28181_CHANNEL_ID_INVALID, CAMERA_INVALID_PARAM, CAMERA_LIMIT_EXCEEDED"
// @Router       /gb28181/devices/{deviceId}/channels/{channelId}/camera [post]
func (h *Handler) AddChannelAsCamera(c *gin.Context) {
	deviceID, ok := requireDeviceID(c)
	if !ok {
		return
	}
	channelID, ok := requireChannelID(c)
	if !ok {
		return
	}
	target := deviceID + "/" + channelID
	audithttp.Tag(
		c,
		ActionChannelBindCamera,
		target,
		"Add GB28181 channel as camera",
	)

	resp, err := h.service.AddChannelAsCamera(c.Request.Context(), deviceID, channelID)
	if err != nil {
		httputil.WriteError(c, err)
		return
	}
	h.logger.Info("gb28181 channel bound as camera",
		zap.String("device_id", deviceID),
		zap.String("channel_id", channelID),
		zap.String("camera_id", resp.ID),
	)
	httputil.Success(c, resp)
}

// requireDeviceID returns the trimmed :deviceId path parameter, answering with a 422
// (and false) when it is missing. Every device-scoped endpoint needs exactly this
// check, so it lives in one place instead of five copies.
func requireDeviceID(c *gin.Context) (string, bool) {
	return requirePathID(c, "deviceId", CodeDeviceIDInvalid)
}

// requireChannelID is the channel-scoped counterpart of requireDeviceID. It carries
// its own code so the UI can tell which half of the URI the client got wrong.
func requireChannelID(c *gin.Context) (string, bool) {
	return requirePathID(c, "channelId", CodeChannelIDInvalid)
}

func requirePathID(c *gin.Context, param, code string) (string, bool) {
	value := strings.TrimSpace(c.Param(param))
	if value == "" {
		httputil.WriteError(c, apperr.Invalid(code, param+" must not be empty", nil))
		return "", false
	}
	return value, true
}
