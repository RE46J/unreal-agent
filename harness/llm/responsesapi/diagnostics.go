package responsesapi

import (
	"cmp"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/unreallabsai/unreal-agent/harness/primitives"
)

// FailureDiagnostic contains closed categories and an HTTP status. For a 4xx
// status it also keeps the provider's error type and message, so a failed
// child shows why it failed (for example an account's region setting) instead
// of reason=unknown. The message is shortened, keeps no control characters and
// masks anything shaped like a credential (safeErrorMessage); the adapter masks
// its own request header values before that. Bodies of other statuses, URLs,
// headers, request IDs, arguments and the wrapped transport error are never
// retained, so it is safe to retain at the public provider boundary.
// Retryable describes the existing model-request retry policy, never permission
// to replay an Operation. It does not initiate a retry.
type FailureDiagnostic struct {
	Stage     string `json:"stage"`
	Status    int    `json:"status,omitempty"`
	Reason    string `json:"reason"`
	Retryable bool   `json:"retryable"`
	Type      string `json:"type,omitempty"`
	Message   string `json:"message,omitempty"`
}

func (d FailureDiagnostic) Safe() FailureDiagnostic {
	switch d.Stage {
	case "request_build", "http_status", "stream_error", "stream_decode", "stream_incomplete", "response_decode", "transport":
	default:
		d.Stage = "unknown"
	}
	if d.Status < 100 || d.Status > 599 {
		d.Status = 0
	}
	d.Reason = safeFailureReason(d.Reason)
	if d.Stage != "http_status" || d.Status < http.StatusBadRequest || d.Status >= http.StatusInternalServerError {
		d.Type, d.Message = "", ""
	}
	d.Type = safeErrorType(d.Type)
	d.Message = safeErrorMessage(d.Message)
	return d
}

func safeFailureReason(value string) string {
	// Exact codes already present in the generated Responses API schema or the
	// existing retry policy. Arbitrary upstream strings are never retained.
	switch value {
	case "bio_policy", "data_residency_mismatch", "empty_image_file", "failed_to_download_image",
		"image_content_policy_violation", "image_file_not_found", "image_file_too_large", "image_parse_error",
		"image_too_large", "image_too_small", "invalid_base64_image", "invalid_image", "invalid_image_format",
		"invalid_image_mode", "invalid_image_url", "invalid_prompt", "rate_limit_exceeded", "server_error",
		"unsupported_image_media_type", "vector_store_timeout", "context_length_exceeded", "context_window_exceeded", "insufficient_quota",
		"usage_not_included", "usage_limit_reached", "credit_balance_exhausted", "billing_hard_limit_reached",
		"cyber_policy", "misalignment_policy_violation", "invalid_api_key", "invalid_token",
		"server_is_overloaded", "slow_down", "authentication_error", "permission_error",
		"timeout", "connection_error", "tls_error", "invalid_response", "incomplete_stream":
		return value
	default:
		return "unknown"
	}
}

// maxErrorMessageRunes bounds a kept 4xx message. Provider explanations such as
// OpenCode Go's region notice fit well inside it.
const maxErrorMessageRunes = 300

const diagRedacted = "[redacted]"

var (
	diagErrorTypePattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)
	diagBearerPattern    = regexp.MustCompile(`(?i)\bbearer\s+\S+`)
	// Keys, tokens and account or workspace identifiers: long runs of letters,
	// digits, '-', '_', '+' or '=' that mix letters and digits.
	diagSecretPattern = regexp.MustCompile(`[A-Za-z0-9_+=-]{24,}`)
)

func safeErrorType(value string) string {
	if diagErrorTypePattern.MatchString(value) {
		return value
	}
	return ""
}

// safeErrorMessage keeps a provider's message readable but bounded: control
// characters become spaces, runs of spaces collapse, a bearer value and
// anything shaped like a key or identifier is masked, and the text is cut to
// maxErrorMessageRunes. Applying it again changes nothing.
func safeErrorMessage(value string) string {
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, value)
	value = strings.Join(strings.Fields(value), " ")
	value = diagBearerPattern.ReplaceAllString(value, "Bearer "+diagRedacted)
	value = diagSecretPattern.ReplaceAllStringFunc(value, func(run string) string {
		if strings.ContainsAny(run, "0123456789") && strings.IndexFunc(run, unicode.IsLetter) >= 0 {
			return diagRedacted
		}
		return run
	})
	if runes := []rune(value); len(runes) > maxErrorMessageRunes {
		value = string(runes[:maxErrorMessageRunes-1]) + "…"
	}
	return value
}

// maskValues replaces each credential value of at least four bytes in message,
// longest first, so a whole "Bearer <token>" goes before its token alone.
func maskValues(message string, values []string) string {
	values = slices.Clone(values)
	slices.SortStableFunc(values, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	for _, value := range values {
		if len(strings.TrimSpace(value)) >= 4 {
			message = strings.ReplaceAll(message, value, diagRedacted)
		}
	}
	return message
}

type diagnosticError struct {
	diagnostic FailureDiagnostic
	cause      error
}

// Internal clients keep their existing errors.As/errors.Is and error text.
// provider.normalize copies only Diagnose's safe value, dropping this cause.
func (e *diagnosticError) Error() string { return e.cause.Error() }
func (e *diagnosticError) Unwrap() error { return e.cause }

func diagnosed(err error, d FailureDiagnostic) error {
	if err == nil {
		return nil
	}
	var existing *diagnosticError
	if errors.As(err, &existing) {
		if existing.diagnostic.Status == 0 && d.Status >= 100 && d.Status <= 599 {
			copy := existing.diagnostic
			copy.Status = d.Status
			return &diagnosticError{diagnostic: copy.Safe(), cause: err}
		}
		return err
	}
	var api *APIError
	if errors.As(err, &api) {
		d.Reason = safeFailureReason(api.Code)
		if d.Reason == "unknown" {
			d.Reason = safeFailureReason(api.Type)
		}
		d.Type, d.Message = api.Type, api.Message
	}
	return &diagnosticError{diagnostic: d.Safe(), cause: err}
}

// Diagnose returns a fresh, sanitized diagnostic without retaining err.
func Diagnose(err error) (FailureDiagnostic, bool) {
	var wrapped *diagnosticError
	if errors.As(err, &wrapped) {
		return wrapped.diagnostic.Safe(), true
	}
	var api *APIError
	if errors.As(err, &api) {
		stage := "http_status"
		if api.StatusCode >= http.StatusOK && api.StatusCode < http.StatusMultipleChoices {
			stage = "stream_error"
		}
		d := FailureDiagnostic{Stage: stage, Status: api.StatusCode, Reason: safeFailureReason(api.Code), Retryable: retryableResponseError(api, primitives.DefaultRemoteRequest("", "", "").RetryPolicy.RetryableStatusCodes), Type: api.Type, Message: api.Message}
		if d.Reason == "unknown" {
			d.Reason = safeFailureReason(api.Type)
		}
		return d.Safe(), true
	}
	return FailureDiagnostic{}, false
}
