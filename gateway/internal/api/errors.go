// Package api defines the public wire format: requests, responses, and errors.
package api

import (
	"encoding/json/v2"
	"net/http"
	"time"
)

// Error is a structured API error. Its message is safe to return to clients.
type Error struct {
	Status     int
	Type       string
	Code       string
	Message    string
	Param      string
	RetryAfter time.Duration
	NoRetry    bool // tells SDKs not to retry automatically
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Body returns the JSON form, shared by responses and mid-stream errors.
func (e *Error) Body(requestID string) []byte {
	var param *string
	if e.Param != "" {
		param = &e.Param
	}
	body, err := json.Marshal(map[string]any{"error": struct {
		Message   string  `json:"message"`
		Type      string  `json:"type"`
		Code      string  `json:"code"`
		Param     *string `json:"param"`
		RequestID string  `json:"request_id"`
	}{e.Message, e.Type, e.Code, param, requestID}})
	if err != nil {
		panic(err) // only strings are marshaled, and invalid UTF-8 cannot reach them
	}
	return body
}

// Invalid reports a request that is malformed.
func Invalid(param, message string) *Error {
	return &Error{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "invalid_request", Param: param, Message: message}
}

// Incapable reports a valid parameter that the chosen deployment cannot honor.
func Incapable(param string) *Error {
	return &Error{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "no_capable_deployment", Param: param, Message: "The requested model does not support this parameter or value."}
}

func unsupported(param, message string) *Error {
	return &Error{Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "unsupported_parameter", Param: param, Message: message}
}
