package server

import (
	"cmp"
	"errors"
	"fmt"
	"math/bits"
	"net/http"
	"sync"
	"time"

	"github.com/ductai202/tollgate-ai/gateway/internal/api"
	"github.com/ductai202/tollgate-ai/gateway/internal/policy"
)

// More reasons why a deployment was left out, found after the decision.
const (
	notExpressible = "request" // its API has no form for this request
	noRetryBudget  = "retry_budget"
)

// choose decides which deployments may get the request, and prepares the first attempt.
func (ex *exchange) choose(key *policy.Key, request *api.ChatRequest, inputTokens int64) (*attempt, *api.Error) {
	_, span := ex.server.tracer.Start(ex.r.Context(), "routing")
	defer span.End()
	params := map[string]string{} // the field behind each capability
	need := policy.Features{Output: request.MaxOutput(0), InputTokens: inputTokens}
	for _, requirement := range request.Requirements() {
		need.Needs = append(need.Needs, requirement.Capability)
		params[requirement.Capability] = requirement.Param
	}
	ex.plan = &plan{key: key, request: request, view: ex.server.view(ex.snapshot, key, request)}
	decision, err := ex.snapshot.Decide(key, request.Model, ex.plan.view, need)
	ex.decision = decision
	refusal, _ := errors.AsType[*policy.Refusal](err)
	if refusal != nil && refusal.Rule != policy.RuleGateway && refusal.Rule != policy.RuleCircuit {
		return nil, errNoRoute(refusal, request, params)
	}
	if first := ex.plan.next(ex); first != nil {
		return first, nil
	}
	return nil, ex.nobody()
}

// nobody explains why no deployment can take the request now. If one that is resting
// or switched off could serve it, then the request is not to blame.
func (ex *exchange) nobody() *api.Error {
	var wait time.Duration
	off := ""
	for i := range ex.decision.Candidates {
		candidate := &ex.decision.Candidates[i]
		health, rule := ex.plan.view[candidate.Deployment.ID], policy.Rule(candidate.Refused)
		if rule != policy.RuleGateway && rule != policy.RuleCircuit || ex.plan.encode(ex, candidate) == nil {
			continue
		}
		if rule == policy.RuleGateway {
			off = cmp.Or(off, health.Off)
		} else if wait == 0 || health.Wait < wait {
			wait = health.Wait
		}
	}
	switch {
	case wait > 0:
		return errResting(wait)
	case off != "":
		ex.note(off)
		return errSwitchedOff()
	}
	return ex.plan.refused
}

func errNoRoute(refusal *policy.Refusal, request *api.ChatRequest, params map[string]string) *api.Error {
	switch refusal.Rule {
	case policy.RuleModel:
		return errModel()
	case policy.RuleRegion:
		return errRegion()
	case policy.RuleCapability:
		return api.Incapable(params[refusal.Capability])
	case policy.RuleContext:
		param := "max_completion_tokens"
		if request.MaxTokens != nil {
			param = "max_tokens"
		}
		return api.Invalid(param, fmt.Sprintf("The value must be at most %d for this model.", refusal.Most))
	default:
		return errSwitchedOff()
	}
}

// view collects what this gateway knows about the deployments behind a model name.
func (s *Server) view(snapshot *policy.Snapshot, key *policy.Key, request *api.ChatRequest) policy.View {
	view := policy.View{}
	for _, d := range snapshot.Behind(key, request.Model) {
		view[d.ID] = policy.Health{Off: d.Unusable(s.credentials), Wait: s.circuits.wait(d.ID), Band: s.speeds.band(d.ID, request.Stream)}
	}
	return view
}

// step is one line of the route in the log and the trace.
type step struct {
	Deployment string `json:"deployment"`
	Refused    string `json:"refused,omitzero"`
	Cost       int64  `json:"estimated_cost_micro_usd,omitzero"`
	Band       int    `json:"latency_band,omitzero"`
}

func steps(decision policy.Decision) []step {
	decision.UsableFirst() // some were left out after the decision
	list := make([]step, len(decision.Candidates))
	for i, c := range decision.Candidates {
		list[i] = step{Deployment: c.Deployment.ID, Refused: c.Refused}
		if c.Refused == "" {
			list[i].Cost, list[i].Band = c.Cost, c.Band
		}
	}
	return list
}

// tried is one attempt in the log and the trace.
type tried struct {
	Deployment string `json:"deployment"`
	Outcome    string `json:"outcome"`
	Status     int    `json:"provider_status,omitzero"`
}

func tries(attempts []*attempt) []tried {
	list := make([]tried, len(attempts))
	for i, at := range attempts {
		list[i] = tried{at.deployment.ID, at.outcome, at.providerStatus}
	}
	return list
}

// speedLife is how long a measurement counts. After that the deployment is
// measured again, because it may have recovered.
const speedLife = 5 * time.Minute

// speeds remembers how fast each deployment answered this gateway: the time to
// the first output of a stream, or to the whole answer of another request.
type speeds struct {
	mu       sync.Mutex
	averages map[speedOf]average
}

type speedOf struct {
	deployment string
	stream     bool
}

type average struct {
	value time.Duration // 0 if it was tried, but never answered
	at    time.Time     // of the last answer, or of the first try without one
}

// noAnswer is the band of a deployment that was tried, but gave nothing to measure.
// It is behind every real band.
const noAnswer = 99

func newSpeeds() *speeds { return &speeds{averages: map[speedOf]average{}} }

// weight is how much of the average a new number replaces: one fifth.
const weight = 5

func (s *speeds) observe(deployment string, stream bool, took time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forget()
	of := speedOf{deployment, stream}
	value := max(took, 1)
	if old := s.averages[of]; old.value != 0 {
		value = old.value + (took-old.value)/weight
	}
	s.averages[of] = average{value, time.Now()}
}

// missed records a call that ended without output. An unmeasured deployment comes
// first, so one that never answers would otherwise keep that place, and all requests.
func (s *speeds) missed(deployment string, stream bool, took time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forget()
	of := speedOf{deployment, stream}
	old, known := s.averages[of]
	switch {
	case !known:
		s.averages[of] = average{at: time.Now()}
	case old.value != 0 && took > old.value: // it is at least this slow. Only an answer renews the time.
		old.value += (took - old.value) / weight
		s.averages[of] = old
	}
}

// forget drops old numbers. There are few, because only the last minutes stay.
func (s *speeds) forget() {
	for of, a := range s.averages {
		if time.Since(a.at) > speedLife {
			delete(s.averages, of)
		}
	}
}

// band returns 0 if there is no recent number.
func (s *speeds) band(deployment string, stream bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, known := s.averages[speedOf{deployment, stream}]
	if !known || time.Since(a.at) > speedLife {
		return 0
	}
	if a.value == 0 {
		return noAnswer
	}
	return band(a.value)
}

// band is 1 below 250 ms, 2 below 500 ms, 3 below 1 s, and so on. Coarse steps keep
// traffic from jumping between deployments that are almost equal.
func band(d time.Duration) int {
	return 1 + bits.Len64(uint64(max(d, 0)/(250*time.Millisecond)))
}

// learnFailure remembers a call that gave no output. A bad request, a client that
// leaves at once, and a shutdown say nothing about the deployment.
func (ex *exchange) learnFailure(at *attempt, took time.Duration) {
	const hurried = 250 * time.Millisecond
	switch at.outcome {
	case outcomeProviderError:
		switch status := at.providerStatus; status {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusRequestTimeout, http.StatusTooManyRequests:
		default:
			if status >= http.StatusBadRequest && status < http.StatusInternalServerError {
				return
			}
		}
	case outcomeCancelled:
		if took < hurried {
			return
		}
	case outcomePartial, outcomeDeadline:
	default:
		return
	}
	ex.server.speeds.missed(at.deployment.ID, ex.stream, took)
}
