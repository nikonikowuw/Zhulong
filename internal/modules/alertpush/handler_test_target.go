package alertpush

// Resolution of existing and draft targets for alert destination probe requests.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

func (h *Handler) resolveTestTarget(
	ctx context.Context,
	req TestAlertDestinationRequest,
) (*AlertDestination, destinationSecret, bool, error) {
	if req.ID != "" {
		return h.resolveExistingTestTarget(ctx, req)
	}
	dest, sec, err := h.resolveDraftTestTarget(req)
	return dest, sec, true, err
}

func (h *Handler) resolveExistingTestTarget(
	ctx context.Context,
	req TestAlertDestinationRequest,
) (*AlertDestination, destinationSecret, bool, error) {
	existing, err := h.store.GetByID(ctx, req.ID)
	if err != nil {
		if errors.Is(err, ErrDestinationNotFound) {
			return nil, nil, false, err
		}
		return nil, nil, false, fmt.Errorf("%w: %w", errTestTargetStoreFailure, err)
	}

	if req.ChannelType != "" && strings.TrimSpace(req.ChannelType) != existing.ChannelType {
		return nil, nil, false, newFieldError(
			"channelType",
			CodeAlertChannelTypeImmutable,
			"channelType does not match existing destination",
			ErrInvalidConfig,
		)
	}

	origEvents := existing.EventsEnabled
	origHeartbeat := existing.HeartbeatEnabled
	origImageMode := existing.ImageMode

	if req.EventsEnabled != nil {
		existing.EventsEnabled = *req.EventsEnabled
	}
	if req.HeartbeatEnabled != nil {
		existing.HeartbeatEnabled = *req.HeartbeatEnabled
	}
	if req.ImageMode != "" {
		existing.ImageMode = strings.TrimSpace(req.ImageMode)
	}

	capabilitiesChanged := existing.EventsEnabled != origEvents ||
		existing.HeartbeatEnabled != origHeartbeat ||
		existing.ImageMode != origImageMode

	allowLoopback := h.allowLoopback()

	switch existing.ChannelType {
	case ChannelTypeWebhook:
		var cfg webhookConfig
		if existing.ConfigJSON != "" {
			if err := json.Unmarshal([]byte(existing.ConfigJSON), &cfg); err != nil {
				return nil, nil, false, err
			}
		}
		origCfg := cfg
		if req.Config.AuthType != nil {
			authType := strings.TrimSpace(*req.Config.AuthType)
			if authType == "" {
				return nil, nil, false, newFieldError("config.authType", "REQUIRED", "authType is required", ErrInvalidConfig)
			}
			if !isValidWebhookAuthType(authType) {
				return nil, nil, false, newFieldError(
					"config.authType",
					"INVALID_VALUE",
					fmt.Sprintf("unsupported webhook authType %q", authType),
					ErrInvalidConfig,
				)
			}
			cfg.AuthType = authType
		}
		if req.Config.TimeoutSeconds != nil {
			if err := validateWebhookTimeoutField(*req.Config.TimeoutSeconds); err != nil {
				return nil, nil, false, err
			}
			cfg.TimeoutSeconds = *req.Config.TimeoutSeconds
		}
		if req.Config.TLSSkipVerify != nil {
			cfg.TLSSkipVerify = *req.Config.TLSSkipVerify
		}
		if existing.HeartbeatEnabled && req.Config.HeartbeatIntervalSeconds != nil {
			if err := validateHeartbeatIntervalField(*req.Config.HeartbeatIntervalSeconds); err != nil {
				return nil, nil, false, err
			}
			cfg.HeartbeatIntervalSeconds = *req.Config.HeartbeatIntervalSeconds
		}
		cfgBytes, err := json.Marshal(cfg)
		if err != nil {
			return nil, nil, false, err
		}
		existing.ConfigJSON = string(cfgBytes)

		sec, err := h.store.DecryptWebhookSecret(existing.ID, existing.SecretCiphertext)
		if err != nil {
			return nil, nil, false, err
		}
		origSec := cloneWebhookSecret(sec)

		// Security (U2): overriding the saved URL with a different origin must never
		// forward stored credentials, signing secrets, or custom headers to the new host.
		if req.Config.URL != nil {
			newURL := strings.TrimSpace(*req.Config.URL)
			if err := validateWebhookURLField("config.url", newURL, allowLoopback); err != nil {
				return nil, nil, false, err
			}
			if !sameOrigin(origSec.URL, newURL) {
				sec.Token = ""
				sec.Username = ""
				sec.Password = ""
				sec.SigningSecret = ""
				sec.Headers = nil
				sec.HeartbeatURL = ""
			}
			sec.URL = newURL
		}
		if existing.HeartbeatEnabled && req.Config.HeartbeatURL != nil {
			trimmed := strings.TrimSpace(*req.Config.HeartbeatURL)
			if trimmed != "" {
				if err := validateWebhookURLField("config.heartbeatUrl", trimmed, allowLoopback); err != nil {
					return nil, nil, false, err
				}
			}
			sec.HeartbeatURL = trimmed
		}
		if err := applyWebhookSecretOverrides(sec, req.Secret, true); err != nil {
			return nil, nil, false, err
		}
		normalizeWebhookAuthCredentials(cfg.AuthType, sec)
		if err := validateWebhookAuthCredentials(cfg.AuthType, sec); err != nil {
			return nil, nil, false, err
		}
		if existing.HeartbeatEnabled {
			if err := validateWebhookHeartbeatOrigin(cfg.AuthType, sec, allowLoopback); err != nil {
				return nil, nil, false, err
			}
		}
		isDraft := capabilitiesChanged ||
			!webhookConfigsEqual(origCfg, cfg) ||
			!webhookSecretsEqual(origSec, sec)
		return existing, sec, isDraft, nil

	case ChannelTypeMQTT:
		var cfg mqttConfig
		if existing.ConfigJSON != "" {
			if err := json.Unmarshal([]byte(existing.ConfigJSON), &cfg); err != nil {
				return nil, nil, false, err
			}
		}
		origCfg := cfg
		origClientID := effectiveMQTTClientID(existing.ID, existing.MQTTClientID)

		sec, err := h.store.DecryptMQTTSecret(existing.ID, existing.SecretCiphertext)
		if err != nil {
			return nil, nil, false, err
		}
		origSec := *sec

		// Security (U2): overriding the saved broker with a different broker must never
		// forward the stored MQTT password to the new broker.
		if req.Config.Broker != nil {
			newBroker := strings.TrimSpace(*req.Config.Broker)
			if err := validateMQTTBrokerField(newBroker, allowLoopback); err != nil {
				return nil, nil, false, err
			}
			if !sameMQTTBroker(origCfg.Broker, newBroker) {
				sec.Password = ""
			}
			cfg.Broker = newBroker
		}
		if req.Config.Username != nil {
			cfg.Username = strings.TrimSpace(*req.Config.Username)
		}
		if req.Config.Topic != nil {
			newTopic := strings.TrimSpace(*req.Config.Topic)
			if newTopic == "" {
				return nil, nil, false, newFieldError("config.topic", "REQUIRED", "topic is required for mqtt", ErrInvalidConfig)
			}
			if strings.ContainsAny(newTopic, "+#") {
				return nil, nil, false, newFieldError(
					"config.topic",
					CodeAlertMQTTWildcardForbidden,
					"mqtt publish topic must not contain wildcards",
					ErrInvalidConfig,
				)
			}
			cfg.Topic = newTopic
		}
		if existing.HeartbeatEnabled {
			if req.Config.HeartbeatTopic != nil {
				trimmed := strings.TrimSpace(*req.Config.HeartbeatTopic)
				if trimmed != "" && strings.ContainsAny(trimmed, "+#") {
					return nil, nil, false, newFieldError(
						"config.heartbeatTopic",
						CodeAlertMQTTWildcardForbidden,
						"mqtt heartbeat topic must not contain wildcards",
						ErrInvalidConfig,
					)
				}
				cfg.HeartbeatTopic = trimmed
			}
			if req.Config.HeartbeatIntervalSeconds != nil {
				if err := validateHeartbeatIntervalField(*req.Config.HeartbeatIntervalSeconds); err != nil {
					return nil, nil, false, err
				}
				cfg.HeartbeatIntervalSeconds = *req.Config.HeartbeatIntervalSeconds
			}
			if req.Config.LWTEnabled != nil {
				lwt := *req.Config.LWTEnabled
				cfg.LWTEnabled = &lwt
			}
		}
		if req.Config.QoS != nil {
			if !isValidMQTTQoS(*req.Config.QoS) {
				return nil, nil, false, newFieldError("config.qos", "MAX_VALUE", "mqtt qos must be 0, 1 or 2", ErrInvalidConfig)
			}
			cfg.QoS = *req.Config.QoS
		}
		if req.Config.KeepAliveSeconds != nil {
			if err := validateKeepAliveField(*req.Config.KeepAliveSeconds); err != nil {
				return nil, nil, false, err
			}
			cfg.KeepAliveSeconds = *req.Config.KeepAliveSeconds
		}
		if req.Config.TLSSkipVerify != nil {
			cfg.TLSSkipVerify = *req.Config.TLSSkipVerify
		}
		if req.Config.InlineMaxKB != nil {
			if err := validateInlineMaxKBField(*req.Config.InlineMaxKB); err != nil {
				return nil, nil, false, err
			}
			cfg.InlineMaxKB = *req.Config.InlineMaxKB
		}
		if req.Config.ClientID != nil {
			cID := strings.TrimSpace(*req.Config.ClientID)
			if err := validateMQTTClientID(cID); err != nil {
				return nil, nil, false, err
			}
			if cID != "" {
				existing.MQTTClientID = &cID
			} else {
				existing.MQTTClientID = nil
			}
		}
		cfgBytes, err := json.Marshal(cfg)
		if err != nil {
			return nil, nil, false, err
		}
		existing.ConfigJSON = string(cfgBytes)

		if req.Secret != nil && req.Secret.Password != nil {
			sec.Password = *req.Secret.Password
		}
		isDraft := capabilitiesChanged ||
			effectiveMQTTClientID(existing.ID, existing.MQTTClientID) != origClientID ||
			!mqttConfigsEqual(origCfg, cfg) ||
			*sec != origSec
		return existing, sec, isDraft, nil
	default:
		return nil, nil, false, ErrInvalidChannelType
	}
}

func (h *Handler) resolveDraftTestTarget(
	req TestAlertDestinationRequest,
) (*AlertDestination, destinationSecret, error) {
	eventsEnabled := true
	if req.EventsEnabled != nil {
		eventsEnabled = *req.EventsEnabled
	}
	var heartbeatEnabled bool
	if req.HeartbeatEnabled != nil {
		heartbeatEnabled = *req.HeartbeatEnabled
	}
	imageMode := strings.TrimSpace(req.ImageMode)
	if !eventsEnabled && imageMode == "" {
		imageMode = ImageModeURL
	}

	dest := &AlertDestination{
		ChannelType:      strings.TrimSpace(req.ChannelType),
		EventsEnabled:    eventsEnabled,
		HeartbeatEnabled: heartbeatEnabled,
		ImageMode:        imageMode,
	}

	allowLoopback := h.allowLoopback()

	switch dest.ChannelType {
	case ChannelTypeWebhook:
		rawURL := derefTrimmed(req.Config.URL)
		if err := validateWebhookURLField("config.url", rawURL, allowLoopback); err != nil {
			return nil, nil, err
		}
		timeout := DefaultWebhookTimeoutSec
		if req.Config.TimeoutSeconds != nil {
			if err := validateWebhookTimeoutField(*req.Config.TimeoutSeconds); err != nil {
				return nil, nil, err
			}
			timeout = *req.Config.TimeoutSeconds
		}
		authType := AuthTypeNone
		if req.Config.AuthType != nil {
			at := strings.TrimSpace(*req.Config.AuthType)
			if at != "" {
				if !isValidWebhookAuthType(at) {
					return nil, nil, newFieldError(
						"config.authType",
						"INVALID_VALUE",
						fmt.Sprintf("unsupported webhook authType %q", at),
						ErrInvalidConfig,
					)
				}
				authType = at
			}
		}
		hbInterval := DefaultHeartbeatIntervalSeconds
		if heartbeatEnabled && req.Config.HeartbeatIntervalSeconds != nil {
			if err := validateHeartbeatIntervalField(*req.Config.HeartbeatIntervalSeconds); err != nil {
				return nil, nil, err
			}
			hbInterval = *req.Config.HeartbeatIntervalSeconds
		}
		var tlsSkipVerify bool
		if req.Config.TLSSkipVerify != nil {
			tlsSkipVerify = *req.Config.TLSSkipVerify
		}
		cfgJSON, err := json.Marshal(webhookConfig{
			AuthType:                 authType,
			TimeoutSeconds:           timeout,
			TLSSkipVerify:            tlsSkipVerify,
			HeartbeatIntervalSeconds: hbInterval,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("marshal webhook config: %w", err)
		}
		dest.ConfigJSON = string(cfgJSON)

		sec := &webhookSecret{
			URL: rawURL,
		}
		if heartbeatEnabled && req.Config.HeartbeatURL != nil {
			sec.HeartbeatURL = strings.TrimSpace(*req.Config.HeartbeatURL)
		}
		if err := applyWebhookSecretOverrides(sec, req.Secret, true); err != nil {
			return nil, nil, err
		}
		normalizeWebhookAuthCredentials(authType, sec)
		if err := validateWebhookAuthCredentials(authType, sec); err != nil {
			return nil, nil, err
		}
		if heartbeatEnabled {
			if err := validateWebhookHeartbeatOrigin(authType, sec, allowLoopback); err != nil {
				return nil, nil, err
			}
		}
		return dest, sec, nil

	case ChannelTypeMQTT:
		broker := derefTrimmed(req.Config.Broker)
		if err := validateMQTTBrokerField(broker, allowLoopback); err != nil {
			return nil, nil, err
		}
		topic := derefTrimmed(req.Config.Topic)
		if topic == "" {
			return nil, nil, newFieldError("config.topic", "REQUIRED", "topic is required for mqtt", ErrInvalidConfig)
		}
		if strings.ContainsAny(topic, "+#") {
			return nil, nil, newFieldError(
				"config.topic",
				CodeAlertMQTTWildcardForbidden,
				"mqtt publish topic must not contain wildcards",
				ErrInvalidConfig,
			)
		}
		var qos uint8
		if req.Config.QoS != nil {
			if !isValidMQTTQoS(*req.Config.QoS) {
				return nil, nil, newFieldError("config.qos", "MAX_VALUE", "mqtt qos must be 0, 1 or 2", ErrInvalidConfig)
			}
			qos = *req.Config.QoS
		}
		keepAlive := 30
		if req.Config.KeepAliveSeconds != nil {
			if err := validateKeepAliveField(*req.Config.KeepAliveSeconds); err != nil {
				return nil, nil, err
			}
			keepAlive = *req.Config.KeepAliveSeconds
		}
		hbInterval := DefaultHeartbeatIntervalSeconds
		var hbTopic string
		if heartbeatEnabled {
			if req.Config.HeartbeatIntervalSeconds != nil {
				if err := validateHeartbeatIntervalField(*req.Config.HeartbeatIntervalSeconds); err != nil {
					return nil, nil, err
				}
				hbInterval = *req.Config.HeartbeatIntervalSeconds
			}
			if req.Config.HeartbeatTopic != nil {
				hbTopic = strings.TrimSpace(*req.Config.HeartbeatTopic)
				if hbTopic != "" && strings.ContainsAny(hbTopic, "+#") {
					return nil, nil, newFieldError(
						"config.heartbeatTopic",
						CodeAlertMQTTWildcardForbidden,
						"mqtt heartbeat topic must not contain wildcards",
						ErrInvalidConfig,
					)
				}
			}
		}
		var inlineMaxKB int
		if req.Config.InlineMaxKB != nil {
			if err := validateInlineMaxKBField(*req.Config.InlineMaxKB); err != nil {
				return nil, nil, err
			}
			inlineMaxKB = *req.Config.InlineMaxKB
		}
		var username string
		if req.Config.Username != nil {
			username = strings.TrimSpace(*req.Config.Username)
		}
		var tlsSkipVerify bool
		if req.Config.TLSSkipVerify != nil {
			tlsSkipVerify = *req.Config.TLSSkipVerify
		}
		cfgJSON, err := json.Marshal(mqttConfig{
			Broker:                   broker,
			Username:                 username,
			Topic:                    topic,
			QoS:                      qos,
			KeepAliveSeconds:         keepAlive,
			TLSSkipVerify:            tlsSkipVerify,
			HeartbeatIntervalSeconds: hbInterval,
			HeartbeatTopic:           hbTopic,
			InlineMaxKB:              inlineMaxKB,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("marshal mqtt config: %w", err)
		}
		dest.ConfigJSON = string(cfgJSON)
		if req.Config.ClientID != nil {
			cID := strings.TrimSpace(*req.Config.ClientID)
			if err := validateMQTTClientID(cID); err != nil {
				return nil, nil, err
			}
			if cID != "" {
				dest.MQTTClientID = &cID
			}
		}
		sec := &mqttSecret{}
		if req.Secret != nil && req.Secret.Password != nil {
			sec.Password = *req.Secret.Password
		}
		return dest, sec, nil
	default:
		return nil, nil, newFieldError(
			"channelType",
			"INVALID_VALUE",
			fmt.Sprintf("unsupported channel type %q", dest.ChannelType),
			ErrInvalidChannelType,
		)
	}
}
