package algorithm_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/algo/catalog"
	"github.com/nikonikowuw/Zhulong/internal/algo/runner"
	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/platform/httputil"
)

func setupTestRouter(t *testing.T) (*gin.Engine, *algorithm.Service) {
	t.Helper()
	router, svc, _ := newAlgorithmTestApp(t)
	return router, svc
}

// newAlgorithmTestApp 是测试装配的内核：除 router 与 service 外还回传 *gorm.DB，
// 让需要直接播种数据的用例（如影响面统计）不必穿透 Service 的内部字段。
func newAlgorithmTestApp(t *testing.T) (*gin.Engine, *algorithm.Service, *sql.DB) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	tempDir := t.TempDir()

	dbStore := database.New(tempDir, zap.NewNop())
	if err := dbStore.OpenAndMigrate(context.Background()); err != nil {
		t.Fatalf("OpenAndMigrate failed: %v", err)
	}
	t.Cleanup(func() {
		if err := dbStore.Close(); err != nil {
			t.Logf("cleanup dbStore close: %v", err)
		}
	})

	// No runner binary in the Runtime: verification stays static, and the stub
	// supervisor below never starts a process either.
	comp := algorithm.NewAlgorithmComponents(
		dbStore,
		algorunner.Runtime{AlgorithmsDir: tempDir},
		x86Host(),
		zap.NewNop(),
	)

	r := gin.New()
	api := r.Group("/api/v1")
	comp.Handler.RegisterRoutes(api)
	comp.Handler.RegisterUploadRoutes(api)

	return r, comp.Service, dbStore.SQLDB()
}

func TestHandlerListAndInstall(t *testing.T) {
	router, _ := setupTestRouter(t)

	// 1. Initial list should be empty
	req := httptest.NewRequest(http.MethodGet, "/api/v1/algorithms", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got: %d", w.Code)
	}

	var resp httputil.Response
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Code != "OK" {
		t.Errorf("expected response code OK, got: %s", resp.Code)
	}

	// 2. Install package via multipart upload
	manifest := algorithm.Manifest{
		ID:        "helmet_detector",
		Version:   "1.0.0",
		Name:      "helmet_detector",
		TaskType:  algorithm.TaskTypeDetection,
		Category:  algorithm.CategorySafety,
		Platform:  algorithm.ManifestPlatform{Arch: "x86_64", Target: "onnx"},
		Resources: algorithm.ManifestResources{ComputeCost: 30, MemoryMB: 64},
	}
	manifestBytes, _ := json.Marshal(manifest)

	tarGzPath := createTestTarGz(t, map[string][]byte{
		"manifest.json":   manifestBytes,
		"helmet_detector": []byte(verifyStubScript(1)),
		"sample.jpg":      []byte("jpg_stub"),
	})
	defer os.Remove(tarGzPath)

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("file", filepath.Base(tarGzPath))
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	fileBytes, err := os.ReadFile(tarGzPath)
	if err != nil {
		t.Fatalf("read tar.gz file: %v", err)
	}
	if _, err := part.Write(fileBytes); err != nil {
		t.Fatalf("write part: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}

	uploadReq := httptest.NewRequest(http.MethodPost, "/api/v1/algorithms/install", body)
	uploadReq.Header.Set("Content-Type", writer.FormDataContentType())
	uploadW := httptest.NewRecorder()
	router.ServeHTTP(uploadW, uploadReq)

	if uploadW.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created, got: %d, body: %s", uploadW.Code, uploadW.Body.String())
	}

	// 3. Get installed package
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/algorithms/helmet_detector", nil)
	getW := httptest.NewRecorder()
	router.ServeHTTP(getW, getReq)
	if getW.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got: %d", getW.Code)
	}
}
