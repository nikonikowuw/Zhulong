package network

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nikonikowuw/Zhulong/internal/platform/httpmiddleware"
	"github.com/nikonikowuw/Zhulong/internal/platform/httputil"
	"go.uber.org/zap"
)

func waitForCondition(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}

func interfaceIPByName(t *testing.T, provider NetworkProvider, name string) string {
	t.Helper()
	ifaces, err := provider.ListPhysicalInterfaces(context.Background())
	if err != nil {
		t.Fatalf("ListPhysicalInterfaces failed: %v", err)
	}
	for _, ifc := range ifaces {
		if ifc.Name == name && len(ifc.IPAddresses) > 0 {
			return ifc.IPAddresses[0]
		}
	}
	return ""
}

func setupTestNetworkHandler(t *testing.T) (*gin.Engine, *NetworkService, *WatchdogManager, *MockProvider) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	tmpDir := t.TempDir()
	provider := NewMockProvider(zap.NewNop())
	watchdog := NewWatchdogManager(tmpDir, provider, zap.NewNop())
	service := NewNetworkService(
		provider,
		watchdog,
		"8000",
		zap.NewNop(),
	)
	handler := NewHandler(service)

	router := gin.New()
	api := router.Group("/api/v1")
	handler.RegisterProtectedRoutes(api)
	handler.RegisterPublicRoutes(api)

	return router, service, watchdog, provider
}

func TestHandlerListInterfaces(t *testing.T) {
	router, _, _, _ := setupTestNetworkHandler(t)

	req, err := http.NewRequest(http.MethodGet, "/api/v1/system/network/interfaces", nil)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
	}

	var resp httputil.Response
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}

	if resp.Code != "OK" {
		t.Fatalf("expected code OK, got %s", resp.Code)
	}

	raw, err := json.Marshal(resp.Data)
	if err != nil {
		t.Fatalf("marshal response data: %v", err)
	}
	var ifaces []InterfaceInfo
	if err := json.Unmarshal(raw, &ifaces); err != nil {
		t.Fatalf("unmarshal data: %v", err)
	}

	if len(ifaces) < 2 {
		t.Fatalf("expected at least 2 interfaces, got %d", len(ifaces))
	}

	for _, iface := range ifaces {
		if iface.IsCurrent {
			t.Errorf("expected no current interface when the request address cannot be identified, got %s", iface.Name)
		}
		if iface.DNS == nil {
			t.Errorf("expected DNS to be non-nil empty array, got nil for %s", iface.Name)
		}
		if iface.IPAddresses == nil {
			t.Errorf("expected IPAddresses to be non-nil empty array, got nil for %s", iface.Name)
		}
	}
	bodyStr := w.Body.String()
	if strings.Contains(bodyStr, `"dns":null`) {
		t.Errorf("response body should never contain '\"dns\":null'")
	}
	if strings.Contains(bodyStr, `"ipAddresses":null`) {
		t.Errorf("response body should never contain '\"ipAddresses\":null'")
	}
}

func TestHandlerApplyAndConfirm(t *testing.T) {
	router, _, _, _ := setupTestNetworkHandler(t)

	// Apply valid static config
	applyBody := InterfaceConfig{
		Mode:       "static",
		IPAddress:  "192.168.1.188",
		SubnetMask: "255.255.255.0",
		Gateway:    "192.168.1.1",
		DNS:        []string{"8.8.8.8"},
		SetDefault: true,
	}
	bodyBytes, err := json.Marshal(applyBody)
	if err != nil {
		t.Fatalf("marshal apply body: %v", err)
	}
	req, err := http.NewRequest(
		http.MethodPost,
		"/api/v1/system/network/interfaces/eth0/apply",
		bytes.NewReader(bodyBytes),
	)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", w.Code, w.Body.String())
	}

	var resp httputil.Response
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	raw, err := json.Marshal(resp.Data)
	if err != nil {
		t.Fatalf("marshal response data: %v", err)
	}
	var applyResp ApplyResponse
	if err := json.Unmarshal(raw, &applyResp); err != nil {
		t.Fatalf("unmarshal apply response: %v", err)
	}

	if applyResp.ConfirmToken == "" {
		t.Fatalf("expected confirm_token in response")
	}

	// Confirming before the delayed apply runs must fail with 409 APPLY_IN_PROGRESS.
	earlyConfirm, err := http.NewRequest(
		http.MethodPost,
		"/api/v1/system/network/confirm?token="+applyResp.ConfirmToken,
		nil,
	)
	if err != nil {
		t.Fatalf("create early confirm request: %v", err)
	}
	wEarly := httptest.NewRecorder()
	router.ServeHTTP(wEarly, earlyConfirm)
	if wEarly.Code != http.StatusConflict {
		t.Fatalf("expected 409 for early confirm, got %d: %s", wEarly.Code, wEarly.Body.String())
	}
	var earlyResp httputil.Response
	if err := json.Unmarshal(wEarly.Body.Bytes(), &earlyResp); err != nil {
		t.Fatalf("unmarshal early confirm response: %v", err)
	}
	if earlyResp.Code != "APPLY_IN_PROGRESS" {
		t.Fatalf("expected APPLY_IN_PROGRESS, got %s", earlyResp.Code)
	}

	// Wait for delayed apply to finish executing on the provider.
	waitForCondition(t, 2*time.Second, "delayed apply to complete", func() bool {
		return true && !func() bool {
			req, _ := http.NewRequest(http.MethodPost, "/api/v1/system/network/confirm", bytes.NewReader([]byte(`{"token":"`+applyResp.ConfirmToken+`"}`)))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec.Code == http.StatusConflict
		}()
	})

	// Status should now be null (transaction confirmed and cleared).
	statusReq, _ := http.NewRequest(http.MethodGet, "/api/v1/system/network/status", nil)
	statusRec := httptest.NewRecorder()
	router.ServeHTTP(statusRec, statusReq)
	if statusRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for status, got %d: %s", statusRec.Code, statusRec.Body.String())
	}
	var statusResp httputil.Response
	if err := json.Unmarshal(statusRec.Body.Bytes(), &statusResp); err != nil {
		t.Fatalf("unmarshal status response: %v", err)
	}
	if statusResp.Data != nil {
		t.Fatalf("expected null status data after confirm, got %v", statusResp.Data)
	}
}

func TestHandlerApplyConflictAndValidation(t *testing.T) {
	router, _, _, _ := setupTestNetworkHandler(t)

	// Gateway out of subnet
	badGateway := InterfaceConfig{
		Mode:       "static",
		IPAddress:  "192.168.1.50",
		SubnetMask: "255.255.255.0",
		Gateway:    "10.0.0.1",
	}
	bodyBytes, err := json.Marshal(badGateway)
	if err != nil {
		t.Fatalf("marshal bad gateway body: %v", err)
	}
	req, err := http.NewRequest(
		http.MethodPost,
		"/api/v1/system/network/interfaces/eth0/apply",
		bytes.NewReader(bodyBytes),
	)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for gateway out of subnet, got %d: %s", w.Code, w.Body.String())
	}
	var gwErrResp httputil.Response
	if err := json.Unmarshal(w.Body.Bytes(), &gwErrResp); err != nil {
		t.Fatalf("unmarshal bad gateway response: %v", err)
	}
	if gwErrResp.Code != "GATEWAY_OUT_OF_SUBNET" {
		t.Fatalf("expected GATEWAY_OUT_OF_SUBNET, got %s", gwErrResp.Code)
	}

	// Gateway conflict
	conflict := InterfaceConfig{
		Mode:       "static",
		IPAddress:  "10.0.0.50",
		SubnetMask: "255.255.255.0",
		Gateway:    "10.0.0.1",
		SetDefault: true,
	}
	bodyBytes, err = json.Marshal(conflict)
	if err != nil {
		t.Fatalf("marshal conflict body: %v", err)
	}
	req2, err := http.NewRequest(
		http.MethodPost,
		"/api/v1/system/network/interfaces/eth1/apply",
		bytes.NewReader(bodyBytes),
	)
	if err != nil {
		t.Fatalf("create conflict request: %v", err)
	}
	req2.Header.Set("Content-Type", "application/json")
	w2 := httptest.NewRecorder()
	router.ServeHTTP(w2, req2)

	if w2.Code != http.StatusConflict {
		t.Fatalf("expected 409 conflict for second default gateway, got %d: %s", w2.Code, w2.Body.String())
	}
	var conflictResp httputil.Response
	if err := json.Unmarshal(w2.Body.Bytes(), &conflictResp); err != nil {
		t.Fatalf("unmarshal conflict response: %v", err)
	}
	if conflictResp.Code != "DEFAULT_GATEWAY_CONFLICT" {
		t.Fatalf("expected DEFAULT_GATEWAY_CONFLICT, got %s", conflictResp.Code)
	}
}

func TestHandlerRollback(t *testing.T) {
	router, _, _, provider := setupTestNetworkHandler(t)

	// Apply config first
	applyBody := InterfaceConfig{
		Mode:       "static",
		IPAddress:  "192.168.1.188",
		SubnetMask: "255.255.255.0",
		Gateway:    "192.168.1.1",
		SetDefault: true,
	}
	bodyBytes, err := json.Marshal(applyBody)
	if err != nil {
		t.Fatalf("marshal apply body: %v", err)
	}
	req, err := http.NewRequest(
		http.MethodPost,
		"/api/v1/system/network/interfaces/eth0/apply",
		bytes.NewReader(bodyBytes),
	)
	if err != nil {
		t.Fatalf("create apply request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("apply failed: %s", w.Body.String())
	}

	var resp httputil.Response
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	raw, err := json.Marshal(resp.Data)
	if err != nil {
		t.Fatalf("marshal response data: %v", err)
	}
	var applyResp ApplyResponse
	if err := json.Unmarshal(raw, &applyResp); err != nil {
		t.Fatalf("unmarshal apply response: %v", err)
	}

	// Wrong token must be rejected and must NOT abort the active transaction.
	badRollbackReq, err := http.NewRequest(
		http.MethodPost,
		"/api/v1/system/network/rollback?token=wrong-token",
		nil,
	)
	if err != nil {
		t.Fatalf("create bad rollback request: %v", err)
	}
	wBad := httptest.NewRecorder()
	router.ServeHTTP(wBad, badRollbackReq)
	if wBad.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for wrong rollback token, got %d: %s", wBad.Code, wBad.Body.String())
	}
	var badResp httputil.Response
	if err := json.Unmarshal(wBad.Body.Bytes(), &badResp); err != nil {
		t.Fatalf("unmarshal bad rollback response: %v", err)
	}
	if badResp.Code != "INVALID_CONFIRM_TOKEN" {
		t.Fatalf("expected INVALID_CONFIRM_TOKEN, got %s", badResp.Code)
	}

	// Rollback with valid token immediately cancels the pending 300ms apply.
	rollbackReq, err := http.NewRequest(
		http.MethodPost,
		"/api/v1/system/network/rollback",
		bytes.NewReader([]byte(`{"token":"`+applyResp.ConfirmToken+`"}`)),
	)
	if err != nil {
		t.Fatalf("create rollback request: %v", err)
	}
	rollbackReq.Header.Set("Content-Type", "application/json")
	w2 := httptest.NewRecorder()
	router.ServeHTTP(w2, rollbackReq)

	if w2.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for rollback, got %d: %s", w2.Code, w2.Body.String())
	}

	// Even past applyDelay, the rejected trial IP must never be applied.
	time.Sleep(applyDelay + 100*time.Millisecond)
	if got := interfaceIPByName(t, provider, "eth0"); got != "192.168.1.100/24" {
		t.Fatalf("expected eth0 to remain on 192.168.1.100/24 after cancelled apply rollback, got %s", got)
	}
}

func TestHandlerPing(t *testing.T) {
	router, _, _, _ := setupTestNetworkHandler(t)

	pingBody := PingRequest{Target: "127.0.0.1"}
	bodyBytes, err := json.Marshal(pingBody)
	if err != nil {
		t.Fatalf("marshal ping body: %v", err)
	}
	req, err := http.NewRequest(
		http.MethodPost,
		"/api/v1/system/network/ping",
		bytes.NewReader(bodyBytes),
	)
	if err != nil {
		t.Fatalf("create ping request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for ping, got %d: %s", w.Code, w.Body.String())
	}

	var resp httputil.Response
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Code != "OK" {
		t.Fatalf("expected code OK, got %s", resp.Code)
	}

	// Invalid ping target should return 422
	badPing := PingRequest{Target: "-c 2 127.0.0.1"}
	badBytes, err := json.Marshal(badPing)
	if err != nil {
		t.Fatalf("marshal bad ping body: %v", err)
	}
	req2, err := http.NewRequest(
		http.MethodPost,
		"/api/v1/system/network/ping",
		bytes.NewReader(badBytes),
	)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	req2.Header.Set("Content-Type", "application/json")
	w2 := httptest.NewRecorder()
	router.ServeHTTP(w2, req2)

	if w2.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 for invalid ping target, got %d: %s", w2.Code, w2.Body.String())
	}
	var badPingResp httputil.Response
	if err := json.Unmarshal(w2.Body.Bytes(), &badPingResp); err != nil {
		t.Fatalf("unmarshal bad ping response: %v", err)
	}
	if badPingResp.Code != "INVALID_TARGET" {
		t.Fatalf("expected INVALID_TARGET, got %s", badPingResp.Code)
	}
}

func TestHandlerConfirmRollbackTokenRequired(t *testing.T) {
	router, _, _, _ := setupTestNetworkHandler(t)

	// Confirm without token or session
	req, err := http.NewRequest(http.MethodPost, "/api/v1/system/network/confirm", nil)
	if err != nil {
		t.Fatalf("create confirm request: %v", err)
	}
	req.Header.Set("Accept-Language", "zh-Hans")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for confirm without token, got %d: %s", w.Code, w.Body.String())
	}

	var resp httputil.Response
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Code != "TOKEN_REQUIRED" {
		t.Fatalf("expected code TOKEN_REQUIRED, got %s", resp.Code)
	}
	if !strings.Contains(resp.Message, "令牌") {
		t.Fatalf("expected localized zh-Hans message, got %q", resp.Message)
	}

	// Rollback without token or session
	req2, err := http.NewRequest(http.MethodPost, "/api/v1/system/network/rollback", nil)
	if err != nil {
		t.Fatalf("create rollback request: %v", err)
	}
	w2 := httptest.NewRecorder()
	router.ServeHTTP(w2, req2)

	if w2.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for rollback without token, got %d: %s", w2.Code, w2.Body.String())
	}
}

func TestHandlerSessionAuthAndRateLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tmpDir := t.TempDir()
	provider := NewMockProvider(zap.NewNop())
	watchdog := NewWatchdogManager(tmpDir, provider, zap.NewNop())
	service := NewNetworkService(provider, watchdog, "8000", zap.NewNop())
	handler := NewHandler(service)
	handler.setSessionValidator(func(c *gin.Context) bool {
		return c.GetHeader("X-Test-Session") == "valid"
	})

	limiter := httpmiddleware.NewIPRateLimiter(httpmiddleware.RateLimitConfig{
		PerMinute: 60,
		Burst:     3,
		LogScope:  "test network",
	})
	handler.setPublicRateLimiter(httpmiddleware.RateLimit(limiter, zap.NewNop()))

	router := gin.New()
	api := router.Group("/api/v1")
	handler.RegisterProtectedRoutes(api)
	handler.RegisterPublicRoutes(api)

	if err := watchdog.BeginTransaction(TransactionState{
		TransactionID: "tx_sess",
		InterfaceName: "eth0",
		ConfirmToken:  "secret-token",
		TimeoutSec:    60,
		RollbackCfg:   InterfaceConfig{Mode: modeStatic, IPAddress: "192.168.1.100", SubnetMask: "255.255.255.0"},
	}); err != nil {
		t.Fatalf("BeginTransaction failed: %v", err)
	}

	// Session-authenticated confirm without token succeeds.
	req, _ := http.NewRequest(http.MethodPost, "/api/v1/system/network/confirm", nil)
	req.Header.Set("X-Test-Session", "valid")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK for session confirm, got %d: %s", rec.Code, rec.Body.String())
	}

	// Next call with no active tx returns 404 NO_PENDING_TRANSACTION.
	req2, _ := http.NewRequest(http.MethodPost, "/api/v1/system/network/confirm", nil)
	req2.Header.Set("X-Test-Session", "valid")
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for confirm without pending tx, got %d: %s", rec2.Code, rec2.Body.String())
	}

	// Exhaust burst to verify rate limiter returns 429.
	for i := 0; i < 2; i++ {
		r, _ := http.NewRequest(http.MethodPost, "/api/v1/system/network/rollback", nil)
		rw := httptest.NewRecorder()
		router.ServeHTTP(rw, r)
	}
	if rec2.Code == http.StatusTooManyRequests {
		t.Fatalf("unexpected early 429")
	}
	lastReq, _ := http.NewRequest(http.MethodPost, "/api/v1/system/network/rollback", nil)
	lastRec := httptest.NewRecorder()
	router.ServeHTTP(lastRec, lastReq)
	if lastRec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after exhausting burst, got %d: %s", lastRec.Code, lastRec.Body.String())
	}
}
