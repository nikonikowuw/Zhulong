package alertpush

// Request parsing and validation for webhook and MQTT destination create/update flows.

import (
	"encoding/json"
	"fmt"
	"strings"
)

func (h *Handler) parseCreateRequest(
	req CreateAlertDestinationRequest,
) (*AlertDestination, destinationSecret, error) {
	eventsEnabled := true
	if req.EventsEnabled != nil {
		eventsEnabled = *req.EventsEnabled
	}
	var heartbeatEnabled bool
	if req.HeartbeatEnabled != nil {
		heartbeatEnabled = *req.HeartbeatEnabled
	}
	if !eventsEnabled && !heartbeatEnabled {
		return nil, nil, newFieldError(
			"eventsEnabled",
			CodeAlertCapabilityRequired,
			"at least one of eventsEnabled or heartbeatEnabled must be true",
			ErrInvalidConfig,
		)
	}

	imageMode := strings.TrimSpace(req.ImageMode)
	if !eventsEnabled && imageMode == "" {
		imageMode = ImageModeURL
	}

	channelType := strings.TrimSpace(req.ChannelType)
	dest := &AlertDestination{
		Name:             strings.TrimSpace(req.Name),
		ChannelType:      channelType,
		Enabled:          true,
		EventsEnabled:    eventsEnabled,
		HeartbeatEnabled: heartbeatEnabled,
		ImageMode:        imageMode,
	}

	if err := validateDestinationName(dest.Name); err != nil {
		return nil, nil, err
	}

	filterJSON, err := marshalFilterInfo(req.Filter)
	if err != nil {
		return nil, nil, err
	}
	dest.FilterJSON = filterJSON

	switch channelType {
	case ChannelTypeWebhook:
		sec, err := h.parseWebhookCreate(dest, req)
		return dest, sec, err
	case ChannelTypeMQTT:
		sec, err := h.parseMQTTCreate(dest, req)
		return dest, sec, err
	default:
		return nil, nil, newFieldError(
			"channelType",
			"INVALID_VALUE",
			fmt.Sprintf("unsupported channel type %q", channelType),
			ErrInvalidChannelType,
		)
	}
}

func (h *Handler) parseWebhookCreate(
	dest *AlertDestination,
	req CreateAlertDestinationRequest,
) (*webhookSecret, error) {
	allowLoopback := h.allowLoopback()
	rawURL := derefTrimmed(req.Config.URL)
	if err := validateWebhookURLField("config.url", rawURL, allowLoopback); err != nil {
		return nil, err
	}

	timeout := DefaultWebhookTimeoutSec
	if req.Config.TimeoutSeconds != nil {
		if err := validateWebhookTimeoutField(*req.Config.TimeoutSeconds); err != nil {
			return nil, err
		}
		timeout = *req.Config.TimeoutSeconds
	}
	authType := AuthTypeNone
	if req.Config.AuthType != nil {
		at := strings.TrimSpace(*req.Config.AuthType)
		if at != "" {
			if !isValidWebhookAuthType(at) {
				return nil, newFieldError(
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
	if dest.HeartbeatEnabled && req.Config.HeartbeatIntervalSeconds != nil {
		if err := validateHeartbeatIntervalField(*req.Config.HeartbeatIntervalSeconds); err != nil {
			return nil, err
		}
		hbInterval = *req.Config.HeartbeatIntervalSeconds
	}

	sec := &webhookSecret{
		URL: rawURL,
	}
	if dest.HeartbeatEnabled && req.Config.HeartbeatURL != nil {
		sec.HeartbeatURL = strings.TrimSpace(*req.Config.HeartbeatURL)
	}
	if err := applyWebhookSecretOverrides(sec, req.Secret, true); err != nil {
		return nil, err
	}
	normalizeWebhookAuthCredentials(authType, sec)
	if err := validateWebhookAuthCredentials(authType, sec); err != nil {
		return nil, err
	}
	if dest.HeartbeatEnabled {
		if err := validateWebhookHeartbeatOrigin(authType, sec, allowLoopback); err != nil {
			return nil, err
		}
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
		return nil, fmt.Errorf("marshal webhook config: %w", err)
	}
	dest.ConfigJSON = string(cfgJSON)
	return sec, nil
}

func (h *Handler) parseMQTTCreate(
	dest *AlertDestination,
	req CreateAlertDestinationRequest,
) (*mqttSecret, error) {
	allowLoopback := h.allowLoopback()
	broker := derefTrimmed(req.Config.Broker)
	if err := validateMQTTBrokerField(broker, allowLoopback); err != nil {
		return nil, err
	}
	topic := derefTrimmed(req.Config.Topic)
	if topic == "" {
		return nil, newFieldError("config.topic", "REQUIRED", "topic is required for mqtt", ErrInvalidConfig)
	}
	if strings.ContainsAny(topic, "+#") {
		return nil, newFieldError(
			"config.topic",
			CodeAlertMQTTWildcardForbidden,
			"mqtt publish topic must not contain wildcards",
			ErrInvalidConfig,
		)
	}

	var hbTopic string
	hbInterval := DefaultHeartbeatIntervalSeconds
	lwtEnabled := true
	if dest.HeartbeatEnabled {
		if req.Config.HeartbeatTopic != nil {
			hbTopic = strings.TrimSpace(*req.Config.HeartbeatTopic)
			if hbTopic != "" && strings.ContainsAny(hbTopic, "+#") {
				return nil, newFieldError(
					"config.heartbeatTopic",
					CodeAlertMQTTWildcardForbidden,
					"mqtt heartbeat topic must not contain wildcards",
					ErrInvalidConfig,
				)
			}
		}
		if req.Config.HeartbeatIntervalSeconds != nil {
			if err := validateHeartbeatIntervalField(*req.Config.HeartbeatIntervalSeconds); err != nil {
				return nil, err
			}
			hbInterval = *req.Config.HeartbeatIntervalSeconds
		}
		if req.Config.LWTEnabled != nil {
			lwtEnabled = *req.Config.LWTEnabled
		}
	}

	if req.Config.ClientID != nil {
		cID := strings.TrimSpace(*req.Config.ClientID)
		if err := validateMQTTClientID(cID); err != nil {
			return nil, err
		}
		if cID != "" {
			dest.MQTTClientID = &cID
		}
	}

	var qos uint8
	if req.Config.QoS != nil {
		if !isValidMQTTQoS(*req.Config.QoS) {
			return nil, newFieldError("config.qos", "MAX_VALUE", "mqtt qos must be 0, 1 or 2", ErrInvalidConfig)
		}
		qos = *req.Config.QoS
	}
	keepAlive := 30
	if req.Config.KeepAliveSeconds != nil {
		if err := validateKeepAliveField(*req.Config.KeepAliveSeconds); err != nil {
			return nil, err
		}
		keepAlive = *req.Config.KeepAliveSeconds
	}
	var inlineMaxKB int
	if req.Config.InlineMaxKB != nil {
		if err := validateInlineMaxKBField(*req.Config.InlineMaxKB); err != nil {
			return nil, err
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
		LWTEnabled:               &lwtEnabled,
		InlineMaxKB:              inlineMaxKB,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal mqtt config: %w", err)
	}
	dest.ConfigJSON = string(cfgJSON)

	sec := &mqttSecret{}
	if req.Secret != nil && req.Secret.Password != nil {
		sec.Password = *req.Secret.Password
	}
	return sec, nil
}

func (h *Handler) parseUpdateRequest(
	existing *AlertDestination,
	req UpdateAlertDestinationRequest,
) (UpdateParams, error) {
	if req.ChannelType != nil {
		requested := strings.TrimSpace(*req.ChannelType)
		if requested != existing.ChannelType {
			return UpdateParams{}, newFieldError(
				"channelType",
				CodeAlertChannelTypeImmutable,
				"channelType cannot be modified after creation",
				ErrInvalidConfig,
			)
		}
	}

	if req.ImageMode != nil && strings.TrimSpace(*req.ImageMode) == "" {
		return UpdateParams{}, newFieldError("imageMode", "REQUIRED", "imageMode cannot be empty", ErrInvalidConfig)
	}

	params := UpdateParams{
		Name:             req.Name,
		EventsEnabled:    req.EventsEnabled,
		HeartbeatEnabled: req.HeartbeatEnabled,
		ImageMode:        req.ImageMode,
	}

	if req.Filter != nil {
		fs, err := marshalFilterInfo(req.Filter)
		if err != nil {
			return UpdateParams{}, err
		}
		params.FilterJSON = &fs
	}

	effectiveHeartbeat := existing.HeartbeatEnabled
	if req.HeartbeatEnabled != nil {
		effectiveHeartbeat = *req.HeartbeatEnabled
	}

	switch existing.ChannelType {
	case ChannelTypeWebhook:
		if err := h.applyWebhookUpdate(existing, req, effectiveHeartbeat, &params); err != nil {
			return UpdateParams{}, err
		}
	case ChannelTypeMQTT:
		if err := h.applyMQTTUpdate(existing, req, effectiveHeartbeat, &params); err != nil {
			return UpdateParams{}, err
		}
	default:
		return UpdateParams{}, ErrInvalidChannelType
	}

	return params, nil
}

func (h *Handler) applyWebhookUpdate(
	existing *AlertDestination,
	req UpdateAlertDestinationRequest,
	effectiveHeartbeat bool,
	params *UpdateParams,
) error {
	var curCfg webhookConfig
	if existing.ConfigJSON != "" {
		if err := json.Unmarshal([]byte(existing.ConfigJSON), &curCfg); err != nil {
			return fmt.Errorf("unmarshal existing webhook config: %w", err)
		}
	}
	curSec, err := h.store.DecryptWebhookSecret(existing.ID, existing.SecretCiphertext)
	if err != nil {
		return fmt.Errorf("decrypt existing webhook secret: %w", err)
	}
	origSec := cloneWebhookSecret(curSec)
	allowLoopback := h.allowLoopback()

	if req.Config != nil {
		if req.Config.URL != nil {
			newURL := strings.TrimSpace(*req.Config.URL)
			if err := validateWebhookURLField("config.url", newURL, allowLoopback); err != nil {
				return err
			}
			curSec.URL = newURL
		}
		if effectiveHeartbeat && req.Config.HeartbeatURL != nil {
			trimmed := strings.TrimSpace(*req.Config.HeartbeatURL)
			if trimmed != "" {
				if err := validateWebhookURLField("config.heartbeatUrl", trimmed, allowLoopback); err != nil {
					return err
				}
			}
			curSec.HeartbeatURL = trimmed
		}
		if req.Config.AuthType != nil {
			authType := strings.TrimSpace(*req.Config.AuthType)
			if authType == "" {
				return newFieldError("config.authType", "REQUIRED", "authType cannot be empty", ErrInvalidConfig)
			}
			if !isValidWebhookAuthType(authType) {
				return newFieldError(
					"config.authType",
					"INVALID_VALUE",
					fmt.Sprintf("unsupported webhook authType %q", authType),
					ErrInvalidConfig,
				)
			}
			curCfg.AuthType = authType
		}
		if req.Config.TimeoutSeconds != nil {
			if err := validateWebhookTimeoutField(*req.Config.TimeoutSeconds); err != nil {
				return err
			}
			curCfg.TimeoutSeconds = *req.Config.TimeoutSeconds
		}
		if req.Config.TLSSkipVerify != nil {
			curCfg.TLSSkipVerify = *req.Config.TLSSkipVerify
		}
		if effectiveHeartbeat && req.Config.HeartbeatIntervalSeconds != nil {
			if err := validateHeartbeatIntervalField(*req.Config.HeartbeatIntervalSeconds); err != nil {
				return err
			}
			curCfg.HeartbeatIntervalSeconds = *req.Config.HeartbeatIntervalSeconds
		}
	}

	if err := applyWebhookSecretOverrides(curSec, req.Secret, true); err != nil {
		return err
	}

	// Normalize and validate by auth_type
	normalizeWebhookAuthCredentials(curCfg.AuthType, curSec)
	if err := validateWebhookAuthCredentials(curCfg.AuthType, curSec); err != nil {
		return err
	}
	if effectiveHeartbeat {
		if err := validateWebhookHeartbeatOrigin(curCfg.AuthType, curSec, allowLoopback); err != nil {
			return err
		}
	}

	if req.Config != nil {
		cb, err := json.Marshal(curCfg)
		if err != nil {
			return fmt.Errorf("marshal webhook config: %w", err)
		}
		cs := string(cb)
		params.ConfigJSON = &cs
	}
	if !webhookSecretsEqual(origSec, curSec) || len(existing.SecretCiphertext) == 0 {
		params.SecretRaw = curSec
	}
	return nil
}

func (h *Handler) applyMQTTUpdate(
	existing *AlertDestination,
	req UpdateAlertDestinationRequest,
	effectiveHeartbeat bool,
	params *UpdateParams,
) error {
	var curCfg mqttConfig
	if existing.ConfigJSON != "" {
		if err := json.Unmarshal([]byte(existing.ConfigJSON), &curCfg); err != nil {
			return fmt.Errorf("unmarshal existing mqtt config: %w", err)
		}
	}
	curSec, err := h.store.DecryptMQTTSecret(existing.ID, existing.SecretCiphertext)
	if err != nil {
		return fmt.Errorf("decrypt existing mqtt secret: %w", err)
	}
	origSec := *curSec
	allowLoopback := h.allowLoopback()

	if req.Config != nil {
		if req.Config.Broker != nil {
			newBroker := strings.TrimSpace(*req.Config.Broker)
			if err := validateMQTTBrokerField(newBroker, allowLoopback); err != nil {
				return err
			}
			curCfg.Broker = newBroker
		}
		if req.Config.Username != nil {
			curCfg.Username = strings.TrimSpace(*req.Config.Username)
		}
		if req.Config.Topic != nil {
			newTopic := strings.TrimSpace(*req.Config.Topic)
			if newTopic == "" {
				return newFieldError("config.topic", "REQUIRED", "topic is required for mqtt", ErrInvalidConfig)
			}
			if strings.ContainsAny(newTopic, "+#") {
				return newFieldError(
					"config.topic",
					CodeAlertMQTTWildcardForbidden,
					"mqtt topic must not contain wildcards",
					ErrInvalidConfig,
				)
			}
			curCfg.Topic = newTopic
		}
		if effectiveHeartbeat {
			if req.Config.HeartbeatTopic != nil {
				trimmed := strings.TrimSpace(*req.Config.HeartbeatTopic)
				if trimmed != "" && strings.ContainsAny(trimmed, "+#") {
					return newFieldError(
						"config.heartbeatTopic",
						CodeAlertMQTTWildcardForbidden,
						"mqtt heartbeat topic must not contain wildcards",
						ErrInvalidConfig,
					)
				}
				curCfg.HeartbeatTopic = trimmed
			}
			if req.Config.HeartbeatIntervalSeconds != nil {
				if err := validateHeartbeatIntervalField(*req.Config.HeartbeatIntervalSeconds); err != nil {
					return err
				}
				curCfg.HeartbeatIntervalSeconds = *req.Config.HeartbeatIntervalSeconds
			}
			if req.Config.LWTEnabled != nil {
				lwt := *req.Config.LWTEnabled
				curCfg.LWTEnabled = &lwt
			}
		}
		if req.Config.QoS != nil {
			if !isValidMQTTQoS(*req.Config.QoS) {
				return newFieldError("config.qos", "MAX_VALUE", "mqtt qos must be 0, 1 or 2", ErrInvalidConfig)
			}
			curCfg.QoS = *req.Config.QoS
		}
		if req.Config.KeepAliveSeconds != nil {
			if err := validateKeepAliveField(*req.Config.KeepAliveSeconds); err != nil {
				return err
			}
			curCfg.KeepAliveSeconds = *req.Config.KeepAliveSeconds
		}
		if req.Config.TLSSkipVerify != nil {
			curCfg.TLSSkipVerify = *req.Config.TLSSkipVerify
		}
		if req.Config.InlineMaxKB != nil {
			if err := validateInlineMaxKBField(*req.Config.InlineMaxKB); err != nil {
				return err
			}
			curCfg.InlineMaxKB = *req.Config.InlineMaxKB
		}

		if req.Config.ClientID != nil {
			cID := strings.TrimSpace(*req.Config.ClientID)
			if err := validateMQTTClientID(cID); err != nil {
				return err
			}
			params.ClientID = &cID
		}
	}

	if req.Secret != nil && req.Secret.Password != nil {
		curSec.Password = *req.Secret.Password
	}

	if req.Config != nil {
		cb, err := json.Marshal(curCfg)
		if err != nil {
			return fmt.Errorf("marshal mqtt config: %w", err)
		}
		cs := string(cb)
		params.ConfigJSON = &cs
	}
	if *curSec != origSec || len(existing.SecretCiphertext) == 0 {
		params.SecretRaw = curSec
	}
	return nil
}
