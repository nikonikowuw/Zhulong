package alertpush

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/contracts/eventtypes"
	"github.com/nikonikowuw/Zhulong/internal/platform/idutil"
)

var (
	ErrPublicBaseURLNotConfigured = errors.New("public_base_url is required for url image mode")
	ErrInvalidChannelType         = errors.New("invalid channel_type")
	ErrInvalidImageMode           = errors.New("invalid image_mode for channel_type")
	ErrInvalidConfig              = errors.New("invalid alert destination config")
	ErrInvalidFilterEventType     = errors.New("invalid filter event type")
	ErrReservedHeaderUsed         = errors.New("reserved header is not allowed in custom headers")
	ErrCrossOriginHeartbeatURL    = errors.New(
		"heartbeat_url must share origin with url when credentials are configured",
	)
)

// FieldValidationError describes a single field-level validation failure in domain terms
// without coupling the service layer to HTTP transport types.
type FieldValidationError struct {
	Field   string
	Code    string
	Message string
}

// ValidationError aggregates one or more field-level validation failures while matching
// ErrInvalidConfig and preserving an optional sentinel cause.
type ValidationError struct {
	Details []FieldValidationError
	Cause   error
}

// Error returns a concise human-readable description of the first validation failure.
func (e *ValidationError) Error() string {
	if e == nil || len(e.Details) == 0 {
		return ErrInvalidConfig.Error()
	}
	first := e.Details[0]
	if first.Message != "" {
		return fmt.Sprintf("%s: %s", first.Field, first.Message)
	}
	return fmt.Sprintf("%s: %s", first.Field, first.Code)
}

// Unwrap exposes the optional domain cause sentinel.
func (e *ValidationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is allows callers checking errors.Is(err, ErrInvalidConfig) to match field validation errors.
func (e *ValidationError) Is(target error) bool {
	return target == ErrInvalidConfig
}

func newFieldError(field, code, message string, cause error) *ValidationError {
	return &ValidationError{
		Details: []FieldValidationError{{
			Field:   field,
			Code:    code,
			Message: message,
		}},
		Cause: cause,
	}
}

// ServiceOptions holds dependencies for constructing a Service.
type ServiceOptions struct {
	Store        *Store
	Dispatcher   *Dispatcher
	Signer       *URLSigner
	Media        MediaReader
	GalleryMedia MediaReader
	Config       Config
	Logger       *zap.Logger
}

// Service provides high-level domain operations for alert push destinations.
type Service struct {
	store        *Store
	dispatcher   *Dispatcher
	signer       *URLSigner
	media        MediaReader
	galleryMedia MediaReader
	config       Config
	logger       *zap.Logger
}

// UpdateParams contains mutable fields for updating an alert destination.
type UpdateParams struct {
	Name             *string
	EventsEnabled    *bool
	HeartbeatEnabled *bool
	ImageMode        *string
	ConfigJSON       *string
	FilterJSON       *string
	SecretRaw        destinationSecret
	ClientID         *string
}

// TestExecutionResult holds the result of a connection test.
type TestExecutionResult struct {
	OK        bool   `json:"ok"`
	LatencyMs int64  `json:"latencyMs"`
	Reason    string `json:"reason,omitempty"`
}

// NewService creates a new alertpush Service instance.
func NewService(opts ServiceOptions) *Service {
	logger := opts.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Service{
		store:        opts.Store,
		dispatcher:   opts.Dispatcher,
		signer:       opts.Signer,
		media:        opts.Media,
		galleryMedia: opts.GalleryMedia,
		config:       opts.Config,
		logger:       logger.Named("alertpush.service"),
	}
}

// Create validates and saves a new destination, then requests reload.
func (s *Service) Create(
	ctx context.Context,
	dest *AlertDestination,
	secretRaw destinationSecret,
) error {
	dest.Name = strings.TrimSpace(dest.Name)
	if err := validateDestinationName(dest.Name); err != nil {
		return err
	}
	if !dest.EventsEnabled && strings.TrimSpace(dest.ImageMode) == "" {
		dest.ImageMode = ImageModeURL
	}
	if err := s.validateDestination(dest, secretRaw); err != nil {
		return err
	}
	normalizedFilter, err := normalizeFilterJSON(dest.FilterJSON)
	if err != nil {
		return err
	}
	dest.FilterJSON = normalizedFilter

	dest.ID = idutil.New()

	// If MQTT, ensure mqtt_client_id is assigned
	if dest.ChannelType == ChannelTypeMQTT {
		if dest.MQTTClientID == nil || strings.TrimSpace(*dest.MQTTClientID) == "" {
			cID := effectiveMQTTClientID(dest.ID, nil)
			dest.MQTTClientID = &cID
		} else {
			cID := strings.TrimSpace(*dest.MQTTClientID)
			dest.MQTTClientID = &cID
		}
		conflict, err := s.store.CheckMQTTClientIDConflict(ctx, "", *dest.MQTTClientID)
		if err != nil {
			return err
		}
		if conflict {
			return ErrClientIDConflict
		}
	}

	ciphertext, err := s.store.EncryptSecret(dest.ID, secretRaw)
	if err != nil {
		return fmt.Errorf("encrypt secret: %w", err)
	}
	dest.SecretCiphertext = ciphertext

	if err := s.store.CreateWithLimit(ctx, dest, MaxDestinations); err != nil {
		return err
	}

	if s.dispatcher != nil {
		s.dispatcher.RequestReload()
	}
	return nil
}

// Update updates an existing destination.
func (s *Service) Update(
	ctx context.Context,
	existing *AlertDestination,
	params UpdateParams,
) error {
	if params.Name != nil {
		trimmed := strings.TrimSpace(*params.Name)
		if err := validateDestinationName(trimmed); err != nil {
			return err
		}
		existing.Name = trimmed
	}
	if params.EventsEnabled != nil {
		existing.EventsEnabled = *params.EventsEnabled
	}
	if params.HeartbeatEnabled != nil {
		existing.HeartbeatEnabled = *params.HeartbeatEnabled
	}
	if params.ImageMode != nil {
		trimmed := strings.TrimSpace(*params.ImageMode)
		if trimmed == "" {
			return newFieldError("imageMode", "REQUIRED", "image mode is required", ErrInvalidConfig)
		}
		existing.ImageMode = trimmed
	}
	if params.ConfigJSON != nil && strings.TrimSpace(*params.ConfigJSON) != "" {
		existing.ConfigJSON = strings.TrimSpace(*params.ConfigJSON)
	}
	if params.FilterJSON != nil && strings.TrimSpace(*params.FilterJSON) != "" {
		existing.FilterJSON = strings.TrimSpace(*params.FilterJSON)
	}

	if existing.ChannelType == ChannelTypeMQTT {
		// Preserve custom ClientID when params.ClientID is omitted; allow explicit empty
		// string to revert back to the deterministic auto-derived ClientID.
		var targetClientID string
		switch {
		case params.ClientID != nil:
			targetClientID = strings.TrimSpace(*params.ClientID)
		case existing.MQTTClientID != nil:
			targetClientID = strings.TrimSpace(*existing.MQTTClientID)
		}
		if targetClientID == "" {
			targetClientID = effectiveMQTTClientID(existing.ID, nil)
		}
		existing.MQTTClientID = &targetClientID
	}

	// Resolve effective secret for validation even when the caller omitted SecretRaw,
	// so config changes (e.g. auth_type) cannot bypass credential/URL/header checks.
	effectiveSecret := params.SecretRaw
	var persistedSecret destinationSecret
	if len(existing.SecretCiphertext) > 0 {
		switch existing.ChannelType {
		case ChannelTypeWebhook:
			sec, err := s.store.DecryptWebhookSecret(existing.ID, existing.SecretCiphertext)
			if err != nil {
				return fmt.Errorf("decrypt existing webhook secret: %w", err)
			}
			persistedSecret = sec
		case ChannelTypeMQTT:
			sec, err := s.store.DecryptMQTTSecret(existing.ID, existing.SecretCiphertext)
			if err != nil {
				return fmt.Errorf("decrypt existing mqtt secret: %w", err)
			}
			persistedSecret = sec
		}
	}
	if effectiveSecret == nil {
		effectiveSecret = persistedSecret
	}

	if err := s.validateDestination(existing, effectiveSecret); err != nil {
		return err
	}
	normalizedFilter, err := normalizeFilterJSON(existing.FilterJSON)
	if err != nil {
		return err
	}
	existing.FilterJSON = normalizedFilter

	if existing.ChannelType == ChannelTypeMQTT && existing.MQTTClientID != nil {
		conflict, err := s.store.CheckMQTTClientIDConflict(ctx, existing.ID, *existing.MQTTClientID)
		if err != nil {
			return err
		}
		if conflict {
			return ErrClientIDConflict
		}
	}

	// Skip re-encryption when the secret payload did not change so non-secret updates
	// (such as renaming a destination) preserve ciphertext and worker fingerprint.
	if params.SecretRaw != nil && shouldReencryptSecret(existing.SecretCiphertext, persistedSecret, params.SecretRaw) {
		ciphertext, err := s.store.EncryptSecret(existing.ID, params.SecretRaw)
		if err != nil {
			return fmt.Errorf("encrypt secret: %w", err)
		}
		existing.SecretCiphertext = ciphertext
	}

	if err := s.store.Update(ctx, existing); err != nil {
		return err
	}

	if s.dispatcher != nil {
		s.dispatcher.RequestReload()
	}
	return nil
}

func shouldReencryptSecret(existingCiphertext []byte, persisted, updated destinationSecret) bool {
	if len(existingCiphertext) == 0 || persisted == nil {
		return true
	}
	switch u := updated.(type) {
	case *webhookSecret:
		p, ok := persisted.(*webhookSecret)
		if !ok {
			return true
		}
		return !webhookSecretsEqual(p, u)
	case *mqttSecret:
		p, ok := persisted.(*mqttSecret)
		if !ok {
			return true
		}
		if p == nil {
			p = &mqttSecret{}
		}
		if u == nil {
			u = &mqttSecret{}
		}
		return *p != *u
	default:
		return true
	}
}

// SetEnabled toggles enabled state and requests reload.
func (s *Service) SetEnabled(ctx context.Context, id string, enabled bool) error {
	if err := s.store.SetEnabled(ctx, id, enabled); err != nil {
		return err
	}
	if s.dispatcher != nil {
		s.dispatcher.RequestReload()
	}
	return nil
}

// Delete removes destination, clears its cached runtime state, and requests reload.
func (s *Service) Delete(ctx context.Context, id string) error {
	if err := s.store.Delete(ctx, id); err != nil {
		return err
	}
	if s.dispatcher != nil {
		s.dispatcher.RemoveDestinationState(id)
		s.dispatcher.RequestReload()
	}
	return nil
}

// Test attempts sending a dummy ping/test event (or an immediate heartbeat when
// events are disabled) to the destination and records the result against the active
// destination status when testing a saved enabled destination.
func (s *Service) Test(
	ctx context.Context,
	dest *AlertDestination,
	secretRaw destinationSecret,
) (TestExecutionResult, error) {
	return s.TestWithOptions(ctx, dest, secretRaw, true)
}

// TestWithOptions executes a connectivity probe and updates the live destination's
// status only when recordRuntimeStatus is true (saved-target quick test, never edited drafts).
func (s *Service) TestWithOptions(
	ctx context.Context,
	dest *AlertDestination,
	secretRaw destinationSecret,
	recordRuntimeStatus bool,
) (TestExecutionResult, error) {
	const testTimeout = 10 * time.Second
	testCtx, cancel := context.WithTimeout(ctx, testTimeout)
	defer cancel()

	if !dest.EventsEnabled && strings.TrimSpace(dest.ImageMode) == "" {
		dest.ImageMode = ImageModeURL
	}
	if err := s.validateDestination(dest, secretRaw); err != nil {
		return TestExecutionResult{OK: false, Reason: "config_invalid"}, err
	}

	var (
		sender Sender
		err    error
	)
	switch dest.ChannelType {
	case ChannelTypeWebhook:
		sec, ok := secretRaw.(*webhookSecret)
		if !ok || sec == nil || strings.TrimSpace(sec.URL) == "" {
			return TestExecutionResult{OK: false, Reason: "config_invalid"}, newFieldError(
				"config.url",
				"REQUIRED",
				"url is required for webhook",
				ErrInvalidConfig,
			)
		}
		sender, err = s.buildTestWebhookSender(dest, sec, testTimeout)
		if err != nil {
			return TestExecutionResult{OK: false, Reason: classifyError(err)}, nil
		}
	case ChannelTypeMQTT:
		sec, ok := secretRaw.(*mqttSecret)
		if !ok || sec == nil {
			sec = &mqttSecret{}
		}
		sender, err = s.buildTestMQTTSender(dest, sec)
		if err != nil {
			return TestExecutionResult{OK: false, Reason: classifyError(err)}, nil
		}
	default:
		return TestExecutionResult{OK: false, Reason: "unsupported_channel"}, ErrInvalidChannelType
	}
	defer func() {
		if closeErr := sender.Close(); closeErr != nil {
			s.logger.Debug("close test sender", zap.Error(closeErr))
		}
	}()

	start := time.Now()
	sendErr := s.sendTestProbe(testCtx, sender, dest)
	latency := time.Since(start).Milliseconds()

	success := sendErr == nil
	var reason string
	if sendErr != nil {
		reason = classifyError(sendErr)
	}

	if recordRuntimeStatus && dest.ID != "" && dest.Enabled && s.dispatcher != nil {
		s.dispatcher.UpdateTestResult(dest.ID, success, reason)
	}

	return TestExecutionResult{
		OK:        success,
		LatencyMs: latency,
		Reason:    reason,
	}, nil
}

func (s *Service) sendTestProbe(ctx context.Context, sender Sender, dest *AlertDestination) error {
	if !dest.EventsEnabled && dest.HeartbeatEnabled {
		// Connectivity probes always use seq 0 so they never collide with real monotonic stream seq >= 1.
		snap := resolveHeartbeatSnapshot(ctx, s.config.HeartbeatSnapshot, s.config.PublicBaseURL)
		return sender.SendHeartbeat(ctx, snap, 0)
	}
	// The probe is a v1 alarm with seq 0: a real destination counter is never consumed.
	testEvent := eventtypes.AlarmEvent{
		ID:         idutil.New(),
		EventType:  eventtypes.EventTypeAlarm,
		CameraID:   "test_cam",
		CapturedAt: time.Now().UTC(),
		Alarm: &eventtypes.AlarmEventData{
			AlarmType: "test_ping",
			Score:     1.0,
		},
	}
	return sender.Send(ctx, Delivery{Event: testEvent, Seq: 0})
}

func (s *Service) buildTestWebhookSender(
	dest *AlertDestination,
	sec *webhookSecret,
	maxTimeout time.Duration,
) (Sender, error) {
	var cfg webhookConfig
	if dest.ConfigJSON != "" {
		if err := json.Unmarshal([]byte(dest.ConfigJSON), &cfg); err != nil {
			return nil, fmt.Errorf("unmarshal webhook config: %w", err)
		}
	}

	timeout := 5 * time.Second
	if cfg.TimeoutSeconds >= 1 && cfg.TimeoutSeconds <= 30 {
		timeout = time.Duration(cfg.TimeoutSeconds) * time.Second
	}
	if maxTimeout > 0 && timeout > maxTimeout {
		timeout = maxTimeout
	}

	return NewWebhookSender(WebhookSenderOptions{
		ID:                dest.ID,
		Name:              dest.Name,
		ImageMode:         dest.ImageMode,
		SkipImageURLCheck: !dest.EventsEnabled,
		PublicBaseURL:     s.config.PublicBaseURL,
		SignedURLTTL:      s.config.SignedURLTTL,
		Signer:            s.signer,
		Media:             s.media,
		GalleryMedia:      s.galleryMedia,
		URL:               strings.TrimSpace(sec.URL),
		HeartbeatURL:      strings.TrimSpace(sec.HeartbeatURL),
		AuthType:          cfg.AuthType,
		Token:             sec.Token,
		Username:          sec.Username,
		Password:          sec.Password,
		SigningSecret:     sec.SigningSecret,
		Headers:           sec.Headers,
		Timeout:           timeout,
		TLSSkipVerify:     cfg.TLSSkipVerify,
		AllowLoopback:     s.config.AllowLoopback,
		Identity:          s.config.DeviceID,
		Logger:            s.logger,
	})
}

func (s *Service) buildTestMQTTSender(dest *AlertDestination, sec *mqttSecret) (Sender, error) {
	var cfg mqttConfig
	if dest.ConfigJSON != "" {
		if err := json.Unmarshal([]byte(dest.ConfigJSON), &cfg); err != nil {
			return nil, fmt.Errorf("unmarshal mqtt config: %w", err)
		}
	}

	keepAlive := 30 * time.Second
	if isValidKeepAliveSeconds(cfg.KeepAliveSeconds) {
		keepAlive = time.Duration(cfg.KeepAliveSeconds) * time.Second
	}

	// Probe connectivity must strictly use a transient ClientID to avoid kicking
	// online workers off broker, and never arm LWT / graceful offline notices.
	clientID := "test-probe-" + idutil.New()[:12]

	return NewMQTTSender(MQTTSenderOptions{
		ID:                dest.ID,
		Name:              dest.Name,
		ImageMode:         dest.ImageMode,
		SkipImageURLCheck: !dest.EventsEnabled,
		PublicBaseURL:     s.config.PublicBaseURL,
		SignedURLTTL:      s.config.SignedURLTTL,
		Signer:            s.signer,
		Media:             s.media,
		GalleryMedia:      s.galleryMedia,
		Broker:            strings.TrimSpace(cfg.Broker),
		ClientID:          clientID,
		Username:          cfg.Username,
		Password:          sec.Password,
		Topic:             strings.TrimSpace(cfg.Topic),
		HeartbeatEnabled:  dest.HeartbeatEnabled,
		HeartbeatTopic:    strings.TrimSpace(cfg.HeartbeatTopic),
		LWTEnabled:        false,
		QoS:               cfg.QoS,
		KeepAlive:         keepAlive,
		TLSSkipVerify:     cfg.TLSSkipVerify,
		AllowLoopback:     s.config.AllowLoopback,
		DisableReconnect:  true,
		InlineMaxBytes:    int64(normalizeInlineMaxKB(cfg.InlineMaxKB)) * 1024,
		Identity:          s.config.DeviceID,
		Logger:            s.logger,
	})
}
