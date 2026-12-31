package task

import (
	"cmp"
	"net/http"

	"github.com/gin-gonic/gin"
	audithttp "github.com/nikonikowuw/Zhulong/internal/modules/audit/http"
	"github.com/nikonikowuw/Zhulong/internal/platform/httputil"
)

const (
	actionTaskCreate = "task.create"
	actionTaskUpdate = "task.update"
	actionTaskDelete = "task.delete"
)

// Handler handles HTTP requests for video analysis tasks.
//
// handler 层不写业务日志：请求级留痕由 audit 中间件负责，领域日志落在 Service。
type Handler struct {
	service *Service
}

// NewHandler instantiates a new Task Handler.
func NewHandler(service *Service) *Handler {
	return &Handler{service: service}
}

// RegisterRoutes registers task endpoints on the provided router group.
func (h *Handler) RegisterRoutes(rg *gin.RouterGroup) {
	group := rg.Group("/tasks")
	{
		group.GET("", h.ListTasks)
		group.GET("/:id", h.GetTask)
		group.GET("/camera/:cameraId", h.GetTaskByCamera)
		group.POST("", h.CreateTask)
		group.PUT("/:id", h.UpdateTask)
		group.PUT("/camera/:cameraId", h.SaveTaskByCamera)
		group.DELETE("/:id", h.DeleteTask)
	}

	legacyGroup := rg.Group("/algorithms/tasks")
	{
		legacyGroup.GET("", h.ListTasks)
		legacyGroup.POST("", h.CreateTask)
		legacyGroup.DELETE("/:id", h.DeleteTask)
	}
}

// ListTasks godoc
// @Summary      List analysis tasks
// @Description  Returns tasks filtered optionally by camera_id or algorithm_id.
// @Tags         tasks
// @Produce      json
// @Param        camera_id query string false "Filter by camera ID"
// @Param        algorithm_id query string false "Filter by algorithm ID"
// @Success      200  {object}  httputil.Response{data=[]TaskResponse}
// @Failure      500  {object}  httputil.Response
// @Router       /tasks [get]
func (h *Handler) ListTasks(c *gin.Context) {
	cameraID := cmp.Or(c.Query("camera_id"), c.Query("cameraId"))
	algorithmID := cmp.Or(c.Query("algorithm_id"), c.Query("algorithmId"))

	tasks, err := h.service.ListTasks(c.Request.Context(), cameraID, algorithmID)
	if err != nil {
		httputil.WriteError(c, err)
		return
	}
	httputil.Success(c, ToTaskResponses(tasks))
}

// GetTask godoc
// @Summary      Get single analysis task
// @Tags         tasks
// @Produce      json
// @Param        id path string true "Task ID"
// @Success      200  {object}  httputil.Response{data=TaskResponse}
// @Failure      404  {object}  httputil.Response
// @Failure      500  {object}  httputil.Response
// @Router       /tasks/{id} [get]
func (h *Handler) GetTask(c *gin.Context) {
	id := c.Param("id")
	task, err := h.service.GetTask(c.Request.Context(), id)
	if err != nil {
		httputil.WriteError(c, err)
		return
	}
	httputil.Success(c, task.ToResponse())
}

// GetTaskByCamera godoc
// @Summary      Get channel analysis task by camera ID
// @Tags         tasks
// @Produce      json
// @Param        cameraId path string true "Camera ID"
// @Success      200  {object}  httputil.Response{data=TaskResponse}
// @Failure      404  {object}  httputil.Response
// @Failure      500  {object}  httputil.Response
// @Router       /tasks/camera/{cameraId} [get]
func (h *Handler) GetTaskByCamera(c *gin.Context) {
	camID := c.Param("cameraId")
	task, err := h.service.GetTaskByCamera(c.Request.Context(), camID)
	if err != nil {
		httputil.WriteError(c, err)
		return
	}
	httputil.Success(c, task.ToResponse())
}

// CreateTask godoc
// @Summary      Create an analysis task
// @Description  Binds a camera to algorithms with sampling rates and configuration JSON documents.
// @Tags         tasks
// @Accept       json
// @Produce      json
// @Param        request body CreateTaskRequest true "Analysis task payload"
// @Success      201  {object}  httputil.Response{data=TaskResponse}
// @Failure      400  {object}  httputil.Response
// @Failure      409  {object}  httputil.Response
// @Failure      422  {object}  httputil.Response
// @Failure      500  {object}  httputil.Response
// @Router       /tasks [post]
func (h *Handler) CreateTask(c *gin.Context) {
	audithttp.Tag(
		c,
		actionTaskCreate,
		"task:",
		"Create analysis task",
	)

	var req CreateTaskRequest
	if !bindTaskPayload(c, &req) {
		return
	}

	task, err := req.toTask()
	if err != nil {
		httputil.WriteError(c, err)
		return
	}
	if err := h.service.CreateTask(c.Request.Context(), task); err != nil {
		httputil.WriteError(c, err)
		return
	}

	httputil.SuccessWithStatus(c, http.StatusCreated, task.ToResponse())
}

// UpdateTask godoc
// @Summary      Update an analysis task
// @Description  Updates sampling rates, enabled state, or config JSON of an existing task.
// @Tags         tasks
// @Accept       json
// @Produce      json
// @Param        id path string true "Task ID"
// @Param        request body UpdateTaskRequest true "Update payload"
// @Success      200  {object}  httputil.Response{data=TaskResponse}
// @Failure      400  {object}  httputil.Response
// @Failure      404  {object}  httputil.Response
// @Failure      409  {object}  httputil.Response
// @Failure      422  {object}  httputil.Response
// @Failure      500  {object}  httputil.Response
// @Router       /tasks/{id} [put]
func (h *Handler) UpdateTask(c *gin.Context) {
	id := c.Param("id")
	audithttp.Tag(
		c,
		actionTaskUpdate,
		"task:"+id,
		"Update analysis task "+id,
	)

	var req UpdateTaskRequest
	if !bindTaskPayload(c, &req) {
		return
	}

	task, err := h.service.UpdateTask(c.Request.Context(), id, &req)
	if err != nil {
		httputil.WriteError(c, err)
		return
	}

	httputil.Success(c, task.ToResponse())
}

// SaveTaskByCamera godoc
// @Summary      Save channel analysis task by camera ID (Upsert)
// @Tags         tasks
// @Accept       json
// @Produce      json
// @Param        cameraId path string true "Camera ID"
// @Param        request body CreateTaskRequest true "Channel task payload"
// @Success      200  {object}  httputil.Response{data=TaskResponse}
// @Failure      400  {object}  httputil.Response
// @Failure      409  {object}  httputil.Response
// @Failure      422  {object}  httputil.Response
// @Failure      500  {object}  httputil.Response
// @Router       /tasks/camera/{cameraId} [put]
func (h *Handler) SaveTaskByCamera(c *gin.Context) {
	camID := c.Param("cameraId")
	audithttp.Tag(
		c,
		actionTaskUpdate,
		"camera:"+camID,
		"Save channel task for camera "+camID,
	)

	var req CreateTaskRequest
	if !bindTaskPayload(c, &req) {
		return
	}
	// PUT /tasks/camera/:cameraId 以路径参数为唯一归属标识，忽略载荷中可能带入的 task id 或相机别名，
	// 防止请求体中的 id 命中并篡改其他摄像头任务的 camera_id。
	req.ID = ""
	req.CameraID = camID
	req.CameraIDAlt = ""

	task, err := req.toTask()
	if err != nil {
		httputil.WriteError(c, err)
		return
	}
	if err := h.service.SaveTask(c.Request.Context(), task); err != nil {
		httputil.WriteError(c, err)
		return
	}

	httputil.Success(c, task.ToResponse())
}

// DeleteTask godoc
// @Summary      Delete an analysis task
// @Tags         tasks
// @Produce      json
// @Param        id path string true "Analysis task ID"
// @Success      200  {object}  httputil.Response{data=DeleteTaskResponse}
// @Failure      404  {object}  httputil.Response
// @Failure      500  {object}  httputil.Response
// @Router       /tasks/{id} [delete]
func (h *Handler) DeleteTask(c *gin.Context) {
	id := c.Param("id")
	audithttp.Tag(
		c,
		actionTaskDelete,
		"task:"+id,
		"Delete analysis task "+id,
	)

	if err := h.service.DeleteTask(c.Request.Context(), id); err != nil {
		httputil.WriteError(c, err)
		return
	}
	httputil.Success(c, DeleteTaskResponse{Deleted: true})
}

// bindTaskPayload 解析 JSON 请求体；失败时写出 400 并返回 false。
func bindTaskPayload(c *gin.Context, dst any) bool {
	if err := c.ShouldBindJSON(dst); err != nil {
		writeErr := httputil.NewError(
			http.StatusBadRequest,
			"INVALID_REQUEST",
			"Invalid analysis task payload",
			err,
		)
		httputil.WriteError(c, writeErr)
		return false
	}
	return true
}
