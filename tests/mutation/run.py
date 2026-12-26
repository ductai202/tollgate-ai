"""Break the gateway on purpose and check that a test notices.

Each mutation replaces one piece of source through `go test -overlay`, so the
working tree is never modified. Needs Docker, because each worker gets its own Redis:
a broken sweeper would spoil the tests of its neighbours. Usage: python tests/mutation/run.py [name ...]
or --shard 1/4 for one of four equal parts.
"""

import json
import os
import pathlib
import queue
import re
import subprocess
import sys
import tempfile
from concurrent.futures import ThreadPoolExecutor

GATEWAY = pathlib.Path(__file__).resolve().parents[2] / "gateway"

CHAT, UPSTREAM = "internal/server/chat.go", "internal/server/upstream.go"
EXCHANGE, SERVER = "internal/server/exchange.go", "internal/server/server.go"
OPENAI, ANTHROPIC, MAIN = "internal/provider/openai.go", "internal/provider/anthropic.go", "cmd/gateway/main.go"
STORE, POLLER = "internal/policy/store.go", "internal/distribution/poller.go"
ADMIT, CLOSE, ADMISSION = "internal/admission/admit.lua", "internal/admission/close.lua", "internal/admission/admission.go"
RESERVE, RESPONSE = "internal/server/reserve.go", "internal/api/response.go"
ROUTE, ROUTING = "internal/policy/route.go", "internal/server/routing.go"
CIRCUIT = "internal/server/circuit.go"
ERRORS = "internal/server/errors.go"
ATTEMPTS = "internal/server/attempts.go"
METRICS, TELEMETRY = "internal/server/metrics.go", "cmd/gateway/telemetry.go"
POLICY, REQUEST, SSE = "internal/policy/policy.go", "internal/api/request.go", "internal/sse/reader.go"

# name: (what it breaks, file, original, replacement)
MUTATIONS = {
    "done-after-error": ("INV-06", EXCHANGE, r'string(body) + "\n\n"', r'string(body) + "\n\ndata: [DONE]\n\n"'),
    "silent-interruption": ("INV-06", ATTEMPTS, "outcome: outcomePartial, err: errInterrupted()}", "outcome: outcomePartial}"),
    "ignore-missing-finish": ("INV-06", OPENAI, "if !s.finished {", "if false {"),
    "truncated-event-is-eof": ("FS-01", SSE, "err = io.ErrUnexpectedEOF", "err = io.EOF"),
    "accept-expired-key": ("INV-03", POLICY, "!now.Before(*key.ExpiresAt)", "false"),
    "accept-any-secret": ("INV-03", POLICY, "subtle.ConstantTimeCompare(actual[:], expected) != 1 || key == nil", "subtle.ConstantTimeCompare(actual[:], expected) > 1 || key == nil"),
    "ignore-region": ("INV-02", ROUTE, "return slices.Contains(tenant.AllowedRegions, d.Region)", "return true"),
    "ignore-retention": ("INV-02", ROUTE, "return slices.Contains(tenant.AllowedRetention, d.Retention)", "return true"),
    "call-unusable": ("availability", ROUTE, 'return view[d.ID].Off == ""', "return true"),
    "excluded-come-first": ("INV-02", ROUTE, '(a.Refused == "") != (b.Refused == "")', "false"),
    "order-of-the-document": ("determinism", ROUTE, "cmp.Compare(a.priority, b.priority), cmp.Compare(a.Deployment.ID, b.Deployment.ID))\n}", "cmp.Compare(a.priority, b.priority))\n}"),
    "cost-without-default-output": ("routing", ROUTE, "cmp.Or(need.Output, alias.DefaultMaxOutputTokens)", "need.Output"),
    "one-target-twice": ("routing", POLICY, "case seen[target.ID]:", "case false:"),
    "too-many-targets": ("routing", POLICY, "|| len(a.Deployments) > mostTargets", ""),
    "old-speed-counts": ("routing", ROUTING, "|| time.Since(a.at) > speedLife", ""),
    "keep-old-speeds": ("bounded memory", ROUTING, "\t\tif time.Since(a.at) > speedLife {\n\t\t\tdelete", "\t\tif false && time.Since(a.at) > speedLife {\n\t\t\tdelete"),
    "role-counts-as-output": ("INV-07", CHAT, "if chunk.HasOutput() {", "if len(chunk.Choices) > 0 {"),
    "hide-the-route": ("explainable", EXCHANGE, ', slog.Any("route", steps(ex.decision))', ""),
    "stop-at-first-adapter": ("INV-11", ATTEMPTS, "if at == nil {\n\t\t\tcontinue", "if at == nil {\n\t\t\treturn nil"),
    "failure-says-nothing": ("availability", ROUTING, "ex.server.speeds.missed(at.deployment.ID, ex.stream, took)", "_ = took"),
    "failure-keeps-average": ("routing", ROUTING, "old.value += (took - old.value) / weight\n", "old.value += (took - old.value) / weight\n\t\told.at = time.Now()\n"),
    "failure-is-an-answer": ("routing", ROUTING, "s.averages[of] = average{at: time.Now()}", "s.averages[of] = average{max(took, 1), time.Now()}"),
    "blame-provider-for-request": ("availability", ROUTING, "if status >= http.StatusBadRequest && status < http.StatusInternalServerError {", "if false {"),
    "blame-provider-for-client": ("availability", ROUTING, "if took < hurried {", "if false {"),
    "blame-request-for-outage": ("availability", ROUTING, "case off != \"\":\n\t\tex.note(off)\n\t\treturn errSwitchedOff()\n", ""),
    "cost-without-input": ("routing", ROUTING, "InputTokens: inputTokens}", "}"),
    "hide-the-band": ("explainable", ROUTING, "list[i].Cost, list[i].Band = c.Cost, c.Band", "list[i].Cost = c.Cost"),
    "probe-for-names": ("INV-03", ROUTE, "if alias == nil || !slices.Contains(key.Aliases, model) {\n\t\treturn nil", "if alias == nil {\n\t\treturn nil"),
    "retry-forever": ("bounded", ATTEMPTS, "|| last.number >= ex.server.config.MaxAttempts", "|| last.number >= 9"),
    "retry-uncertain-always": ("INV-08", ATTEMPTS, "failed.uncertain && !ex.decision.Alias.RetryUncertain ||", ""),
    "forget-uncertain": ("INV-08", ATTEMPTS, "ended.err.NoRetry || uncertain", "ended.err.NoRetry"),
    "retry-same-credential": ("availability", ATTEMPTS, "if failed.again != anywhere ||", "if"),
    "retry-after-output": ("INV-07", ATTEMPTS, "err: errInterrupted()}", "err: errInterrupted(), again: anywhere}"),
    "release-role": ("INV-07", CHAT, "|| len(heldBack) > mostHeldBack; !output {", "|| true; !output {"),
    "hold-everything": ("bounded memory", CHAT, "output || len(heldBack) > mostHeldBack", "output"),
    "keep-old-lease": ("FS-13", ATTEMPTS, "\tex.settle()\n", ""),
    "retry-unreserved": ("INV-12", ATTEMPTS, "refused := ex.admit(next); refused != nil", "refused := (*api.Error)(nil); refused != nil"),
    "one-number": ("INV-12", ATTEMPTS, "next.number = last.number + 1", "next.number = last.number"),
    "count-each-attempt": ("limits", ADMISSION, "request.Attempt.Number == 1,", "true,"),
    "never-count": ("INV-04", ADMISSION, "request.Attempt.Number == 1,", "false,"),
    "no-backoff": ("availability", ATTEMPTS, "wait = backoff(ex.plan.repeats, failed.err.RetryAfter)", "_ = backoff"),
    "ignore-retry-after": ("availability", ATTEMPTS, "return max(rand.N(most), atLeast)", "return rand.N(most)"),
    "wait-too-long": ("availability", ATTEMPTS, "wait > longestWait || ", ""),
    "wait-past-deadline": ("availability", ATTEMPTS, "|| ok && time.Until(end) < wait", "|| ok && end.IsZero()"),
    "silent-wait": ("availability", ATTEMPTS, "case <-ex.quiet():", "case <-(chan time.Time)(nil):"),
    "wait-for-nobody": ("INV-08", ATTEMPTS, "case <-ctx.Done():\n\t\t\tif", "case <-(chan struct{})(nil):\n\t\t\tif"),
    "hide-attempts": ("explainable", EXCHANGE, ', slog.Any("attempts", tries(ex.attempts))', ""),
    "retry-despite-provider": ("availability", ATTEMPTS, "if apiErr.NoRetry {", "if false {"),
    "first-price": ("INV-12", RESERVE, "ex.plan.key, at.deployment.Price", "ex.plan.key, ex.decision.Candidates[0].Deployment.Price"),
    "repeat-without-credential": ("availability", ATTEMPTS, "call: last.call, credential: last.credential}", "call: last.call}"),
    "stop-when-unreachable": ("availability", ATTEMPTS, 'could not be reached.", false), again: anywhere}', 'could not be reached.", false)}'),
    "ignore-retry-date": ("availability", ERRORS, "notDate == nil {", "notDate == nil && false {"),
    "drop-5xx-wait": ("availability", ERRORS, "failed.RetryAfter = wait", "_ = wait"),
    "trust-unread-body": ("availability", CHAT, "if err != nil { // it can be a spending limit", "if err != nil && false {"),
    "blame-provider-for-leaving": ("explainable", ATTEMPTS, "refused != nil {\n\t\tif ex.r.Context().Err() != nil {", "refused != nil {\n\t\tif false {"),
    "keep-warning": ("INV-11", ATTEMPTS, 'ex.w.Header().Del("X-Tollgate-Warning")', ""),
    "same-backoff": ("availability", ATTEMPTS, "ex.plan.repeats++", "ex.plan.repeats = 1"),
    "admit-after-end": ("INV-08", ATTEMPTS, "if ctx.Err() == nil {\n\t\t\t\treturn nil", "if true {\n\t\t\t\treturn nil"),
    "route-to-open-circuit": ("availability", ROUTE, "return view[d.ID].Wait == 0", "return true"),
    "open-too-early": ("availability", CIRCUIT, "calls < fewestCalls || ", ""),
    "never-open": ("FS-05", CIRCUIT, "2*lately.failures < calls", "true"),
    "remember-forever": ("availability", CIRCUIT, "lately := c.sum(k, circuitSlots)", "lately := c.sum(k, budgetSlots)"),
    "tolerate-empty-account": ("FS-06", CIRCUIT, "if !hopeless && k.until", "if k.until"),
    "same-cooldown": ("availability", CIRCUIT, "k.opened++", ""),
    "endless-cooldown": ("availability", CIRCUIT, "min(firstCooldown<<min(k.opened, 10), longestCooldown)", "firstCooldown<<min(k.opened, 10)"),
    "cooldown-in-step": ("availability", CIRCUIT, "(rand.Float64() - 0.5) * 0.4", "rand.Float64() * 0"),
    "flood-of-probes": ("availability", CIRCUIT, "case k.probe != nil &&", "case false &&"),
    "one-good-probe": ("availability", CIRCUIT, "k.passed == goodProbes", "k.passed == 1"),
    "patient-with-probes": ("availability", CIRCUIT, "&& time.Since(k.probeSince) < probePatience", "&& !k.probeSince.IsZero()"),
    "steal-probe-place": ("availability", CIRCUIT, "if p.circuit.probe == p {", "if true {"),
    "old-failure-counts": ("availability", CIRCUIT, "if p.failed || p.generation != k.generation {", "if p.failed {"),
    "old-success-counts": ("availability", CIRCUIT, "if !p.worked && p.generation == k.generation {", "if !p.worked {"),
    "keep-old-failures": ("availability", CIRCUIT, "s.calls, s.answers, s.failures, s.late = 0, 0, 0, 0", "_ = s"),
    "remember-cooldown": ("availability", CIRCUIT, "k.until, k.opened = time.Time{}, 0", "k.until = time.Time{}"),
    "no-retry-budget": ("FS-05", CIRCUIT, "; retry && lately.retries", "; false && lately.retries"),
    "no-least-budget": ("availability", CIRCUIT, "max(fewestRetries, lately.requests/retryShare)", "lately.requests/retryShare"),
    "fixed-budget": ("availability", CIRCUIT, "max(fewestRetries, lately.requests/retryShare)", "fewestRetries"),
    "count-no-requests": ("availability", CIRCUIT, "s.requests += n", ""),
    "probe-never-leaves": ("availability", CHAT, "defer func() { ex.permit.leave() }()", "defer func() {}()"),
    "open-for-client": ("availability", ATTEMPTS, "return at.outcome == outcomePartial", "return true"),
    "open-for-request": ("availability", ATTEMPTS, "return status >= http.StatusInternalServerError", "return true"),
    "ignore-lost-connections": ("FS-05", ATTEMPTS, "case 0, http.StatusOK,", "case"),
    "repeat-into-open-circuit": ("availability", ATTEMPTS, "if failed.again != anywhere || ex.server.circuits.wait(last.deployment.ID) > 0 {", "if failed.again != anywhere {"),
    "hide-retry-after": ("availability", ERRORS, "RetryAfter: seconds, ", "RetryAfter: seconds * 0, "),
    "blame-request-for-circuit": ("availability", ROUTING, "rule != policy.RuleGateway && rule != policy.RuleCircuit ||", "rule != policy.RuleGateway ||"),
    "ignore-calls-on-their-way": ("availability", CIRCUIT, "now.failures++", "now.failures++\n\tnow.calls = now.failures"),
    "silence-hides-in-new-calls": ("availability", CIRCUIT, "calls = lately.answers + lately.failures", "_ = calls"),
    "ignore-late-answers": ("availability", CIRCUIT, "calls = lately.answers + lately.failures", "calls = lately.failures"),
    "ignore-calls-on-their-way-always": ("availability", CIRCUIT, "return p.slot <= now.number-circuitSlots", "return true"),
    "late-failures-stand-alone": ("availability", CIRCUIT, "lately.calls + lately.late", "lately.calls"),
    "late-answers-stand-alone": ("availability", CIRCUIT, "\t\tif p.late(now) {\n\t\t\tnow.late++\n\t\t}\n", ""),
    "keep-late-answers": ("availability", CIRCUIT, "s.calls, s.answers, s.failures, s.late = 0, 0, 0, 0", "s.calls, s.answers, s.failures = 0, 0, 0"),
    "late-too-early": ("availability", CIRCUIT, "now.number-circuitSlots }", "now.number-circuitSlots+1 }"),
    "count-clients-that-leave": ("availability", CIRCUIT, "s.calls--", ""),
    "leave-twice": ("availability", CIRCUIT, "\tp.left = true\n", ""),
    "pay-for-refused-retry": ("availability", CIRCUIT, "if !p.made {", "if false {"),
    "retries-are-requests": ("FS-05", CIRCUIT, "s.retries += n", "s.retries += n\n\t\ts.requests += 10 * n"),
    "never-forget-outage": ("availability", CIRCUIT, "time.Since(k.until) > memory", "false"),
    "tolerate-402": ("FS-06", ATTEMPTS, "case failed != nil && failed.hopeless:", "case at.isFailure() && failed.hopeless:"),
    "blame-provider-for-slow-client": ("availability", ATTEMPTS, " && !at.clientSlow", ""),
    "wait-for-end-of-stream": ("availability", CHAT, "\t\t\t\t\tex.permit.good()\n", ""),
    "longest-wait": ("availability", ROUTING, "health.Wait < wait", "health.Wait > wait"),
    "off-before-resting": ("availability", ROUTING, "case wait > 0:", 'case wait > 0 && off == "":'),
    "lose-late-wait": ("availability", ATTEMPTS, "policy.Health{Wait: wait}", "policy.Health{Wait: wait * 0}"),
    "ignore-key-aliases": ("INV-03", ROUTE, "|| !slices.Contains(key.Aliases, model) {\n\t\treturn Decision{}", "{\n\t\treturn Decision{}"),
    "ignore-host-allowlist": ("T-05", POLICY, "case !slices.Contains(options.AllowedHosts, u.Host):", "case false:"),
    "follow-redirects": ("T-05", UPSTREAM, "CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },", ""),
    "ignore-limits": ("fail closed", POLICY, "if len(s.Limits) > 0 && !options.EnforceLimits {", "if false {"),
    "drop-unknown-fields": ("INV-11", REQUEST, "json.Unmarshal(body, request, json.RejectUnknownMembers(true))", "json.Unmarshal(body, request)"),
    "drop-supported-field": ("INV-11", REQUEST, "upstream.Model = model", "upstream.Model, upstream.TopP = model, nil"),
    "ignore-capabilities": ("INV-11", ROUTE, "return d.Supports(capability)", "return true"),
    "log-client-model": ("INV-10", CHAT, "ex.stream = request.Stream", "ex.stream, ex.detail = request.Stream, request.Model"),
    "log-parse-error": ("INV-10", CHAT, "request, apiErr := api.ParseRequest(body)\n\tif apiErr != nil {", "request, apiErr := api.ParseRequest(body)\n\tif apiErr != nil {\n\t\tex.detail = apiErr.Message"),
    "detach-provider-call": ("FS-10", UPSTREAM, "ctx = httptrace.WithClientTrace(ctx,", "ctx = httptrace.WithClientTrace(context.WithoutCancel(ctx),"),
    "unbounded-buffer": ("FS-11", CHAT, "make(chan received), false", "make(chan received, 1<<20), false"),
    "no-write-deadline": ("FS-11", CHAT, "time.Now().Add(ex.server.config.WriteTimeout)", "time.Time{}"),
    "no-idle-timeout": ("FS-03", CHAT, "func() { cancel(errProviderIdle) }", "func() {}"),
    "idle-is-total-time": ("FS-04", UPSTREAM, "func (w *watchdog) start() { w.timer.Reset(w.limit) }\nfunc (w *watchdog) stop()  { w.timer.Stop() }",
                           "func (w *watchdog) start() {\n\tif w.limit > 0 {\n\t\tw.timer.Reset(w.limit)\n\t\tw.limit = 0\n\t}\n}\nfunc (w *watchdog) stop() {}"),
    "partial-looks-unanswered": ("FS-02", ATTEMPTS, "return &failure{outcome: outcomePartial, err: errInterrupted()}", "return &failure{outcome: outcomeProviderError, err: errInterrupted()}"),
    "idle-counts-slow-client": ("FS-11", UPSTREAM, "\tdefer r.dog.stop()\n", ""),
    "no-keep-alive": ("FS-04", CHAT, "time.NewTimer(s.config.KeepAliveInterval)", "time.NewTimer(time.Hour)"),
    "no-request-deadline": ("FS-12", CHAT, "s.config.RequestTimeout, errDeadline", "time.Hour, errDeadline"),
    "abandon-on-shutdown": ("FS-21", SERVER, "\ts.endLife()\n", ""),
    "no-drain": ("FS-21", SERVER, "err := s.public.Shutdown(drain)", "s.endLife()\n\terr := s.public.Shutdown(drain)"),
    "leak-provider-text": ("T-10", CHAT, "failed := refusal(resp, at.adapter)\n\t\tex.waitedSince(started)\n\t\treturn failed", "raw, _ := io.ReadAll(resp.Body)\n\t\treturn broken(errProvider(string(raw), false))"),
    "wrong-policy-version": ("INV-13", EXCHANGE, 'slog.Int64("policy_version", ex.snapshot.Version)', 'slog.Int64("policy_version", 0)'),
    "http-for-real-provider": ("T-05", POLICY, '(u.Scheme != "http" || d.Provider != "fake")', 'u.Scheme != "http"'),
    "claim-impossible": ("INV-11", POLICY, "if slices.Contains(cannot, c) {", "if false && slices.Contains(cannot, c) {"),
    "credential-path": ("INV-10", POLICY, "!credentialName.MatchString(d.CredentialRef)", 'd.CredentialRef == ""'),
    "http-not-allowed-here": ("T-05", POLICY, 'case u.Scheme != "https" && !options.AllowInsecureFake:', "case false:"),
    "call-blocked-model": ("T-05", POLICY, "\treturn d.Blocked\n", '\treturn ""\n'),
    "call-without-secret": ("fail closed", ATTEMPTS, "ex.server.credentials(at.deployment.CredentialRef); err != nil {", "ex.server.credentials(at.deployment.CredentialRef); err != nil && false {"),
    "never-expires": ("INV-09", STORE, "case age > ServeFor:", "case false:"),
    "serve-expired": ("INV-09", STORE, "if freshness == Expired {", 'if freshness == "" {'),
    "never-stale": ("INV-09", STORE, "case age > FreshFor:", "case false:"),
    "ready-without-policy": ("INV-09", SERVER, "|| s.policies.Current() == nil", ""),
    "refusal-renews": ("INV-09", POLLER, "next, err := policy.Parse(raw, p.options)\n\tif err != nil {", "next, err := policy.Parse(raw, p.options)\n\tif err != nil {\n\t\tif current != nil {\n\t\t\tp.store.Confirm(current, asked)\n\t\t}"),
    "accept-older": ("FS-18", POLLER, "if next.Version < current.Version {", "if false {"),
    "accept-twice-issued": ("INV-13", POLLER, "&& !next.IssuedAt.Equal(current.IssuedAt)", "&& false"),
    "two-snapshots": ("INV-13", EXCHANGE, "if ex.snapshot != nil {\n\t\tattributes", "if ex.snapshot = ex.server.policies.Current(); ex.snapshot != nil {\n\t\tattributes"),
    "ignore-poll-status": ("FS-18", POLLER, "case resp.StatusCode != http.StatusOK:", "case false:"),
    "same-moment-polls": ("load", POLLER, "interval - jitter + rand.N(2*jitter)", "interval + 0*rand.N(jitter)"),
    "follow-policy-redirect": ("T-05", POLLER, "CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },", ""),
    "policy-through-proxy": ("T-05", POLLER, "&http.Transport{", "&http.Transport{Proxy: http.ProxyFromEnvironment, "),
    "poll-forever": ("INV-09", POLLER, "Timeout: pollTimeout,\n", "Timeout: 0,\n"),
    "age-from-answer": ("INV-09", POLLER, "p.store.Confirm(next, asked)", "p.store.Confirm(next, time.Now())"),
    "age-from-not-modified": ("INV-09", POLLER, "p.store.Confirm(current, asked)", "p.store.Confirm(current, time.Now())"),
    "keep-silent-connection": ("INV-09", POLLER, "protocols.SetHTTP1(true)", "protocols.SetHTTP2(true)"),
    "plain-http-policy": ("T-09", POLLER, '(u.Scheme != "http" || !allowInsecure)', 'u.Scheme != "http"'),
    "profiles-always": ("INV-10", MAIN, 'if address == "" {', "if false {"),
    "start-without-secret": ("fail closed", MAIN, 'if secret == "" || ', "if "),
    "log-credential": ("INV-10", UPSTREAM, "at.adapter.Authorize(req.Header, at.credential)", 'at.adapter.Authorize(req.Header, at.credential)\n\t\ts.logger.Info("call", "credential", at.credential)'),
    "ignore-openai-error": ("INV-06", OPENAI, "if chunk.Error != nil && chunk.Error.Kind() != 'n' {", "if false {"),
    "retry-out-of-funds": ("fail closed", CHAT, "adapter.OutOfFunds(resp.StatusCode, body)", "false && adapter.OutOfFunds(resp.StatusCode, body)"),
    "ignore-anthropic-error": ("INV-06", ANTHROPIC, "return nil, false, errReported", "return nil, false, nil"),
    "accept-any-stop-reason": ("INV-06", ANTHROPIC, 'return "", errUnfinished', 'return "stop", nil'),
    "early-anthropic-end": ("INV-06", ANTHROPIC, "s.stop = data.Delta.StopReason\n", "s.stop = data.Delta.StopReason\n\t\t\treturn s.end()\n"),
    "open-tool-call": ("INV-14", ANTHROPIC, 'finish == "tool_calls" && len(s.open) > 0', "false"),
    "run-refused-call": ("INV-14", ANTHROPIC, 'if finish != "tool_calls" {', "if false {"),
    "early-arguments": ("INV-14", ANTHROPIC, 'if finish == "tool_calls" {\n\t\tlast', "if true {\n\t\tlast"),
    "wait-for-error-body": ("FS-03", CHAT, "_ = resp.Body.Close() })\n\t\tbody", "})\n\t\tbody"),
    "leak-reasoning": ("INV-10", ANTHROPIC, 'return blockType == "thinking" || blockType == "redacted_thinking"', "return false"),
    "drop-anthropic-field": ("INV-11", ANTHROPIC, "out.StopSequences = []string{one}", "_ = one"),
    "hide-anthropic-limits": ("INV-11", ANTHROPIC, 'if param := unavailable(request); param != "" {', "if false {\n\t\tparam := unavailable(request)"),
    "sum-usage": ("INV-13", ANTHROPIC, "*field.to = *field.from", "sum := **field.from\n\t\t\tif *field.to != nil {\n\t\t\t\tsum += **field.to\n\t\t\t}\n\t\t\t*field.to = &sum"),
    "split-tool-results": ("tool loop", ANTHROPIC, 't.Content[0].Type == "tool_result"', "false"),
    "one-too-many": ("INV-04", ADMIT, "redis.call('ZCARD', s.inflight) >= s.concurrency", "redis.call('ZCARD', s.inflight) > s.concurrency"),
    "ignore-marker": ("INV-03", ADMIT, "if redis.call('EXISTS', s.revoked) == 1 then", "if false then"),
    "bucket-overflows": ("INV-04", ADMIT, "return math.min(size * minute, tonumber(stored[1]) + passed * rate)", "return tonumber(stored[1]) + passed * rate"),
    "key-stays-forever": ("memory", ADMIT, "redis.call('PEXPIRE', s.inflight, lease)", ""),
    "absurd-usage": ("contract", RESERVE, "min(output, admission.MostTokens)\n\t\tresult.Cost", "output\n\t\tresult.Cost"),
    "reserve-anything": ("availability", ROUTE, "return need.Output <= d.ContextTokens", "return true"),
    "charge-unsent-stream": ("INV-08", CHAT, "ex.abort(ctx, at, context.Cause(ctx), !unexecuted, output)", "ex.abort(ctx, at, context.Cause(ctx), true, output)"),
    "believe-half-usage": ("INV-08", RESPONSE, "u.CompletionTokens == nil || *u.PromptTokens < 0", "*u.PromptTokens < 0"),
    "believe-early-usage": ("INV-08", CHAT, "if finished {", "if true {"),
    "free-timeouts": ("INV-08", RESERVE, "case http.StatusRequestTimeout:\n\t\treturn false", "case http.StatusRequestTimeout:\n\t\treturn true"),
    "wrong-month": ("INV-01", CLOSE, "stored[3] or month_of(now)", "month_of(now)"),
    "close-twice": ("INV-05", CLOSE, "if mark == '1' or (mark and abandoned) then return 0 end", ""),
    "forget-empty-redis": ("FS-15", ADMIT, "if ARGV[6] == '1' and", "if false and"),
    "endless-backlog": ("FS-19", ADMIT, "KEYS[5]) >= most", "KEYS[5]) > most"),
    "never-sweep": ("FS-13", ADMISSION, "Stop: strconv.FormatInt(now.UnixMilli(), 10)", "Stop: strconv.FormatInt(now.UnixMilli()*0, 10)"),
    "sweep-too-early": ("INV-08", ADMISSION, "Stop: strconv.FormatInt(now.UnixMilli(), 10)", "Stop: strconv.FormatInt(now.UnixMilli()*2, 10)"),
    "stop-at-unreadable": ("FS-13", ADMISSION, "return closed, err\n\t\t\t}\n\t\t\tcontinue\n", "return closed, err\n\t\t\t}\n\t\t\treturn closed, problem\n"),
    "keep-unreadable": ("FS-13", ADMISSION, "pipe.ZRem(ctx, ends, name)", ""),
    "events-for-nobody": ("availability", ADMISSION, "document, abandoned, !r.options.NoLedger}", "document, abandoned, true}"),
    "cap-for-nobody": ("availability", ADMISSION, "settings.MostEvents = -1", "settings.MostEvents = 1"),
    "gate-off": ("FS-15", MAIN, 'options.Rebuilt = getenv("TOLLGATE_CONTROL_PLANE_URL") != ""', "options.Rebuilt = false"),
    "forget-held-soon": ("FS-20", CLOSE, "month, 'EX', 86400)", "month, 'EX', 3600)"),
    "marks-for-a-day": ("memory", CLOSE, "1, 'EX', 3600) end", "1, 'EX', 86400) end"),
    "sweep-for-free": ("INV-08", ADMISSION, "OutputTokens: a.OutputTokens, Cost: stored.Cost,", "OutputTokens: a.OutputTokens,"),
    "charge-late-close-again": ("FS-20", CLOSE, "tonumber(ARGV[3]) - tonumber(held)", "tonumber(ARGV[3])"),
    "forget-sweep": ("FS-20", CLOSE, "if abandoned then\n", "if false then\n"),
    "keep-dead-connection": ("availability", UPSTREAM, "SendPingTimeout: config.ProviderPing", "SendPingTimeout: 0"),
    "refill-new-limit": ("INV-04", CLOSE, "if rate == tpm or back < 0 then", "if true then"),
    "cut-new-limit": ("availability", CLOSE, "tonumber(bucket[3]) or tpm", "tpm"),
    "late-admission": ("FS-13", CLOSE, "  closed()\n  return 0", "  return 0"),
    "crowd-out": ("FS-14", RESERVE, "ex.server.settle(ex.server.doubtful, request, nil)", "ex.server.settle(ex.server.settling, request, nil)"),
    "paused-limit-stops-policy": ("availability", POLICY, "(*l.Burst == 0 && *l.RPM != 0)", "(*l.Burst == 0) != (*l.RPM == 0)"),
    "keep-lease": ("FS-13", CLOSE, "redis.call('ZREM', inflight, ARGV[1])", ""),
    "refund-unknown": ("INV-08", RESERVE, "OutputTokens: estimate.OutputTokens, Cost: at.reserved.Cost,", "OutputTokens: estimate.OutputTokens,"),
    "forgive-overuse": ("INV-04", CLOSE, "level = math.min(full, level + back * minute)", "level = math.min(full, math.max(0, level + back * minute))"),
    "plain-redis": ("T-09", ADMISSION, 'if u.Scheme == "redis" && !settings.Insecure {', "if false {"),
    "repeat-admission": ("INV-04", ADMISSION, "options.MaxRetries = -1", "options.MaxRetries = 3"),
    "admit-without-redis": ("fail closed", RESERVE, "return errAdmissionUnavailable()\n\t}\n\tif decision", "return nil\n\t}\n\tif decision"),
    "forget-lost-admission": ("INV-08", RESERVE, "if !errors.Is(err, admission.ErrNotAsked) {", "if false && !errors.Is(err, admission.ErrNotAsked) {"),
    "unknown-is-free": ("INV-08", RESERVE, "if at.unexecuted {", "if at.unexecuted || at.usage == nil {"),
    "spend-past-budget": ("INV-04", ADMIT, "taken + cost > s.budget", "taken > s.budget"),
    "ignore-reserved": ("INV-04", ADMIT, "+ tonumber(stored[2] or 0)", ""),
    "budget-optional": ("fail closed", ADMISSION, "budget = max(budget, 0)", "_ = budget"),
    "no-event": ("INV-08", CLOSE, "if charged and ledger then", "if false then"),
    "forget-spending": ("INV-04", CLOSE, "if charged then redis.call('HINCRBY', spending, 'spent', ARGV[3]) end", ""),
    "keep-reserved": ("INV-04", CLOSE, "if reserved and stored[2] ~= '0' then", "if false then"),
    "lose-orphan": ("INV-08", CLOSE, "if not reserved and not charged then", "if not reserved then"),
    "round-down": ("money", POLICY, "Add(sum, big.NewInt(million-1)).", ""),
    "hide-uncertainty": ("INV-08", RESERVE, "Kind: admission.UncertainHold,", "Kind: admission.Settlement,"),
    "failure-is-free": ("INV-08", RESERVE, "&& status < http.StatusInternalServerError", "&& status < 600"),
    "leaving-client-keeps-lease": ("FS-10", RESERVE, "context.WithoutCancel(ex.r.Context())", "ex.r.Context()"),
    "never-settle": ("INV-08", CHAT, "defer ex.settle()", ""),
    "drop-settlements-at-exit": ("FS-21", SERVER, "s.unsettled.Wait()", "_ = 0"),
    "client-waits-for-redis": ("latency", EXCHANGE, 'header.Set("Content-Length", strconv.Itoa(len(body)))', ""),
    "limit-of-nobody": ("fail closed", POLICY, "known = s.tenants[l.ID] != nil", "known = true"),
    "no-reasoning-warning": ("ADR-0005", ANTHROPIC, "call.Warning = ReasoningNotPreserved", ""),
    "refusals-begin-late": ("telemetry", METRICS, "m.refusal(context.Background(), string(reason), 0)", "_ = reason"),
    "any-model-is-a-label": ("INV-10", METRICS, 'return labelAlias.String("none")', "return labelAlias.String(ex.requestID)"),
    "waiting-is-overhead": ("NFR-01", METRICS, "ex.waited += time.Since(start)", "_ = start"),
    "pause-is-overhead": ("NFR-01", ATTEMPTS, "defer ex.waitedSince(time.Now())", ""),
    "stream-wait-is-overhead": ("NFR-01", CHAT, "case item, open = <-items:\n\t\t\tex.waitedSince(waiting)", "case item, open = <-items:"),
    "refusal-is-overhead": ("NFR-01", CHAT, "failed := refusal(resp, at.adapter)\n\t\tex.waitedSince(started)", "failed := refusal(resp, at.adapter)"),
    "hang-up-is-overhead": ("NFR-01", CHAT, "ex.waitedSince(started)\n\t\treturn ex.abort(ctx, at, err, sent, false)", "return ex.abort(ctx, at, err, sent, false)"),
    "silence-is-overhead": ("NFR-01", CHAT, "case <-ex.quiet():\n\t\t\tex.waitedSince(waiting)", "case <-ex.quiet():"),
    "charge-counted-again": ("telemetry", RESERVE, "\ts.metrics.asked(ctx, \"close\", started, err)", "\ts.metrics.asked(ctx, \"close\", started, err)\n\tif result != nil {\n\t\ts.metrics.cost.Add(ctx, result.Cost)\n\t}"),
    "duration-in-milliseconds": ("telemetry", METRICS, "m.answers.Record(ctx, took.Seconds()", "m.answers.Record(ctx, 1000*took.Seconds()"),
    "doubt-does-not-wait": ("telemetry", METRICS, "len(s.settling) + len(s.doubtful)", "len(s.settling)"),
    "look-changes-circuit": ("telemetry", METRICS, "for deployment, k := range c.all {", "for deployment := range c.all {\n\t\tk := c.of(deployment)"),
    "old-outage-shown": ("telemetry", METRICS, "k.until.IsZero() || k.outdated()", "k.until.IsZero()"),
    "client-flags-in-event": ("telemetry", EXCHANGE, """span.SpanID().String() + "-01\"""", """span.SpanID().String() + "-" + span.TraceFlags().String()"""),
    "client-trace-state": ("INV-10", EXCHANGE, "caller.WithTraceState(trace.TraceState{})", "caller"),
    "traces-before-metrics": ("telemetry", TELEMETRY, "go func() { traces <- t.traces.Shutdown(ctx) }()", "traces <- t.traces.Shutdown(ctx)"),
    "endless-telemetry-line": ("telemetry", TELEMETRY, "detail[:min(len(detail), enough)]", "detail[:max(len(detail), enough)]"),
    "overhead-at-the-end": ("NFR-01", METRICS, "\tex.answered = true\n", ""),
    "active-forever": ("telemetry", CHAT, "defer s.metrics.active.Add(ex.r.Context(), -1, running)", ""),
    "fallback-is-a-retry": ("telemetry", METRICS, "if before.deployment == at.deployment {", "if before != nil {"),
    "open-looks-probing": ("telemetry", METRICS, "case time.Until(k.until) > 0:", "case false:"),
    "charge-not-counted": ("telemetry", RESERVE, "ex.countCharge(at, result)", ""),
    "estimate-in-the-ratio": ("telemetry", METRICS, "if result.Basis == admission.ProviderReported && at", "if at"),
    "left-client-blames-redis": ("telemetry", RESERVE, "left := ex.r.Context().Err() != nil", "left := false && ex.r.Context().Err() != nil"),
    "trace-of-everybody": ("telemetry", EXCHANGE, "if !span.IsSampled() {", "if false {"),
    "client-decides-sampling": ("telemetry", TELEMETRY, "sdktrace.WithSampler(sdktrace.TraceIDRatioBased(kept))", "sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(kept)))"),
    "endless-telemetry-log": ("telemetry", TELEMETRY, "now.UnixNano() >= until &&", ""),
}


WORKERS = 4
servers = queue.SimpleQueue()


def docker(*arguments):
    return subprocess.run(["docker", *arguments], check=True, capture_output=True, text=True).stdout.strip()


def run(name):
    guards, file, original, replacement = MUTATIONS[name]
    source = GATEWAY / file
    text = source.read_text(encoding="utf-8")
    if text.count(original) != 1:
        return name, guards, "INVALID", f"found {text.count(original)} matches in {file}"
    with tempfile.TemporaryDirectory() as directory:
        mutant = pathlib.Path(directory, "mutant.go")
        mutant.write_text(text.replace(original, replacement), encoding="utf-8")
        overlay = pathlib.Path(directory, "overlay.json")
        overlay.write_text(json.dumps({"Replace": {str(source): str(mutant)}}), encoding="utf-8")
        redis = servers.get()
        result = subprocess.run(
            ["go", "test", "-vet=off", "-failfast", "-timeout=60s", f"-overlay={overlay}", "./internal/...", "./cmd/..."],
            env=dict(os.environ, CI="true", TOLLGATE_TEST_REDIS=f"redis://{redis}"),  # a test without its Redis must fail, not be skipped
            cwd=GATEWAY, capture_output=True, text=True, encoding="utf-8", errors="replace",
        )
        servers.put(redis)
    output = result.stdout + result.stderr
    if "[build failed]" in output:
        why = re.findall(r"^(?!#|FAIL|ok|\?).+", output, re.M)
        return name, guards, "INVALID", "does not compile: " + "; ".join(why[:2])[:300]
    if result.returncode == 0:
        return name, guards, "SURVIVED", ""
    failed = re.findall(r"^--- FAIL: (\w+)", output, re.M)
    return name, guards, "caught", ", ".join(dict.fromkeys(failed)) or "timeout"


def main():
    names = sys.argv[1:] or list(MUTATIONS)
    if names[0] == "--shard":
        number, count = map(int, names[1].split("/"))
        names = list(MUTATIONS)[number - 1 :: count]
    containers = []
    try:
        for _ in range(min(WORKERS, len(names))):
            containers.append(docker("run", "--detach", "--rm", "--publish", "127.0.0.1::6379", "redis:8-alpine", "redis-server", "--save", ""))
            servers.put(docker("port", containers[-1], "6379/tcp").splitlines()[0])
        with ThreadPoolExecutor(max_workers=WORKERS) as pool:
            results = list(pool.map(run, names))
    finally:
        if containers:
            docker("rm", "--force", *containers)
    for name, guards, verdict, detail in results:
        print(f"{verdict:8}  {name:24} {guards:12} {detail}")
    caught = sum(verdict == "caught" for _, _, verdict, _ in results)
    print(f"\n{caught} of {len(results)} caught")
    return caught != len(results)


if __name__ == "__main__":
    sys.exit(main())
