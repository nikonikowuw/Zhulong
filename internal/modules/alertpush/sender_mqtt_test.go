package alertpush

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	mochi "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/mochi-mqtt/server/v2/packets"
	"github.com/nikonikowuw/Zhulong/internal/contracts/eventtypes"
)

// closeMochiServerSafely works around a recursive RLock deadlock in mochi-mqtt v2.6.6's
// Clients.GetByListener (which calls cl.Len() while holding cl.RLock()) when a client
// concurrently disconnects and triggers Clients.Delete (cl.Lock()).
func closeMochiServerSafely(t *testing.T, server *mochi.Server) {
	t.Helper()
	if server == nil {
		return
	}
	for _, cl := range server.Clients.GetAll() {
		if err := server.DisconnectClient(cl, packets.ErrServerShuttingDown); err != nil {
			t.Logf("disconnect test broker client %s: %v", cl.ID, err)
		}
	}
	deadline := time.Now().Add(time.Second)
	for server.Clients.Len() > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if err := server.Close(); err != nil {
		t.Errorf("broker close failed: %v", err)
	}
}

func startInProcessBroker(t *testing.T) (string, func()) {
	t.Helper()

	server := mochi.New(nil)
	if err := server.AddHook(new(auth.AllowHook), nil); err != nil {
		t.Fatalf("failed to add auth hook: %v", err)
	}

	// Pick random free port
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to pick free port: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		t.Fatalf("failed to close temp listener: %v", err)
	}

	addr := fmt.Sprintf("127.0.0.1:%d", port)
	tcp := listeners.NewTCP(listeners.Config{
		ID:      "test-listener",
		Address: addr,
	})
	if err := server.AddListener(tcp); err != nil {
		t.Fatalf("failed to add listener: %v", err)
	}

	go func() {
		if err := server.Serve(); err != nil {
			return
		}
	}()

	time.Sleep(50 * time.Millisecond)

	return "tcp://" + addr, func() {
		closeMochiServerSafely(t, server)
	}
}

func TestMQTTSenderBase64AndURL(t *testing.T) {
	brokerURL, cleanup := startInProcessBroker(t)
	defer cleanup()

	subOpts := mqtt.NewClientOptions().AddBroker(brokerURL).SetClientID("test-subscriber")
	subClient := mqtt.NewClient(subOpts)
	if token := subClient.Connect(); token.Wait() && token.Error() != nil {
		t.Fatalf("subscriber connect failed: %v", token.Error())
	}
	defer subClient.Disconnect(100)

	var mu sync.Mutex
	var received []byte
	subClient.Subscribe("zhulong/alerts/cam01", 1, func(_ mqtt.Client, msg mqtt.Message) {
		mu.Lock()
		defer mu.Unlock()
		received = msg.Payload()
	})

	fakeMedia := &fakeMediaService{
		files: map[string][]byte{
			"snapshots/cam_01/2026-11-03/01J8Z.jpg": []byte("mqtt-jpeg-image-bytes-777"),
		},
	}

	sender, err := NewMQTTSender(MQTTSenderOptions{
		ID:            "mqtt_01",
		ImageMode:     ImageModeBase64,
		Broker:        brokerURL,
		ClientID:      "zhulong-test-client-1",
		Topic:         "zhulong/alerts/cam01",
		QoS:           1,
		Media:         fakeMedia,
		AllowLoopback: true,
	})
	if err != nil {
		t.Fatalf("NewMQTTSender: %v", err)
	}
	defer sender.Close()

	ev := eventtypes.AlarmEvent{
		ID:         "01J8ZMQTT01",
		CameraID:   "cam_01",
		AlarmType:  "intrusion",
		Score:      0.92,
		ImagePath:  "snapshots/cam_01/2026-11-03/01J8Z.jpg",
		ImageReady: true,
		CapturedAt: time.Now().UTC(),
	}

	if err := sender.Send(context.Background(), Delivery{Event: ev}); err != nil {
		t.Fatalf("Send failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := len(received)
		mu.Unlock()
		if got > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	mu.Lock()
	payloadBytes := received
	mu.Unlock()

	if len(payloadBytes) == 0 {
		t.Fatal("expected message received on subscriber, got none")
	}

	var payload EventPayload
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		t.Fatalf("unmarshal payload failed: %v", err)
	}
	if payload.Images == nil || payload.Images.Scene == nil || payload.Images.Scene.Base64 == "" {
		t.Fatalf("expected inlined scene image, got %+v", payload.Images)
	}
	if payload.SchemaVersion != SchemaVersion || payload.Alarm == nil {
		t.Fatalf("unexpected envelope: %+v", payload)
	}
	decoded, err := base64.StdEncoding.DecodeString(payload.Images.Scene.Base64)
	if err != nil {
		t.Fatalf("base64 decode failed: %v", err)
	}
	if string(decoded) != "mqtt-jpeg-image-bytes-777" {
		t.Errorf("decoded bytes mismatch: got %q", string(decoded))
	}
}

func TestMQTTSenderBase64OversizedFallback(t *testing.T) {
	brokerURL, cleanup := startInProcessBroker(t)
	defer cleanup()

	subOpts := mqtt.NewClientOptions().AddBroker(brokerURL).SetClientID("test-subscriber-oversize")
	subClient := mqtt.NewClient(subOpts)
	if token := subClient.Connect(); token.Wait() && token.Error() != nil {
		t.Fatalf("subscriber connect failed: %v", token.Error())
	}
	defer subClient.Disconnect(100)

	var mu sync.Mutex
	var received []byte
	subClient.Subscribe("zhulong/alerts/cam02", 0, func(_ mqtt.Client, msg mqtt.Message) {
		mu.Lock()
		defer mu.Unlock()
		received = msg.Payload()
	})

	// 501KB > 500KB 上限
	oversizedBytes := make([]byte, 501*1024)
	fakeMedia := &fakeMediaService{
		files: map[string][]byte{
			"snapshots/cam_02/2026-11-03/big.jpg": oversizedBytes,
		},
	}

	sender, err := NewMQTTSender(MQTTSenderOptions{
		ID:            "mqtt_02",
		ImageMode:     ImageModeBase64,
		Broker:        brokerURL,
		ClientID:      "zhulong-test-client-2",
		Topic:         "zhulong/alerts/cam02",
		QoS:           0,
		Media:         fakeMedia,
		AllowLoopback: true,
	})
	if err != nil {
		t.Fatalf("NewMQTTSender: %v", err)
	}
	defer sender.Close()

	ev := eventtypes.AlarmEvent{
		ID:         "01J8ZMQTT02",
		CameraID:   "cam_02",
		ImagePath:  "snapshots/cam_02/2026-11-03/big.jpg",
		ImageReady: true,
		CapturedAt: time.Now().UTC(),
	}

	if err := sender.Send(context.Background(), Delivery{Event: ev}); err != nil {
		t.Fatalf("Send failed: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := len(received)
		mu.Unlock()
		if got > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	mu.Lock()
	payloadBytes := received
	mu.Unlock()

	var payload EventPayload
	if err := json.Unmarshal(payloadBytes, &payload); err != nil {
		t.Fatalf("unmarshal payload failed: %v", err)
	}
	if payload.Images != nil {
		t.Errorf("expected oversized image without url to omit images, got %+v", payload.Images)
	}
}

func TestMQTTSenderWildcardValidation(t *testing.T) {
	_, err := NewMQTTSender(MQTTSenderOptions{
		Broker:        "tcp://127.0.0.1:1883",
		Topic:         "alerts/+/wildcard",
		AllowLoopback: true,
	})
	if err != ErrMQTTWildcardTopic {
		t.Fatalf("expected ErrMQTTWildcardTopic, got %v", err)
	}
}

func TestMQTTSenderRespectsContextCancel(t *testing.T) {
	brokerURL, cleanup := startInProcessBroker(t)
	defer cleanup()

	sender, err := NewMQTTSender(MQTTSenderOptions{
		Broker:        brokerURL,
		ClientID:      "test-sender-cancel",
		Topic:         "zhulong/alerts/cancel",
		QoS:           1,
		AllowLoopback: true,
	})
	if err != nil {
		t.Fatalf("NewMQTTSender failed: %v", err)
	}
	defer sender.Close()

	if err := sender.Connect(); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 预先取消 context

	ev := eventtypes.AlarmEvent{
		ID:         "01J8ZCANCEL01",
		CameraID:   "cam_cancel",
		CapturedAt: time.Now().UTC(),
	}

	start := time.Now()
	err = sender.Send(ctx, Delivery{Event: ev})
	if err != context.Canceled {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("expected immediate return on canceled context, took %v", elapsed)
	}
}

func TestMQTTSenderHeartbeatAndGracefulOffline(t *testing.T) {
	brokerURL, cleanup := startInProcessBroker(t)
	defer cleanup()

	subOpts := mqtt.NewClientOptions().AddBroker(brokerURL).SetClientID("test-sub-hb")
	subClient := mqtt.NewClient(subOpts)
	if token := subClient.Connect(); token.Wait() && token.Error() != nil {
		t.Fatalf("subscriber connect failed: %v", token.Error())
	}
	defer subClient.Disconnect(100)

	msgCh := make(chan []byte, 4)
	if tok := subClient.Subscribe("zhulong/status/box01", 1, func(_ mqtt.Client, msg mqtt.Message) {
		cp := append([]byte(nil), msg.Payload()...)
		msgCh <- cp
	}); tok.Wait() && tok.Error() != nil {
		t.Fatalf("subscribe failed: %v", tok.Error())
	}

	identity := &fakeIdentity{value: "box-01"}
	sender, err := NewMQTTSender(MQTTSenderOptions{
		ID:                "mqtt_hb_01",
		ImageMode:         ImageModeURL,
		SkipImageURLCheck: true,
		Broker:            brokerURL,
		ClientID:          "zhulong-hb-01",
		Topic:             "zhulong/events/box01",
		HeartbeatEnabled:  true,
		HeartbeatTopic:    "zhulong/status/box01",
		LWTEnabled:        true,
		QoS:               1,
		NextSeq:           func() uint64 { return 99 },
		Identity:          identity,
		AllowLoopback:     true,
	})
	if err != nil {
		t.Fatalf("NewMQTTSender: %v", err)
	}

	snap := HeartbeatSnapshot{
		ReportedAt: time.Now().UTC(),
		Status:     "ready",
		Reasons:    []string{},
	}
	if err := sender.SendHeartbeat(context.Background(), snap, 3); err != nil {
		t.Fatalf("SendHeartbeat failed: %v", err)
	}

	select {
	case raw := <-msgCh:
		var hb HeartbeatPayload
		if err := json.Unmarshal(raw, &hb); err != nil {
			t.Fatalf("unmarshal heartbeat: %v", err)
		}
		headerOK := hb.EventType == EventTypeHeartbeat && hb.Seq == 3 &&
			hb.DeviceID == "box-01" && hb.Status == "ready"
		if !headerOK {
			t.Fatalf("unexpected mqtt heartbeat: %+v", hb)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for mqtt heartbeat on heartbeat_topic")
	}

	// Verify hasStaleWillDeviceID detects live device_id change
	if sender.hasStaleWillDeviceID() {
		t.Fatal("expected hasStaleWillDeviceID=false before identity change")
	}
	identity.value = "box-01-renamed"
	if !sender.hasStaleWillDeviceID() {
		t.Fatal("expected hasStaleWillDeviceID=true after identity change")
	}

	// Clean Close() should publish graceful_shutdown offline notice before disconnecting
	if err := sender.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	select {
	case raw := <-msgCh:
		var offline OfflinePayload
		if err := json.Unmarshal(raw, &offline); err != nil {
			t.Fatalf("unmarshal graceful offline: %v", err)
		}
		if offline.EventType != EventTypeOffline || offline.Reason != OfflineReasonGracefulShutdown {
			t.Fatalf("unexpected graceful offline payload: %+v", offline)
		}
		fieldsPopulated := offline.DeviceID == "box-01-renamed" &&
			offline.SentAt != "" && offline.Seq != nil && *offline.Seq == 99 &&
			offline.ID != ""
		if !fieldsPopulated {
			t.Fatalf("expected populated id/device_id/seq/sent_at on graceful offline: %+v", offline)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for graceful offline MQTT message")
	}
}

func TestMQTTSenderHeartbeatTopicWildcardRejected(t *testing.T) {
	_, err := NewMQTTSender(MQTTSenderOptions{
		Broker:           "tcp://127.0.0.1:1883",
		Topic:            "zhulong/events",
		HeartbeatEnabled: true,
		HeartbeatTopic:   "zhulong/status/#",
		AllowLoopback:    true,
	})
	if err != ErrMQTTWildcardTopic {
		t.Fatalf("expected ErrMQTTWildcardTopic for heartbeat_topic, got %v", err)
	}
}

// startSilentTCPListener accepts connections and never responds, simulating a
// blackholed MQTT broker that stalls the CONNACK handshake.
func startSilentTCPListener(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen silent tcp: %v", err)
	}
	var mu sync.Mutex
	conns := []net.Conn{}
	go func() {
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	return "tcp://" + ln.Addr().String(), func() {
		if closeErr := ln.Close(); closeErr != nil {
			t.Errorf("close silent listener: %v", closeErr)
		}
		mu.Lock()
		for _, c := range conns {
			if cErr := c.Close(); cErr != nil && !errors.Is(cErr, net.ErrClosed) {
				t.Errorf("close accepted conn: %v", cErr)
			}
		}
		mu.Unlock()
	}
}

func TestMQTTSenderConnectTimeoutReturnsError(t *testing.T) {
	brokerURL, cleanup := startSilentTCPListener(t)
	defer cleanup()

	sender, err := NewMQTTSender(MQTTSenderOptions{
		ID:             "mqtt_timeout",
		ImageMode:      ImageModeBase64,
		Broker:         brokerURL,
		ClientID:       "zhulong-timeout-1",
		Topic:          "zhulong/alerts/timeout",
		ConnectTimeout: 150 * time.Millisecond,
		AllowLoopback:  true,
	})
	if err != nil {
		t.Fatalf("NewMQTTSender: %v", err)
	}
	defer func() {
		if closeErr := sender.Close(); closeErr != nil {
			t.Errorf("Close: %v", closeErr)
		}
	}()

	start := time.Now()
	connectErr := sender.Connect()
	elapsed := time.Since(start)
	if !errors.Is(connectErr, ErrMQTTNotConnected) {
		t.Fatalf("expected ErrMQTTNotConnected on connect timeout, got %v", connectErr)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Connect() took %v, expected prompt timeout near 150ms", elapsed)
	}
}

func TestMQTTSenderCloseUnblocksInFlightConnect(t *testing.T) {
	brokerURL, cleanup := startSilentTCPListener(t)
	defer cleanup()

	sender, err := NewMQTTSender(MQTTSenderOptions{
		ID:             "mqtt_close_race",
		ImageMode:      ImageModeBase64,
		Broker:         brokerURL,
		ClientID:       "zhulong-close-1",
		Topic:          "zhulong/alerts/close",
		ConnectTimeout: 5 * time.Second,
		AllowLoopback:  true,
	})
	if err != nil {
		t.Fatalf("NewMQTTSender: %v", err)
	}

	connectErrCh := make(chan error, 1)
	go func() {
		connectErrCh <- sender.Connect()
	}()

	time.Sleep(50 * time.Millisecond)

	closeStart := time.Now()
	if closeErr := sender.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	if elapsed := time.Since(closeStart); elapsed > 500*time.Millisecond {
		t.Fatalf("Close() blocked for %v while Connect() was in flight", elapsed)
	}

	select {
	case connectErr := <-connectErrCh:
		if connectErr == nil {
			t.Fatal("expected non-nil error from Connect() after Close()")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Connect() did not unblock promptly after Close()")
	}
}

func TestMQTTSenderEnsureConnectedRespectsContext(t *testing.T) {
	brokerURL, cleanup := startSilentTCPListener(t)
	defer cleanup()

	sender, err := NewMQTTSender(MQTTSenderOptions{
		ID:             "mqtt_ctx_connect",
		ImageMode:      ImageModeBase64,
		Broker:         brokerURL,
		ClientID:       "zhulong-ctx-conn-1",
		Topic:          "zhulong/alerts/ctx",
		ConnectTimeout: 5 * time.Second,
		AllowLoopback:  true,
	})
	if err != nil {
		t.Fatalf("NewMQTTSender: %v", err)
	}
	defer func() {
		if closeErr := sender.Close(); closeErr != nil {
			t.Errorf("Close: %v", closeErr)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()

	start := time.Now()
	sendErr := sender.Send(ctx, Delivery{
		Event: eventtypes.AlarmEvent{ID: "01CTX", CapturedAt: time.Now().UTC()},
	})
	elapsed := time.Since(start)
	if !errors.Is(sendErr, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", sendErr)
	}
	if elapsed > time.Second {
		t.Fatalf("Send ignored ctx deadline during connect: elapsed=%v", elapsed)
	}

	hbCtx, hbCancel := context.WithCancel(context.Background())
	hbCancel()
	hbErr := sender.SendHeartbeat(hbCtx, HeartbeatSnapshot{ReportedAt: time.Now().UTC()}, 1)
	if !errors.Is(hbErr, context.Canceled) {
		t.Fatalf("expected context.Canceled on heartbeat, got %v", hbErr)
	}
}

func TestMQTTSenderSecureSchemeDetection(t *testing.T) {
	cases := []struct {
		broker string
		want   bool
	}{
		{broker: "ssl://broker.local:8883", want: true},
		{broker: "tls://broker.local:8883", want: true},
		{broker: "tcps://broker.local:8883", want: true},
		{broker: "wss://broker.local:8084/mqtt", want: true},
		{broker: "WSS://broker.local:8084/mqtt", want: true},
		{broker: "TLS://broker.local:8883", want: true},
		{broker: "mqtts://broker.local:8883", want: true},
		{broker: "tcp://broker.local:1883", want: false},
		{broker: "ws://broker.local:8083/mqtt", want: false},
	}
	for _, tc := range cases {
		if got := isSecureMQTTBroker(tc.broker); got != tc.want {
			t.Errorf("isSecureMQTTBroker(%q) = %v, want %v", tc.broker, got, tc.want)
		}
	}
}

type mockMQTTToken struct {
	done chan struct{}
	err  error
}

func newDoneMQTTToken(err error) *mockMQTTToken {
	ch := make(chan struct{})
	close(ch)
	return &mockMQTTToken{done: ch, err: err}
}

func (m *mockMQTTToken) Wait() bool                     { return true }
func (m *mockMQTTToken) WaitTimeout(time.Duration) bool { return true }
func (m *mockMQTTToken) Done() <-chan struct{}          { return m.done }
func (m *mockMQTTToken) Error() error                   { return m.err }

type flakyMQTTClient struct {
	mqtt.Client
	failCount int
	calls     int
	payloads  [][]byte
}

func (f *flakyMQTTClient) IsConnected() bool      { return true }
func (f *flakyMQTTClient) IsConnectionOpen() bool { return true }

func (f *flakyMQTTClient) Publish(_ string, _ byte, _ bool, payload any) mqtt.Token {
	f.calls++
	if raw, ok := payload.([]byte); ok {
		f.payloads = append(f.payloads, append([]byte(nil), raw...))
	}
	if f.calls <= f.failCount {
		return newDoneMQTTToken(errors.New("transient broker disconnect"))
	}
	return newDoneMQTTToken(nil)
}

func TestMQTTSenderRetriesTransientPublishFailure(t *testing.T) {
	sender, err := NewMQTTSender(MQTTSenderOptions{
		ID:            "mqtt_retry",
		ImageMode:     ImageModeBase64,
		Broker:        "tcp://127.0.0.1:1883",
		ClientID:      "zhulong-retry-1",
		Topic:         "zhulong/alerts/retry",
		QoS:           1,
		AllowLoopback: true,
	})
	if err != nil {
		t.Fatalf("NewMQTTSender: %v", err)
	}
	fakeClient := &flakyMQTTClient{failCount: 2}
	sender.client = fakeClient

	ev := eventtypes.AlarmEvent{
		ID:         "01MQTTRETRY",
		CameraID:   "cam_01",
		CapturedAt: time.Now().UTC(),
	}
	if err := sender.Send(context.Background(), Delivery{Event: ev, Seq: 12}); err != nil {
		t.Fatalf("Send should succeed on 3rd attempt, got %v", err)
	}
	if fakeClient.calls != 3 {
		t.Fatalf("publish attempts = %d, want 3", fakeClient.calls)
	}
	for i, raw := range fakeClient.payloads {
		var p EventPayload
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatalf("attempt %d unmarshal: %v", i, err)
		}
		if p.ID != "01MQTTRETRY" || p.Seq != 12 {
			t.Fatalf("attempt %d changed id/seq: %+v", i, p)
		}
	}
}

func TestMQTTSenderDoesNotFalseSucceedWhileReconnectingQoS0(t *testing.T) {
	brokerURL, rawCleanup := startInProcessBroker(t)
	var closeOnce sync.Once
	cleanupBroker := func() { closeOnce.Do(rawCleanup) }
	defer cleanupBroker()

	lostCh := make(chan struct{}, 1)
	sender, err := NewMQTTSender(MQTTSenderOptions{
		ID:               "mqtt_reconn_qos0",
		ImageMode:        ImageModeBase64,
		Broker:           brokerURL,
		ClientID:         "zhulong-reconn-qos0",
		Topic:            "zhulong/events/reconn",
		HeartbeatEnabled: true,
		LWTEnabled:       true,
		QoS:              0,
		KeepAlive:        10 * time.Second,
		ConnectTimeout:   150 * time.Millisecond,
		AllowLoopback:    true,
	})
	if err != nil {
		t.Fatalf("NewMQTTSender: %v", err)
	}
	sender.SetConnectionHooks(nil, func(error) {
		select {
		case lostCh <- struct{}{}:
		default:
		}
	})
	defer func() {
		if closeErr := sender.Close(); closeErr != nil {
			t.Errorf("Close: %v", closeErr)
		}
	}()

	if err := sender.Connect(); err != nil {
		t.Fatalf("initial Connect: %v", err)
	}
	if !sender.IsConnected() {
		t.Fatal("expected IsConnected()=true while broker is online")
	}

	// Shut down broker so Paho transitions into AutoReconnect (reconnecting state).
	cleanupBroker()
	select {
	case <-lostCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ConnectionLost callback")
	}

	if sender.IsConnected() {
		t.Fatal("expected IsConnected()=false while Paho is reconnecting without an open socket")
	}

	ev := eventtypes.AlarmEvent{ID: "01QOS0RECONN", CameraID: "cam_1", CapturedAt: time.Now().UTC()}
	sendErr := sender.Send(context.Background(), Delivery{Event: ev, Seq: 1})
	if !errors.Is(sendErr, ErrMQTTNotConnected) {
		t.Fatalf("Send while reconnecting (QoS 0) = %v, want ErrMQTTNotConnected", sendErr)
	}

	hbErr := sender.SendHeartbeat(context.Background(), HeartbeatSnapshot{ReportedAt: time.Now().UTC()}, 2)
	if !errors.Is(hbErr, ErrMQTTNotConnected) {
		t.Fatalf("SendHeartbeat while reconnecting (QoS 0) = %v, want ErrMQTTNotConnected", hbErr)
	}

	// Closing while disconnected must NOT stall for mqttGracefulOfflineTimeout (500ms).
	closeStart := time.Now()
	if closeErr := sender.Close(); closeErr != nil {
		t.Fatalf("Close while disconnected: %v", closeErr)
	}
	if elapsed := time.Since(closeStart); elapsed >= 450*time.Millisecond {
		t.Fatalf("Close while disconnected took %v, expected immediate disconnect without LWT publish wait", elapsed)
	}
}

func TestMQTTSenderDisableReconnectSurfacesImmediateError(t *testing.T) {
	// Reserve and immediately release a localhost port so TCP connect fails with connection refused.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen temp port: %v", err)
	}
	closedAddr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("close temp port: %v", err)
	}

	sender, err := NewMQTTSender(MQTTSenderOptions{
		ID:               "mqtt_probe_refused",
		ImageMode:        ImageModeBase64,
		Broker:           "tcp://" + closedAddr,
		ClientID:         "test-probe-refused",
		Topic:            "zhulong/events/probe",
		ConnectTimeout:   5 * time.Second,
		DisableReconnect: true,
		AllowLoopback:    true,
	})
	if err != nil {
		t.Fatalf("NewMQTTSender: %v", err)
	}
	defer func() {
		if closeErr := sender.Close(); closeErr != nil {
			t.Errorf("Close: %v", closeErr)
		}
	}()

	start := time.Now()
	sendErr := sender.Send(context.Background(), Delivery{
		Event: eventtypes.AlarmEvent{ID: "01PROBE", CapturedAt: time.Now().UTC()},
	})
	elapsed := time.Since(start)
	if sendErr == nil {
		t.Fatal("expected error when probing closed MQTT port")
	}
	if reason := classifyError(sendErr); reason != "connection_refused" {
		t.Fatalf("classifyError(%v) = %q, want connection_refused", sendErr, reason)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("DisableReconnect probe took %v, expected fast failure instead of connectTimeout wait", elapsed)
	}
}

func TestMQTTSenderConcurrentConnectCoalescesAndCloseNoLeak(t *testing.T) {
	brokerURL, cleanup := startInProcessBroker(t)
	defer cleanup()

	// 1. Concurrent ConnectContext calls coalesce onto a single Connect() without Paho status error.
	sender, err := NewMQTTSender(MQTTSenderOptions{
		ID:            "mqtt_coalesce",
		ImageMode:     ImageModeBase64,
		Broker:        brokerURL,
		ClientID:      "zhulong-coalesce-1",
		Topic:         "zhulong/events/coalesce",
		AllowLoopback: true,
	})
	if err != nil {
		t.Fatalf("NewMQTTSender: %v", err)
	}
	defer func() {
		if closeErr := sender.Close(); closeErr != nil {
			t.Errorf("Close: %v", closeErr)
		}
	}()

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- sender.ConnectContext(context.Background())
		}()
	}
	wg.Wait()
	close(errs)
	for connectErr := range errs {
		if connectErr != nil {
			t.Fatalf("concurrent ConnectContext failed: %v", connectErr)
		}
	}

	// 2. DisableReconnect probe canceled mid-connect must NOT leak an open session when broker responds late.
	silentURL, cleanupSilent := startSilentTCPListener(t)
	defer cleanupSilent()

	probe, err := NewMQTTSender(MQTTSenderOptions{
		ID:               "mqtt_probe_cancel_noleak",
		ImageMode:        ImageModeBase64,
		Broker:           silentURL,
		ClientID:         "probe-cancel-noleak",
		Topic:            "zhulong/events/probe",
		ConnectTimeout:   2 * time.Second,
		DisableReconnect: true,
		AllowLoopback:    true,
	})
	if err != nil {
		t.Fatalf("NewMQTTSender probe: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if err := probe.ConnectContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if err := probe.Close(); err != nil {
		t.Fatalf("probe.Close: %v", err)
	}
	if probe.IsConnected() {
		t.Fatal("probe must not remain connected after Close")
	}

	// 3. Stress ConnectContext vs Close race: after Close returns, client must never stay connected.
	for range 5 {
		s, sErr := NewMQTTSender(MQTTSenderOptions{
			ID:             "mqtt_race",
			ImageMode:      ImageModeBase64,
			Broker:         brokerURL,
			ClientID:       "zhulong-race-1",
			Topic:          "zhulong/events/race",
			ConnectTimeout: 2 * time.Second,
			AllowLoopback:  true,
		})
		if sErr != nil {
			t.Fatalf("NewMQTTSender race: %v", sErr)
		}
		var rwg sync.WaitGroup
		rwg.Add(2)
		go func() {
			defer rwg.Done()
			if err := s.ConnectContext(context.Background()); err != nil {
				// Expected when racing with Close().
				return
			}
		}()
		go func() {
			defer rwg.Done()
			if closeErr := s.Close(); closeErr != nil {
				t.Errorf("Close in race: %v", closeErr)
			}
		}()
		rwg.Wait()
		// Allow any late connect finisher goroutine to run Disconnect(50).
		deadline := time.Now().Add(500 * time.Millisecond)
		for s.IsConnected() && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if s.IsConnected() {
			t.Fatal("leaked connected MQTT client after concurrent ConnectContext + Close")
		}
	}
}

func generateSelfSignedTLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	cert := tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}}
}

func TestMQTTSenderAuthRejectionTLSAndEmptyImageOmitted(t *testing.T) {
	// 1. Broker requiring username/password rejects wrong password deterministically (non-retryable, fast).
	server := mochi.New(nil)
	if err := server.AddHook(new(auth.Hook), &auth.Options{
		Ledger: &auth.Ledger{
			Auth: auth.AuthRules{
				{Username: "ops", Password: "secret", Allow: true},
			},
			ACL: auth.ACLRules{
				{Username: "ops", Filters: auth.Filters{"#": auth.ReadWrite}},
			},
		},
	}); err != nil {
		t.Fatalf("add auth hook: %v", err)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick port: %v", err)
	}
	authAddr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("close temp listener: %v", err)
	}
	if err := server.AddListener(listeners.NewTCP(listeners.Config{ID: "auth-tcp", Address: authAddr})); err != nil {
		t.Fatalf("add auth tcp listener: %v", err)
	}

	lTLS, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick tls port: %v", err)
	}
	tlsAddr := lTLS.Addr().String()
	if err := lTLS.Close(); err != nil {
		t.Fatalf("close temp tls listener: %v", err)
	}
	if err := server.AddListener(listeners.NewTCP(listeners.Config{
		ID:        "auth-tls",
		Address:   tlsAddr,
		TLSConfig: generateSelfSignedTLSConfig(t),
	})); err != nil {
		t.Fatalf("add tls listener: %v", err)
	}

	go func() {
		if serveErr := server.Serve(); serveErr != nil {
			return
		}
	}()
	defer func() {
		closeMochiServerSafely(t, server)
	}()
	time.Sleep(50 * time.Millisecond)

	// Wrong credentials must fail fast (single attempt, no ~1s retry backoff) and classify as "auth".
	badAuth, err := NewMQTTSender(MQTTSenderOptions{
		ID:               "mqtt_bad_auth",
		ImageMode:        ImageModeBase64,
		Broker:           "tcp://" + authAddr,
		ClientID:         "zhulong-bad-auth",
		Username:         "ops",
		Password:         "wrong",
		Topic:            "zhulong/events",
		DisableReconnect: true,
		AllowLoopback:    true,
	})
	if err != nil {
		t.Fatalf("NewMQTTSender bad auth: %v", err)
	}
	defer func() {
		if closeErr := badAuth.Close(); closeErr != nil {
			t.Errorf("close badAuth: %v", closeErr)
		}
	}()

	start := time.Now()
	authErr := badAuth.Send(context.Background(), Delivery{
		Event: eventtypes.AlarmEvent{ID: "01AUTH", CapturedAt: time.Now().UTC()},
	})
	if authErr == nil {
		t.Fatal("expected auth failure with wrong MQTT password")
	}
	if reason := classifyError(authErr); reason != "auth" {
		t.Fatalf("classifyError(%v) = %q, want auth", authErr, reason)
	}
	if elapsed := time.Since(start); elapsed > 600*time.Millisecond {
		t.Fatalf("deterministic auth error retried unnecessarily: took %v", elapsed)
	}

	// 2. TLS strict verification fails against self-signed cert; TLSSkipVerify=true succeeds with valid auth.
	strictTLS, err := NewMQTTSender(MQTTSenderOptions{
		ID:               "mqtt_tls_strict",
		ImageMode:        ImageModeBase64,
		Broker:           "tls://" + tlsAddr,
		ClientID:         "zhulong-tls-strict",
		Username:         "ops",
		Password:         "secret",
		Topic:            "zhulong/events",
		ConnectTimeout:   2 * time.Second,
		DisableReconnect: true,
		TLSSkipVerify:    false,
		AllowLoopback:    true,
	})
	if err != nil {
		t.Fatalf("NewMQTTSender strict TLS: %v", err)
	}
	defer func() {
		if closeErr := strictTLS.Close(); closeErr != nil {
			t.Errorf("close strictTLS: %v", closeErr)
		}
	}()
	if tlsErr := strictTLS.Connect(); tlsErr == nil {
		t.Fatal("expected TLS verification error when TLSSkipVerify=false")
	} else if reason := classifyError(tlsErr); reason != "tls" {
		t.Fatalf("classifyError(%v) = %q, want tls", tlsErr, reason)
	}

	skipTLS, err := NewMQTTSender(MQTTSenderOptions{
		ID:               "mqtt_tls_skip",
		ImageMode:        ImageModeBase64,
		Broker:           "tls://" + tlsAddr,
		ClientID:         "zhulong-tls-skip",
		Username:         "ops",
		Password:         "secret",
		Topic:            "zhulong/events",
		ConnectTimeout:   2 * time.Second,
		DisableReconnect: true,
		TLSSkipVerify:    true,
		AllowLoopback:    true,
	})
	if err != nil {
		t.Fatalf("NewMQTTSender skip TLS: %v", err)
	}
	defer func() {
		if closeErr := skipTLS.Close(); closeErr != nil {
			t.Errorf("close skipTLS: %v", closeErr)
		}
	}()
	if sendErr := skipTLS.Send(context.Background(), Delivery{
		Event: eventtypes.AlarmEvent{ID: "01TLSOK", CapturedAt: time.Now().UTC()},
	}); sendErr != nil {
		t.Fatalf("expected TLS + auth publish to succeed with TLSSkipVerify=true, got %v", sendErr)
	}

	// 3. 0-byte corrupted image in base64 mode must be omitted instead of emitting empty ImageInfo.
	emptySender, err := NewMQTTSender(MQTTSenderOptions{
		ID:            "mqtt_empty_img",
		ImageMode:     ImageModeBase64,
		Broker:        "tcp://127.0.0.1:1",
		ClientID:      "zhulong-empty-img",
		Topic:         "zhulong/events",
		Media:         &fakeMediaService{files: map[string][]byte{"snapshots/cam/empty.jpg": {}}},
		AllowLoopback: true,
	})
	if err != nil {
		t.Fatalf("NewMQTTSender empty img: %v", err)
	}
	imgs := emptySender.inlineImages(context.Background(), eventtypes.AlarmEvent{
		ID: "01EMPTY", CameraID: "cam", ImagePath: "snapshots/cam/empty.jpg", ImageReady: true,
	})
	if imgs != nil {
		t.Fatalf("0-byte corrupted image must be omitted, got %+v", imgs)
	}
}

func startInProcessBrokerAtAddr(t *testing.T, addr string) func() {
	t.Helper()
	server := mochi.New(nil)
	if err := server.AddHook(new(auth.AllowHook), nil); err != nil {
		t.Fatalf("add allow hook: %v", err)
	}
	if err := server.AddListener(listeners.NewTCP(listeners.Config{ID: "tcp-fixed", Address: addr})); err != nil {
		t.Fatalf("add tcp listener: %v", err)
	}
	go func() {
		if err := server.Serve(); err != nil {
			return
		}
	}()
	time.Sleep(50 * time.Millisecond)
	return func() {
		closeMochiServerSafely(t, server)
	}
}

func TestMQTTSenderAutoReconnectRecovery(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick free port: %v", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("close temp listener: %v", err)
	}

	stopFirst := startInProcessBrokerAtAddr(t, addr)
	var stopFirstOnce sync.Once
	closeFirst := func() { stopFirstOnce.Do(stopFirst) }
	defer closeFirst()

	connectedCh := make(chan struct{}, 4)
	lostCh := make(chan struct{}, 4)
	sender, err := NewMQTTSender(MQTTSenderOptions{
		ID:             "mqtt_reconnect_recover",
		ImageMode:      ImageModeBase64,
		Broker:         "tcp://" + addr,
		ClientID:       "zhulong-recover-1",
		Topic:          "zhulong/events/recover",
		QoS:            1,
		KeepAlive:      5 * time.Second,
		ConnectTimeout: 2 * time.Second,
		AllowLoopback:  true,
	})
	if err != nil {
		t.Fatalf("NewMQTTSender: %v", err)
	}
	defer func() {
		if closeErr := sender.Close(); closeErr != nil {
			t.Errorf("Close: %v", closeErr)
		}
	}()
	sender.SetConnectionHooks(
		func() {
			select {
			case connectedCh <- struct{}{}:
			default:
			}
		},
		func(error) {
			select {
			case lostCh <- struct{}{}:
			default:
			}
		},
	)

	if err := sender.Connect(); err != nil {
		t.Fatalf("initial Connect: %v", err)
	}
	select {
	case <-connectedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial OnConnect")
	}

	// Bounce the broker on the same port and confirm Paho auto-reconnects and Send succeeds.
	closeFirst()
	select {
	case <-lostCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ConnectionLost")
	}

	stopSecond := startInProcessBrokerAtAddr(t, addr)
	defer stopSecond()

	select {
	case <-connectedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for auto-reconnect OnConnect after broker restart")
	}

	if err := sender.Send(context.Background(), Delivery{
		Event: eventtypes.AlarmEvent{ID: "01RECOVERED", CameraID: "cam_1", CapturedAt: time.Now().UTC()},
		Seq:   2,
	}); err != nil {
		t.Fatalf("Send after reconnect recovery failed: %v", err)
	}
}
