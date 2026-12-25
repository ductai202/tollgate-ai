// Package provider translates between the gateway's format and each provider's.
// It does no I/O, so the rules about retries, limits, and cancellation stay in
// one place, the server.
package provider

import (
	"errors"
	"net/http"

	"github.com/ductai202/tollgate-ai/gateway/internal/api"
	"github.com/ductai202/tollgate-ai/gateway/internal/sse"
)

// ReasoningNotPreserved warns that the model lost its reasoning from earlier
// steps, because the client's format cannot carry it. See ADR-0005.
const ReasoningNotPreserved = "reasoning_not_preserved"

// Call is a request in the provider's own format.
type Call struct {
	Path    string
	Header  http.Header // never holds the credential
	Body    []byte
	Warning string // a known degradation, or empty
}

// Adapter speaks one provider's API.
type Adapter interface {
	// Encode translates a request. It returns an error for anything the provider
	// cannot honor.
	Encode(request *api.ChatRequest, model string, defaultMaxOutput int64) (*Call, *api.Error)
	// Authorize adds the credential.
	Authorize(header http.Header, credential string)
	// Decode translates a complete response. It fails if the answer is unfinished.
	Decode(raw []byte) (*api.Completion, error)
	// NewStream returns the translator for one streaming response.
	NewStream() Stream
	// OutOfFunds reports whether an error response means that the account has
	// reached a spending limit, so waiting does not help.
	OutOfFunds(status int, body []byte) bool
}

// Stream translates the events of one response, in order.
type Stream interface {
	// Translate returns the chunks for one event. done is true only when the
	// provider has finished the whole answer. Any error means it never will.
	Translate(event sse.Event) (chunks []api.Chunk, done bool, err error)
}

var (
	errUnfinished = errors.New("provider: the answer is unfinished")
	errReported   = errors.New("provider: the provider reported an error")
	errUnexpected = errors.New("provider: the answer has content the gateway cannot represent")
)

// For returns the adapter for a provider name that policy has accepted.
func For(name string) Adapter {
	if name == "anthropic" {
		return anthropic{}
	}
	return openAI{} // the fake provider speaks this format too
}
