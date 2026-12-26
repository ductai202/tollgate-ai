package server

import (
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/ductai202/tollgate-ai/gateway/internal/admission"
	"github.com/ductai202/tollgate-ai/gateway/internal/api"
)

func errInvalidKey() *api.Error {
	return &api.Error{Status: http.StatusUnauthorized, Type: "authentication_error", Code: "invalid_api_key", Message: "The API key is missing or not valid."}
}

func errPolicyExpired() *api.Error {
	return &api.Error{Status: http.StatusServiceUnavailable, Type: "api_error", Code: "policy_expired", Message: "The gateway has no current policy, so it cannot accept requests."}
}

// errSwitchedOff is about one model only. Its cause is in the log, because it
// tells how the gateway is set up.
func errSwitchedOff() *api.Error {
	return &api.Error{Status: http.StatusServiceUnavailable, Type: "provider_error", Code: "no_healthy_deployment", NoRetry: true, Message: "This model is not set up on this gateway."}
}

// errResting means that every deployment that could answer has failed too often.
func errResting(wait time.Duration) *api.Error {
	seconds := time.Duration(math.Ceil(wait.Seconds())) * time.Second
	return &api.Error{Status: http.StatusServiceUnavailable, Type: "provider_error", Code: "no_healthy_deployment", RetryAfter: seconds, Message: "The providers of this model are failing. Try again later."}
}

func errAdmissionUnavailable() *api.Error {
	return &api.Error{Status: http.StatusServiceUnavailable, Type: "api_error", Code: "admission_unavailable", RetryAfter: time.Second, Message: "The gateway cannot check limits now, so it cannot accept requests."}
}

// errLimit maps a refused admission. A revoked key looks like any other invalid one.
func errLimit(decision admission.Decision) *api.Error {
	limited := func(code, message string) *api.Error {
		wait := (decision.RetryAfter + time.Second - 1).Truncate(time.Second) // whole seconds, never too short
		return &api.Error{Status: http.StatusTooManyRequests, Type: "rate_limit_error", Code: code, Message: message, RetryAfter: wait, NoRetry: wait == 0}
	}
	switch decision.Refused {
	case admission.Revoked:
		return errInvalidKey()
	case admission.Concurrency:
		return limited("concurrency_limited", "Too many requests are running at once.")
	case admission.Rate:
		return limited("rate_limited", "Too many requests per minute.")
	case admission.Tokens:
		return limited("token_rate_limited", "Too many tokens per minute. The input and the output limit both count.")
	case admission.Budget:
		return &api.Error{Status: http.StatusTooManyRequests, Type: "insufficient_quota", Code: "budget_exceeded", NoRetry: true, Message: "The monthly budget does not cover this request, or none is set."}
	default:
		return errAdmissionUnavailable()
	}
}

func errNotFound() *api.Error {
	return &api.Error{Status: http.StatusNotFound, Type: "invalid_request_error", Code: "not_found", Message: "This method and path are not supported."}
}

func errTooLarge(limit int64) *api.Error {
	return &api.Error{Status: http.StatusRequestEntityTooLarge, Type: "invalid_request_error", Code: "request_too_large", Message: "The request body is larger than " + strconv.FormatInt(limit, 10) + " bytes."}
}

func errSlowBody() *api.Error {
	return &api.Error{Status: http.StatusRequestTimeout, Type: "invalid_request_error", Code: "request_timeout", Message: "The request body did not arrive in time."}
}

func errModel() *api.Error {
	return &api.Error{Status: http.StatusForbidden, Type: "permission_error", Code: "model_not_allowed", Param: "model", Message: "This key cannot use the requested model, or it does not exist."}
}

func errRegion() *api.Error {
	return &api.Error{Status: http.StatusForbidden, Type: "permission_error", Code: "region_not_allowed", Param: "model", Message: "Data residency rules do not allow this model."}
}

func errProvider(message string, noRetry bool) *api.Error {
	return &api.Error{Status: http.StatusBadGateway, Type: "provider_error", Code: "provider_error", Message: message, NoRetry: noRetry}
}

func errUnknownOutcome() *api.Error {
	return &api.Error{Status: http.StatusBadGateway, Type: "provider_error", Code: "provider_outcome_unknown", Message: "The provider stopped responding. It may still have processed and billed the request."}
}

func errInterrupted() *api.Error {
	return &api.Error{Status: http.StatusBadGateway, Type: "provider_error", Code: "stream_interrupted", NoRetry: true, Message: "The response ended before it was finished."}
}

func errDeadlineExceeded() *api.Error {
	return &api.Error{Status: http.StatusGatewayTimeout, Type: "provider_error", Code: "deadline_exceeded", NoRetry: true, Message: "The request took too long. The provider may still have processed and billed it."}
}

// errFromResponse maps a provider's error response. The provider's own text is
// withheld, because it can reveal account details.
func errFromResponse(status int, header http.Header, outOfFunds bool) *api.Error {
	final, wait := header.Get("X-Should-Retry") == "false", parseRetryAfter(header.Get("Retry-After"))
	switch {
	case outOfFunds:
		return &api.Error{
			Status: http.StatusServiceUnavailable, Type: "provider_error", Code: "no_healthy_deployment", NoRetry: true,
			Message: "The provider is not accepting requests from this gateway.",
		}
	case status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable || status == 529:
		return &api.Error{
			Status: http.StatusServiceUnavailable, Type: "provider_error", Code: "no_healthy_deployment",
			Message: "The provider is overloaded or limiting requests.", RetryAfter: wait,
			NoRetry: final,
		}
	case status >= 500:
		failed := errProvider("The provider failed to process the request.", final)
		failed.RetryAfter = wait
		return failed
	default:
		return errProvider("The provider refused the request.", true)
	}
}

// parseRetryAfter reads both forms of the header, seconds and a date, as whole seconds.
func parseRetryAfter(value string) time.Duration {
	const longest = 3600
	seconds, err := strconv.Atoi(value)
	if date, notDate := http.ParseTime(value); notDate == nil {
		seconds, err = int(math.Ceil(time.Until(date).Seconds())), nil
	}
	if err != nil || seconds < 0 {
		return 0
	}
	return time.Duration(min(seconds, longest)) * time.Second
}
