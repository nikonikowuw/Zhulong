package alertpush

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"
)

func (s *Service) validateDestination(dest *AlertDestination, secretRaw destinationSecret) error {
	if !dest.EventsEnabled && !dest.HeartbeatEnabled {
		return newFieldError(
			"eventsEnabled",
			CodeAlertCapabilityRequired,
			"at least one of eventsEnabled or heartbeatEnabled must be true",
			ErrInvalidConfig,
		)
	}

	if dest.ChannelType != ChannelTypeWebhook && dest.ChannelType != ChannelTypeMQTT {
		return newFieldError(
			"channelType",
			"INVALID_VALUE",
			fmt.Sprintf("unsupported channel type %q", dest.ChannelType),
			ErrInvalidChannelType,
		)
	}
	if err := validateFilterEventTypes(dest.FilterJSON); err != nil {
		return err
	}

	// Validate protocol x image_mode matrix
	switch dest.ChannelType {
	case ChannelTypeWebhook:
		if dest.ImageMode != ImageModeURL && dest.ImageMode != ImageModeMultipart {
			return ErrInvalidImageMode
		}
		if err := validateWebhookTarget(
			dest.ConfigJSON,
			secretRaw,
			dest.HeartbeatEnabled,
			s.config.AllowLoopback,
		); err != nil {
			return err
		}
	case ChannelTypeMQTT:
		if dest.ImageMode != ImageModeURL && dest.ImageMode != ImageModeBase64 {
			return ErrInvalidImageMode
		}
		if err := validateMQTTTarget(
			dest.ConfigJSON,
			dest.MQTTClientID,
			dest.HeartbeatEnabled,
			s.config.AllowLoopback,
		); err != nil {
			return err
		}
	}

	needsPublicBaseURL := dest.EventsEnabled && dest.ImageMode == ImageModeURL
	if needsPublicBaseURL && strings.TrimSpace(s.config.PublicBaseURL) == "" {
		return ErrPublicBaseURLNotConfigured
	}

	return nil
}

func validateDestinationName(name string) error {
	if name == "" {
		return newFieldError("name", "REQUIRED", "destination name is required", ErrInvalidConfig)
	}
	if utf8.RuneCountInString(name) > MaxDestinationNameLength {
		return newFieldError(
			"name",
			"MAX_LENGTH",
			fmt.Sprintf("destination name must not exceed %d characters", MaxDestinationNameLength),
			ErrInvalidConfig,
		)
	}
	return nil
}

func validateWebhookTarget(
	configJSON string,
	secretRaw destinationSecret,
	heartbeatEnabled bool,
	allowLoopback bool,
) error {
	var cfg webhookConfig
	if strings.TrimSpace(configJSON) != "" {
		if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
			return newFieldError("config", "INVALID_FORMAT", err.Error(), ErrInvalidConfig)
		}
		if !isValidWebhookAuthType(cfg.AuthType) {
			return newFieldError(
				"config.authType",
				"INVALID_VALUE",
				fmt.Sprintf("unsupported webhook auth_type %q", cfg.AuthType),
				ErrInvalidConfig,
			)
		}
		if cfg.TimeoutSeconds != 0 {
			if err := validateWebhookTimeoutField(cfg.TimeoutSeconds); err != nil {
				return err
			}
		}
		if heartbeatEnabled && cfg.HeartbeatIntervalSeconds != 0 {
			if err := validateHeartbeatIntervalField(cfg.HeartbeatIntervalSeconds); err != nil {
				return err
			}
		}
	}

	sec, ok := secretRaw.(*webhookSecret)
	if !ok || sec == nil {
		return newFieldError("config.url", "REQUIRED", "url is required for webhook", ErrInvalidConfig)
	}
	if err := validateWebhookURLField("config.url", sec.URL, allowLoopback); err != nil {
		return err
	}
	if err := validateWebhookHeaders(sec.Headers); err != nil {
		return err
	}
	if err := validateWebhookAuthCredentials(cfg.AuthType, sec); err != nil {
		return err
	}
	if heartbeatEnabled {
		if err := validateWebhookHeartbeatOrigin(cfg.AuthType, sec, allowLoopback); err != nil {
			return err
		}
	}
	return nil
}

func validateWebhookTimeoutField(sec int) error {
	if sec < MinWebhookTimeoutSeconds {
		return newFieldError(
			"config.timeoutSeconds",
			"MIN_VALUE",
			fmt.Sprintf("timeoutSeconds must be at least %d", MinWebhookTimeoutSeconds),
			ErrInvalidConfig,
		)
	}
	if sec > MaxWebhookTimeoutSeconds {
		return newFieldError(
			"config.timeoutSeconds",
			"MAX_VALUE",
			fmt.Sprintf("timeoutSeconds must not exceed %d", MaxWebhookTimeoutSeconds),
			ErrInvalidConfig,
		)
	}
	return nil
}

func validateHeartbeatIntervalField(sec int) error {
	if sec < MinHeartbeatIntervalSeconds {
		return newFieldError(
			"config.heartbeatIntervalSeconds",
			"MIN_VALUE",
			fmt.Sprintf("heartbeatIntervalSeconds must be at least %d", MinHeartbeatIntervalSeconds),
			ErrInvalidConfig,
		)
	}
	if sec > MaxHeartbeatIntervalSeconds {
		return newFieldError(
			"config.heartbeatIntervalSeconds",
			"MAX_VALUE",
			fmt.Sprintf("heartbeatIntervalSeconds must not exceed %d", MaxHeartbeatIntervalSeconds),
			ErrInvalidConfig,
		)
	}
	return nil
}

func validateKeepAliveField(sec int) error {
	if sec < MinKeepAliveSeconds {
		return newFieldError(
			"config.keepAliveSeconds",
			"MIN_VALUE",
			fmt.Sprintf("keepAliveSeconds must be at least %d", MinKeepAliveSeconds),
			ErrInvalidConfig,
		)
	}
	if sec > MaxKeepAliveSeconds {
		return newFieldError(
			"config.keepAliveSeconds",
			"MAX_VALUE",
			fmt.Sprintf("keepAliveSeconds must not exceed %d", MaxKeepAliveSeconds),
			ErrInvalidConfig,
		)
	}
	return nil
}

func validateInlineMaxKBField(kb int) error {
	if kb < MinInlineMaxKB {
		return newFieldError(
			"config.inlineMaxKb",
			"MIN_VALUE",
			fmt.Sprintf("inlineMaxKb must be at least %d", MinInlineMaxKB),
			ErrInvalidConfig,
		)
	}
	if kb > MaxInlineMaxKB {
		return newFieldError(
			"config.inlineMaxKb",
			"MAX_VALUE",
			fmt.Sprintf("inlineMaxKb must not exceed %d", MaxInlineMaxKB),
			ErrInvalidConfig,
		)
	}
	return nil
}

func validateWebhookURLField(field, rawURL string, allowLoopback bool) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return newFieldError(field, "REQUIRED", "url is required for webhook", ErrInvalidConfig)
	}
	u, err := url.Parse(trimmed)
	scheme := ""
	if u != nil {
		scheme = strings.ToLower(u.Scheme)
	}
	isValidScheme := err == nil && u != nil && u.Host != "" && (scheme == "http" || scheme == "https")
	if !isValidScheme {
		return newFieldError(field, "INVALID_URL", "webhook url must be a valid http or https url", ErrInvalidConfig)
	}
	if u.User != nil {
		return newFieldError(
			field,
			CodeAlertURLUserinfoForbidden,
			"webhook url must not contain userinfo",
			ErrInvalidConfig,
		)
	}
	if err := validateWebhookTargetHost(u.Hostname(), allowLoopback); err != nil {
		return newFieldError(field, CodeAlertURLBlocked, err.Error(), err)
	}
	return nil
}

func validateWebhookHeartbeatOrigin(authType string, sec *webhookSecret, allowLoopback bool) error {
	hbURL := strings.TrimSpace(sec.HeartbeatURL)
	if hbURL == "" {
		return nil
	}
	if err := validateWebhookURLField("config.heartbeatUrl", hbURL, allowLoopback); err != nil {
		return err
	}
	hasCredentials := (authType != "" && authType != AuthTypeNone) ||
		len(sec.Headers) > 0 ||
		sec.SigningSecret != ""
	if hasCredentials && !sameOrigin(sec.URL, hbURL) {
		return newFieldError(
			"config.heartbeatUrl",
			CodeAlertHeartbeatCrossOrigin,
			ErrCrossOriginHeartbeatURL.Error(),
			ErrCrossOriginHeartbeatURL,
		)
	}
	return nil
}

func validateWebhookHeaders(headers map[string]string) error {
	if len(headers) == 0 {
		return nil
	}
	if len(headers) > MaxCustomHeaders {
		return newFieldError(
			"secret.headers",
			CodeAlertHeaderLimitExceeded,
			fmt.Sprintf("custom headers must not exceed %d entries", MaxCustomHeaders),
			ErrInvalidConfig,
		)
	}
	seen := make(map[string]struct{}, len(headers))
	for hk, hv := range headers {
		if !isValidHTTPHeaderName(hk) {
			return newFieldError(
				"secret.headers",
				CodeAlertHeaderInvalid,
				"invalid custom header name",
				ErrInvalidConfig,
			)
		}
		if isReservedHeader(hk) {
			return newFieldError(
				"secret.headers",
				CodeAlertHeaderReserved,
				ErrReservedHeaderUsed.Error(),
				ErrReservedHeaderUsed,
			)
		}
		lower := strings.ToLower(hk)
		if _, dup := seen[lower]; dup {
			return newFieldError(
				"secret.headers",
				CodeAlertHeaderDuplicate,
				"duplicate custom header name",
				ErrInvalidConfig,
			)
		}
		seen[lower] = struct{}{}

		if !isValidHTTPHeaderValue(hv) {
			return newFieldError(
				"secret.headers",
				CodeAlertHeaderInvalid,
				"invalid custom header value",
				ErrInvalidConfig,
			)
		}
	}
	return nil
}

// isValidHTTPHeaderName validates RFC 7230 §3.2.6 field-name token characters.
func isValidHTTPHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if !isHTTPTokenByte(c) {
			return false
		}
	}
	return true
}

func isHTTPTokenByte(c byte) bool {
	if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
		return true
	}
	switch c {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	default:
		return false
	}
}

// isValidHTTPHeaderValue rejects control bytes (NUL, CR, LF, DEL, etc.) per RFC 7230 §3.2.6.
func isValidHTTPHeaderValue(val string) bool {
	for i := range len(val) {
		c := val[i]
		if (c < 0x20 && c != '\t') || c == 0x7f {
			return false
		}
	}
	return true
}

// validateFilterEventTypes rejects anything outside the v1 short names. Unknown values are
// refused rather than dropped: silently dropping the last entry would turn the filter into
// "match everything".
func validateFilterEventTypes(filterJSON string) error {
	if strings.TrimSpace(filterJSON) == "" {
		return nil
	}
	var filter destinationFilter
	if err := json.Unmarshal([]byte(filterJSON), &filter); err != nil {
		return newFieldError("filter", "INVALID_FORMAT", err.Error(), ErrInvalidConfig)
	}
	for _, eventType := range filter.EventTypes {
		if !slices.Contains(filterEventTypes, strings.TrimSpace(eventType)) {
			return fmt.Errorf("%w: %q", ErrInvalidFilterEventType, eventType)
		}
	}
	return nil
}

// normalizeFilterJSON trims and deduplicates filter slices after validation succeeds.
func normalizeFilterJSON(filterJSON string) (string, error) {
	if strings.TrimSpace(filterJSON) == "" {
		return "{}", nil
	}
	var filter destinationFilter
	if err := json.Unmarshal([]byte(filterJSON), &filter); err != nil {
		return "", newFieldError("filter", "INVALID_FORMAT", err.Error(), ErrInvalidConfig)
	}
	filter.EventTypes = dedupePreserveEmpty(filter.EventTypes)
	filter.AlgorithmIDs = dedupeTrimmed(filter.AlgorithmIDs)
	filter.CameraIDs = dedupeTrimmed(filter.CameraIDs)
	b, err := json.Marshal(filter)
	if err != nil {
		return "", fmt.Errorf("marshal destination filter: %w", err)
	}
	return string(b), nil
}

func dedupePreserveEmpty(items []string) []string {
	if len(items) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(items))
	for _, raw := range items {
		v := strings.TrimSpace(raw)
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

func validateMQTTBrokerField(rawBroker string, allowLoopback bool) error {
	trimmed := strings.TrimSpace(rawBroker)
	if trimmed == "" {
		return newFieldError("config.broker", "REQUIRED", "broker url is required for mqtt", ErrInvalidConfig)
	}
	u, err := url.Parse(trimmed)
	if err != nil || u == nil || u.Scheme == "" || u.Host == "" {
		return newFieldError("config.broker", "INVALID_URL", "mqtt broker url must be valid", ErrInvalidConfig)
	}
	if u.User != nil {
		return newFieldError(
			"config.broker",
			CodeAlertURLUserinfoForbidden,
			"mqtt broker url must not contain userinfo",
			ErrInvalidConfig,
		)
	}
	if !isAllowedMQTTScheme(u.Scheme) {
		return newFieldError(
			"config.broker",
			CodeAlertMQTTSchemeUnsupported,
			fmt.Sprintf("unsupported mqtt broker scheme %q", u.Scheme),
			ErrInvalidMQTTScheme,
		)
	}
	if err := validateWebhookTargetHost(u.Hostname(), allowLoopback); err != nil {
		return newFieldError("config.broker", CodeAlertURLBlocked, err.Error(), err)
	}
	return nil
}

func validateMQTTClientID(clientID string) error {
	if len(clientID) > MaxMQTTClientIDLength {
		return newFieldError(
			"config.clientId",
			"MAX_LENGTH",
			fmt.Sprintf("mqtt client id must not exceed %d bytes", MaxMQTTClientIDLength),
			ErrInvalidConfig,
		)
	}
	return nil
}

func validateMQTTTarget(
	configJSON string,
	clientID *string,
	heartbeatEnabled bool,
	allowLoopback bool,
) error {
	if clientID != nil {
		if err := validateMQTTClientID(strings.TrimSpace(*clientID)); err != nil {
			return err
		}
	}
	if strings.TrimSpace(configJSON) == "" {
		return &ValidationError{
			Details: []FieldValidationError{
				{Field: "config.broker", Code: "REQUIRED", Message: "broker url is required for mqtt"},
				{Field: "config.topic", Code: "REQUIRED", Message: "topic is required for mqtt"},
			},
			Cause: ErrInvalidConfig,
		}
	}
	var cfg mqttConfig
	if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
		return newFieldError("config", "INVALID_FORMAT", err.Error(), ErrInvalidConfig)
	}
	if err := validateMQTTBrokerField(cfg.Broker, allowLoopback); err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Topic) == "" {
		return newFieldError("config.topic", "REQUIRED", "topic is required for mqtt", ErrInvalidConfig)
	}
	if strings.ContainsAny(cfg.Topic, "+#") {
		return newFieldError(
			"config.topic",
			CodeAlertMQTTWildcardForbidden,
			"mqtt publish topic must not contain wildcards",
			ErrInvalidConfig,
		)
	}
	if !isValidMQTTQoS(cfg.QoS) {
		return newFieldError("config.qos", "MAX_VALUE", "mqtt qos must be 0, 1 or 2", ErrInvalidConfig)
	}
	if cfg.KeepAliveSeconds != 0 {
		if err := validateKeepAliveField(cfg.KeepAliveSeconds); err != nil {
			return err
		}
	}
	if heartbeatEnabled {
		if cfg.HeartbeatIntervalSeconds != 0 {
			if err := validateHeartbeatIntervalField(cfg.HeartbeatIntervalSeconds); err != nil {
				return err
			}
		}
		if strings.TrimSpace(cfg.HeartbeatTopic) != "" && strings.ContainsAny(cfg.HeartbeatTopic, "+#") {
			return newFieldError(
				"config.heartbeatTopic",
				CodeAlertMQTTWildcardForbidden,
				"mqtt heartbeat_topic must not contain wildcards",
				ErrInvalidConfig,
			)
		}
	}
	if cfg.InlineMaxKB != 0 {
		if err := validateInlineMaxKBField(cfg.InlineMaxKB); err != nil {
			return err
		}
	}
	return nil
}

func sameMQTTBroker(rawA, rawB string) bool {
	uA, errA := url.Parse(strings.TrimSpace(rawA))
	uB, errB := url.Parse(strings.TrimSpace(rawB))
	if errA != nil || errB != nil || uA == nil || uB == nil {
		return false
	}
	schemeA := strings.ToLower(uA.Scheme)
	schemeB := strings.ToLower(uB.Scheme)
	if schemeA == "" || schemeA != schemeB {
		return false
	}
	hostA := strings.ToLower(uA.Hostname())
	hostB := strings.ToLower(uB.Hostname())
	if hostA == "" || hostA != hostB {
		return false
	}
	if effectiveMQTTPort(schemeA, uA.Port()) != effectiveMQTTPort(schemeB, uB.Port()) {
		return false
	}
	return uA.Path == uB.Path
}

func effectiveMQTTPort(scheme, explicit string) string {
	if explicit != "" {
		return explicit
	}
	switch scheme {
	case "ssl", "tls", "tcps", "mqtts":
		return "8883"
	case "ws":
		return "80"
	case "wss":
		return "443"
	default:
		return "1883"
	}
}
