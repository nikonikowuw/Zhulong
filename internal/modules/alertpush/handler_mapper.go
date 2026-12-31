package alertpush

// Response projection, validation error mapping, and credential/filter helpers.

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
	"github.com/nikonikowuw/Zhulong/internal/platform/httputil"
)

func (h *Handler) toResponse(
	dest *AlertDestination,
	status AlertDestinationStatus,
) (AlertDestinationResponse, error) {
	resp := AlertDestinationResponse{
		ID:               dest.ID,
		Name:             dest.Name,
		ChannelType:      dest.ChannelType,
		Enabled:          dest.Enabled,
		EventsEnabled:    dest.EventsEnabled,
		HeartbeatEnabled: dest.HeartbeatEnabled,
		ImageMode:        dest.ImageMode,
		Status:           status,
	}

	var filter destinationFilter
	if dest.FilterJSON != "" {
		if err := json.Unmarshal([]byte(dest.FilterJSON), &filter); err != nil {
			return AlertDestinationResponse{}, fmt.Errorf("unmarshal filter json: %w", err)
		}
	}
	filter.normalize()
	resp.Filter = AlertDestinationFilterInfo{
		EventTypes:   nonNilStrings(filter.EventTypes),
		AlgorithmIDs: nonNilStrings(filter.AlgorithmIDs),
		CameraIDs:    nonNilStrings(filter.CameraIDs),
	}

	switch dest.ChannelType {
	case ChannelTypeWebhook:
		var cfg webhookConfig
		if dest.ConfigJSON != "" {
			if err := json.Unmarshal([]byte(dest.ConfigJSON), &cfg); err != nil {
				return AlertDestinationResponse{}, fmt.Errorf("unmarshal webhook config: %w", err)
			}
		}
		hbInterval := normalizeHeartbeatInterval(cfg.HeartbeatIntervalSeconds)
		tlsSkip := cfg.TLSSkipVerify
		if cfg.AuthType != "" {
			at := cfg.AuthType
			resp.Config.AuthType = &at
		}
		resp.Config.TimeoutSeconds = &cfg.TimeoutSeconds
		resp.Config.TLSSkipVerify = &tlsSkip
		resp.Config.HeartbeatIntervalSeconds = &hbInterval

		sec, err := h.store.DecryptWebhookSecret(dest.ID, dest.SecretCiphertext)
		if err != nil {
			h.logger.Error(
				"failed to decrypt webhook destination secret",
				zap.String("destination_id", dest.ID),
				zap.Error(err),
			)
		} else if sec != nil {
			if sec.URL != "" {
				u := sec.URL
				resp.Config.URL = &u
			}
			if sec.HeartbeatURL != "" {
				hbURL := sec.HeartbeatURL
				resp.Config.HeartbeatURL = &hbURL
			}
			resp.SecretSet = sec.Token != "" || sec.Password != ""
			resp.SigningSecretSet = sec.SigningSecret != ""
			if len(sec.Headers) > 0 {
				names := make([]string, 0, len(sec.Headers))
				for k := range sec.Headers {
					names = append(names, k)
				}
				slices.Sort(names)
				resp.HeaderNames = names
			}
		}
	case ChannelTypeMQTT:
		var cfg mqttConfig
		if dest.ConfigJSON != "" {
			if err := json.Unmarshal([]byte(dest.ConfigJSON), &cfg); err != nil {
				return AlertDestinationResponse{}, fmt.Errorf("unmarshal mqtt config: %w", err)
			}
		}
		hbInterval := normalizeHeartbeatInterval(cfg.HeartbeatIntervalSeconds)
		lwt := cfg.effectiveLWTEnabled()
		tlsSkip := cfg.TLSSkipVerify
		if cfg.Broker != "" {
			b := cfg.Broker
			resp.Config.Broker = &b
		}
		if cfg.Username != "" {
			username := cfg.Username
			resp.Config.Username = &username
		}
		if cfg.Topic != "" {
			t := cfg.Topic
			resp.Config.Topic = &t
		}
		if cfg.HeartbeatTopic != "" {
			hbTopic := cfg.HeartbeatTopic
			resp.Config.HeartbeatTopic = &hbTopic
		}
		resp.Config.LWTEnabled = &lwt
		resp.Config.QoS = &cfg.QoS
		resp.Config.KeepAliveSeconds = &cfg.KeepAliveSeconds
		resp.Config.TLSSkipVerify = &tlsSkip
		resp.Config.HeartbeatIntervalSeconds = &hbInterval
		inlineMaxKB := normalizeInlineMaxKB(cfg.InlineMaxKB)
		resp.Config.InlineMaxKB = &inlineMaxKB
		if dest.MQTTClientID != nil && *dest.MQTTClientID != "" {
			clientID := *dest.MQTTClientID
			resp.Config.ClientID = &clientID
		}

		sec, err := h.store.DecryptMQTTSecret(dest.ID, dest.SecretCiphertext)
		if err != nil {
			h.logger.Error(
				"failed to decrypt mqtt destination secret",
				zap.String("destination_id", dest.ID),
				zap.Error(err),
			)
		} else if sec != nil {
			resp.SecretSet = sec.Password != ""
		}
	}

	return resp, nil
}

func (h *Handler) writeValidationError(c *gin.Context, err error) {
	if errors.Is(err, ErrPublicBaseURLNotConfigured) {
		httputil.WriteError(c, apperr.Invalid(CodeAlertPublicBaseURLMissing, err.Error(), err))
		return
	}
	if errors.Is(err, ErrInvalidImageMode) {
		httputil.WriteError(c, apperr.Invalid(CodeAlertImageModeUnsupported, err.Error(), err))
		return
	}
	if errors.Is(err, ErrInvalidFilterEventType) {
		httputil.WriteError(c, apperr.Invalid(CodeAlertEventTypeInvalid, err.Error(), err))
		return
	}
	var valErr *ValidationError
	if errors.As(err, &valErr) && len(valErr.Details) > 0 {
		details := make([]httputil.FieldDetail, len(valErr.Details))
		for i, d := range valErr.Details {
			details[i] = httputil.FieldDetail{
				Field:   d.Field,
				Code:    d.Code,
				Message: d.Message,
			}
		}
		httputil.WriteError(c, httputil.NewValidationError("Validation failed", details))
		return
	}
	httputil.WriteError(c, apperr.Invalid(CodeAlertDestinationConfigInvalid, err.Error(), err))
}

func marshalFilterInfo(info *AlertDestinationFilterInfo) (string, error) {
	filter := destinationFilter{
		EventTypes:   []string{},
		AlgorithmIDs: []string{},
		CameraIDs:    []string{},
	}
	if info != nil {
		filter.EventTypes = dedupePreserveEmpty(info.EventTypes)
		filter.AlgorithmIDs = nonNilStrings(dedupeTrimmed(info.AlgorithmIDs))
		filter.CameraIDs = nonNilStrings(dedupeTrimmed(info.CameraIDs))
	}
	filterBytes, err := json.Marshal(filter)
	if err != nil {
		return "", fmt.Errorf("marshal destination filter: %w", err)
	}
	return string(filterBytes), nil
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func derefTrimmed(s *string) string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(*s)
}

func sanitizeAuditName(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	clean := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, trimmed)
	runes := []rune(clean)
	if len(runes) > maxAuditTargetNameLen {
		return string(runes[:maxAuditTargetNameLen])
	}
	return clean
}

func normalizeWebhookAuthCredentials(authType string, sec *webhookSecret) {
	if sec == nil {
		return
	}
	switch authType {
	case "", AuthTypeNone:
		sec.Token = ""
		sec.Username = ""
		sec.Password = ""
	case AuthTypeBearer:
		sec.Username = ""
		sec.Password = ""
	case AuthTypeBasic:
		sec.Token = ""
	}
}

func applyWebhookSecretOverrides(
	sec *webhookSecret,
	input *AlertDestinationSecretInfo,
	checkHeaders bool,
) error {
	if input == nil {
		return nil
	}
	if input.Token != nil {
		sec.Token = *input.Token
	}
	if input.Username != nil {
		sec.Username = *input.Username
	}
	if input.Password != nil {
		sec.Password = *input.Password
	}
	if input.SigningSecret != nil {
		sec.SigningSecret = *input.SigningSecret
	}
	if input.Headers != nil {
		if checkHeaders {
			if err := validateWebhookHeaders(input.Headers); err != nil {
				return err
			}
		}
		sec.Headers = maps.Clone(input.Headers)
	}
	return nil
}

func validateWebhookAuthCredentials(authType string, sec *webhookSecret) error {
	switch authType {
	case AuthTypeBearer:
		if strings.TrimSpace(sec.Token) == "" {
			return newFieldError("secret.token", "REQUIRED", "token is required for bearer auth", ErrInvalidConfig)
		}
	case AuthTypeBasic:
		details := make([]FieldValidationError, 0, 2)
		if strings.TrimSpace(sec.Username) == "" {
			details = append(details, FieldValidationError{
				Field:   "secret.username",
				Code:    "REQUIRED",
				Message: "username is required for basic auth",
			})
		}
		if strings.TrimSpace(sec.Password) == "" {
			details = append(details, FieldValidationError{
				Field:   "secret.password",
				Code:    "REQUIRED",
				Message: "password is required for basic auth",
			})
		}
		if len(details) > 0 {
			return &ValidationError{Details: details, Cause: ErrInvalidConfig}
		}
	}
	return nil
}

func cloneWebhookSecret(sec *webhookSecret) *webhookSecret {
	if sec == nil {
		return &webhookSecret{}
	}
	return &webhookSecret{
		URL:           sec.URL,
		HeartbeatURL:  sec.HeartbeatURL,
		Token:         sec.Token,
		Username:      sec.Username,
		Password:      sec.Password,
		SigningSecret: sec.SigningSecret,
		Headers:       maps.Clone(sec.Headers),
	}
}

func webhookConfigsEqual(a, b webhookConfig) bool {
	return a.AuthType == b.AuthType &&
		a.TimeoutSeconds == b.TimeoutSeconds &&
		a.TLSSkipVerify == b.TLSSkipVerify &&
		normalizeHeartbeatInterval(a.HeartbeatIntervalSeconds) ==
			normalizeHeartbeatInterval(b.HeartbeatIntervalSeconds)
}

func webhookSecretsEqual(a, b *webhookSecret) bool {
	if a == nil {
		a = &webhookSecret{}
	}
	if b == nil {
		b = &webhookSecret{}
	}
	return a.URL == b.URL &&
		a.HeartbeatURL == b.HeartbeatURL &&
		a.Token == b.Token &&
		a.Username == b.Username &&
		a.Password == b.Password &&
		a.SigningSecret == b.SigningSecret &&
		maps.Equal(a.Headers, b.Headers)
}

func mqttConfigsEqual(a, b mqttConfig) bool {
	return a.Broker == b.Broker &&
		a.Username == b.Username &&
		a.Topic == b.Topic &&
		a.QoS == b.QoS &&
		a.KeepAliveSeconds == b.KeepAliveSeconds &&
		a.TLSSkipVerify == b.TLSSkipVerify &&
		a.HeartbeatTopic == b.HeartbeatTopic &&
		a.effectiveLWTEnabled() == b.effectiveLWTEnabled() &&
		normalizeHeartbeatInterval(a.HeartbeatIntervalSeconds) ==
			normalizeHeartbeatInterval(b.HeartbeatIntervalSeconds) &&
		normalizeInlineMaxKB(a.InlineMaxKB) == normalizeInlineMaxKB(b.InlineMaxKB)
}

func effectiveMQTTClientID(destID string, clientID *string) string {
	if clientID != nil && strings.TrimSpace(*clientID) != "" {
		return strings.TrimSpace(*clientID)
	}
	if len(destID) > 4 {
		return "z" + destID[4:]
	}
	return destID
}
