package httputil

import (
	"context"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
	"github.com/nikonikowuw/Zhulong/internal/platform/logctx"
	"go.uber.org/zap"
)

// AppError is an internal error description. Err is only written to server logs.
type AppError struct {
	Status  int
	Code    string
	Message string // WriteError returns the localized catalog entry for Code instead.
	Details []FieldDetail
	Err     error
}

// Error returns the internal cause when present, otherwise the stable error code.
func (e *AppError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Code
}

// Unwrap exposes the internal cause to server-side error handling.
func (e *AppError) Unwrap() error {
	return e.Err
}

// NewError creates a non-validation HTTP error.
func NewError(
	status int,
	code string,
	message string,
	err error,
) *AppError {
	return &AppError{
		Status:  status,
		Code:    code,
		Message: message,
		Err:     err,
	}
}

// NewValidationError creates an HTTP 422 error with localized field details.
func NewValidationError(message string, details []FieldDetail) *AppError {
	copiedDetails := make([]FieldDetail, len(details))
	copy(copiedDetails, details)
	return &AppError{
		Status:  http.StatusUnprocessableEntity,
		Code:    "VALIDATION_FAILED",
		Message: message,
		Details: copiedDetails,
	}
}

// WritePayloadTooLarge writes the standard response for requests exceeding the API body limit.
func WritePayloadTooLarge(c *gin.Context) {
	WriteError(
		c,
		NewError(
			http.StatusRequestEntityTooLarge,
			"PAYLOAD_TOO_LARGE",
			"Request body too large",
			nil,
		),
	)
}

// KindToHTTPStatus maps an apperr.Kind to its standard HTTP status code.
func KindToHTTPStatus(k apperr.Kind) int {
	switch k {
	case apperr.KindBadRequest:
		return http.StatusBadRequest
	case apperr.KindInvalid:
		return http.StatusUnprocessableEntity
	case apperr.KindPayloadTooLarge:
		return http.StatusRequestEntityTooLarge
	case apperr.KindUnauthenticated:
		return http.StatusUnauthorized
	case apperr.KindPermissionDenied:
		return http.StatusForbidden
	case apperr.KindNotFound:
		return http.StatusNotFound
	case apperr.KindConflict:
		return http.StatusConflict
	case apperr.KindPrecondition:
		return http.StatusPreconditionFailed
	case apperr.KindRateLimited:
		return http.StatusTooManyRequests
	case apperr.KindUnavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

// WriteError writes a sanitized API error and logs unexpected server failures.
func WriteError(c *gin.Context, err error) {
	WriteErrorWithLogger(c, err, zap.L())
}

// WriteErrorWithLogger writes the standard sanitized response and emits its
// single server-side Error event through logger.
func WriteErrorWithLogger(
	c *gin.Context,
	err error,
	logger *zap.Logger,
	extraFields ...zap.Field,
) {
	var appError *AppError
	var appErr *apperr.Error
	var fallbackMsg string

	switch {
	case errors.As(err, &appErr) && appErr != nil:
		status := KindToHTTPStatus(appErr.Kind)
		fallbackMsg = appErr.Message
		appError = &AppError{
			Status:  status,
			Code:    appErr.Code,
			Message: appErr.Message,
			Err:     appErr.Err,
		}
	case errors.As(err, &appError) && appError != nil:
		// appError populated by errors.As
	default:
		appError = NewError(
			http.StatusInternalServerError,
			"INTERNAL_ERROR",
			"Internal server error",
			err,
		)
	}

	status := appError.Status
	if status < http.StatusBadRequest || status > 599 {
		status = http.StatusInternalServerError
		appError = NewError(
			status,
			"INTERNAL_ERROR",
			"Internal server error",
			appError.Err,
		)
	}

	locale := requestLocale(c.GetHeader("Accept-Language"))
	setLanguageHeaders(c, locale)
	msg, found := lookupMessage(appError.Code, locale)
	if !found {
		msg = fallbackMsg
		if msg == "" {
			msg = localizedMessage("REQUEST_FAILED", locale)
		}
	}
	response := Response{
		Code:    appError.Code,
		Message: msg,
		Data:    nil,
	}
	if status == http.StatusUnprocessableEntity && appError.Code == "VALIDATION_FAILED" {
		response.Details = make([]FieldDetail, len(appError.Details))
		for i, detail := range appError.Details {
			detail.Message = localizedValidationMessage(detail.Code, locale)
			response.Details[i] = detail
		}
	}
	if status >= http.StatusInternalServerError {
		var ctx context.Context
		if c.Request != nil {
			ctx = c.Request.Context()
		}
		fields := make([]zap.Field, 0, 3+len(extraFields))
		fields = append(
			fields,
			zap.String("code", appError.Code),
			zap.Int("status", status),
		)
		if appError.Err != nil {
			fields = append(fields, zap.Error(appError.Err))
		}
		fields = append(fields, extraFields...)
		logctx.Logger(ctx, logger).Error("HTTP request failed", fields...)
	}

	// Expose only the sanitized code and outward message to other HTTP layers.
	// Downstream consumers such as the audit adapter must never see the raw
	// internal cause, which stays confined to the server-side log above.
	setSafeError(c, appError.Code, msg)

	c.AbortWithStatusJSON(status, response)
}
