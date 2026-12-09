// Package llm turns buggrit's model config into maestro-llms chat clients,
// one per review stage (docs/design.md §4, §9).
//
// Every client is wrapped in maestro-llms' recommended middleware chain
// (validation, retry, per-attempt timeout, circuit breaker, rate limit), and
// all stages share one limiter. That limiter is the single place model-call
// concurrency is bounded: by limits.max_concurrency for the run, and, for
// stages that share a rate limit across runs, by that limit too.
package llm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/SnapdragonPartners/maestro-llms/llms"
	"github.com/SnapdragonPartners/maestro-llms/llms/middleware"
	"github.com/SnapdragonPartners/maestro-llms/llms/providers/anthropic"
	"github.com/SnapdragonPartners/maestro-llms/llms/providers/google"
	"github.com/SnapdragonPartners/maestro-llms/llms/providers/ollama"
	"github.com/SnapdragonPartners/maestro-llms/llms/providers/openai"
	"github.com/SnapdragonPartners/maestro-llms/llms/providers/openaicompat"
	"github.com/SnapdragonPartners/maestro-llms/llms/ratelimit"

	"github.com/SnapdragonPartners/buggrit/internal/config"
)

// Clients holds one ready-to-use chat client per stage.
type Clients struct {
	Find   llms.ChatClient
	Verify llms.ChatClient
	Dedupe llms.ChatClient
	// Limiter is the run's own limit, shared by every client above.
	Limiter ratelimit.Limiter
	// Shared is what happened with the shared rate limit; nil without one.
	Shared *SharedState
}

// For returns the client for a stage.
func (c *Clients) For(s config.Stage) llms.ChatClient {
	switch s {
	case config.StageFind:
		return c.Find
	case config.StageVerify:
		return c.Verify
	case config.StageDedupe:
		return c.Dedupe
	}
	return nil
}

// baseFactory builds an unwrapped provider client. Tests replace it to avoid
// constructing real providers.
type baseFactory func(m *config.Model, apiKey string) (llms.ChatClient, error)

type options struct {
	getenv    func(string) string
	newBase   baseFactory
	observer  middleware.Observer
	reasoning ReasoningObserver
	shared    *Shared
	retry     middleware.RetryConfig
}

// Retry is the model calls' retry policy (design §9): five attempts, spaced
// so a call rides out a provider outage of about five minutes. The waits
// between attempts are 20s, 40s, 80s and 160s, give or take the jitter. A
// call waiting to retry holds no slot of the run's limit or the shared one,
// since retry wraps the rate limit in the chain.
func Retry() middleware.RetryConfig {
	return middleware.RetryConfig{
		MaxAttempts:   5,
		InitialDelay:  20 * time.Second,
		MaxDelay:      160 * time.Second,
		BackoffFactor: 2,
		Jitter:        0.1,
	}
}

// circuit is a stage's circuit breaker. Its threshold is the failures the
// calls running at once (at most max_concurrency) make in their retry
// windows, so it never opens while one of them is still retrying: an open
// breaker's error isn't retried, and would cut a window short. Only a call
// that has used its whole window opens it, and then later calls fail fast
// until it lets a trial through, which is the breaker's job.
func circuit(retry middleware.RetryConfig, maxConcurrency int) middleware.CircuitConfig {
	return middleware.CircuitConfig{FailureThreshold: retry.MaxAttempts * max(maxConcurrency, 1)}
}

// defaults are New's options before any Option applies.
func defaults() options {
	return options{getenv: os.Getenv, newBase: newProviderClient, retry: Retry()}
}

// Option customizes New.
type Option func(*options)

// WithBase replaces the provider clients New wraps, so a test can run the
// real middleware over fakes.
func WithBase(f func(m *config.Model, apiKey string) (llms.ChatClient, error)) Option {
	return func(o *options) { o.newBase = f }
}

// WithGetenv replaces os.Getenv for reading API keys.
func WithGetenv(f func(string) string) Option { return func(o *options) { o.getenv = f } }

// WithRetry replaces Retry's policy, so a test needn't wait minutes.
func WithRetry(r middleware.RetryConfig) Option { return func(o *options) { o.retry = r } }

// WithObserver adds maestro-llms' metrics middleware, reporting one event per
// provider attempt.
func WithObserver(obs middleware.Observer) Option { return func(o *options) { o.observer = obs } }

// ReasoningObserver learns, once per stage, what reasoning control the
// provider actually received for the stage's reasoning_effort. applied is nil
// when the provider couldn't express it and the model's default applied.
type ReasoningObserver interface {
	ObserveReasoning(stage config.Stage, effort string, applied *llms.ReasoningConfig)
}

// WithReasoningObserver reports what each stage's reasoning_effort became.
// Stages without one aren't reported.
func WithReasoningObserver(obs ReasoningObserver) Option {
	return func(o *options) { o.reasoning = obs }
}

// New builds the stage clients for cfg. Stages that resolve to the same model
// still get separate clients, so each has its own circuit breaker; they share
// the run's limiter, and the stages that share a rate limit across runs use
// it too (WithShared).
func New(cfg *config.Config, opts ...Option) (*Clients, error) {
	o := defaults()
	for _, opt := range opts {
		opt(&o)
	}

	lim, err := ratelimit.NewInMemoryLimiter(ratelimit.Config{MaxConcurrency: cfg.Limits.MaxConcurrency})
	if err != nil {
		return nil, fmt.Errorf("limiter: %w", err)
	}
	out := &Clients{Limiter: lim}
	retry := o.retry
	if o.shared != nil && len(o.shared.Stages) > 0 {
		out.Shared = &SharedState{now: time.Now}
	}
	for _, s := range config.Stages() {
		m := cfg.Stage(s)
		key := ""
		if m.APIKeyEnv != "" {
			key = o.getenv(m.APIKeyEnv)
			if key == "" && keyRequired(m.Provider) {
				return nil, fmt.Errorf("stage %s: environment variable %s is empty or unset", s, m.APIKeyEnv)
			}
		}
		base, err := o.newBase(&m, key)
		if err != nil {
			return nil, fmt.Errorf("stage %s: %w", s, err)
		}
		var stageLim ratelimit.Limiter = lim
		if st, ok := sharedStage(o.shared, s); ok {
			stageLim = newSharedLimiter(lim, o.shared.Limiter, st, out.Shared)
		}
		c := forStage(middleware.RecommendedChat(base, middleware.RecommendedConfig{
			Limiter:  stageLim,
			Observer: o.observer,
			Retry:    &retry,
			Circuit:  circuit(retry, cfg.Limits.MaxConcurrency),
			Timeout:  m.RequestTimeout.Std(),
		}), s, &m, o.reasoning)
		switch s {
		case config.StageFind:
			out.Find = c
		case config.StageVerify:
			out.Verify = c
		case config.StageDedupe:
			out.Dedupe = c
		}
	}
	return out, nil
}

func sharedStage(s *Shared, stage config.Stage) (SharedStage, bool) {
	if s == nil {
		return SharedStage{}, false
	}
	st, ok := s.Stages[stage]
	return st, ok
}

// forStage applies a stage's max_output_tokens and reasoning_effort to every
// request. A caller's smaller token limit, or its own reasoning setting, is
// kept.
func forStage(c llms.ChatClient, s config.Stage, m *config.Model, obs ReasoningObserver) llms.ChatClient {
	if m.MaxOutputTokens <= 0 && m.ReasoningEffort == "" {
		return c
	}
	sc := &stageClient{ChatClient: c, stage: s, max: m.MaxOutputTokens, obs: obs}
	if m.ReasoningEffort != "" {
		sc.reasoning = &llms.ReasoningConfig{Effort: llms.ReasoningEffort(m.ReasoningEffort)}
	}
	return sc
}

type stageClient struct {
	llms.ChatClient
	reasoning *llms.ReasoningConfig
	obs       ReasoningObserver
	stage     config.Stage
	reported  sync.Once
	max       int
}

// Complete applies the stage's settings and forwards the request. The
// signature is fixed by llms.ChatClient.
//
//nolint:gocritic // hugeParam: req is passed by value to satisfy the interface
func (c *stageClient) Complete(ctx context.Context, req llms.ChatRequest) (llms.ChatResponse, error) {
	if c.max > 0 && (req.MaxTokens <= 0 || req.MaxTokens > c.max) {
		req.MaxTokens = c.max
	}
	ours := c.reasoning != nil && req.Reasoning == nil
	if ours {
		r := *c.reasoning
		req.Reasoning = &r
	}
	resp, err := c.ChatClient.Complete(ctx, req)
	if err == nil && ours && c.obs != nil {
		c.reported.Do(func() { c.obs.ObserveReasoning(c.stage, string(c.reasoning.Effort), resp.AppliedReasoning) })
	}
	return resp, err //nolint:wrapcheck // a transparent decorator; callers inspect the provider error directly
}

// keyRequired reports whether a provider cannot work without an API key.
// Ollama and OpenAI-compatible endpoints may run without auth.
func keyRequired(provider string) bool {
	switch provider {
	case config.ProviderAnthropic, config.ProviderOpenAI, config.ProviderGoogle:
		return true
	}
	return false
}

// newProviderClient maps buggrit's provider names onto maestro-llms
// packages. This is the only place that mapping lives (§4).
func newProviderClient(m *config.Model, apiKey string) (llms.ChatClient, error) {
	var (
		c   llms.ChatClient
		err error
	)
	switch m.Provider {
	case config.ProviderAnthropic:
		opts := []anthropic.Option{anthropic.WithAPIKey(apiKey), anthropic.WithModel(m.Model)}
		if m.BaseURL != "" {
			opts = append(opts, anthropic.WithBaseURL(m.BaseURL))
		}
		c, err = anthropic.New(opts...)
	case config.ProviderOpenAI:
		opts := []openai.Option{openai.WithAPIKey(apiKey), openai.WithModel(m.Model)}
		if m.BaseURL != "" {
			opts = append(opts, openai.WithBaseURL(m.BaseURL))
		}
		c, err = openai.New(opts...)
	case config.ProviderGoogle:
		opts := []google.Option{google.WithAPIKey(apiKey), google.WithModel(m.Model)}
		if m.BaseURL != "" {
			opts = append(opts, google.WithBaseURL(m.BaseURL))
		}
		c, err = google.New(opts...)
	case config.ProviderOllama:
		opts := []ollama.Option{ollama.WithModel(m.Model)}
		if m.BaseURL != "" {
			opts = append(opts, ollama.WithBaseURL(m.BaseURL))
		}
		c, err = ollama.New(opts...)
	case config.ProviderOpenAICompatible:
		// maestro-llms' openaicompat package speaks the generic OpenAI Chat
		// Completions surface (ADR-0015), which is what LunaRoute and other
		// OpenAI-compatible routers expose.
		opts := []openaicompat.Option{openaicompat.WithBaseURL(m.BaseURL), openaicompat.WithModel(m.Model)}
		if apiKey != "" {
			opts = append(opts, openaicompat.WithAPIKey(apiKey))
		}
		c, err = openaicompat.New(opts...)
	default:
		return nil, fmt.Errorf("unknown provider %q", m.Provider)
	}
	if err != nil {
		return nil, fmt.Errorf("create %s client: %w", m.Provider, err)
	}
	if c == nil {
		return nil, errors.New("provider returned a nil client")
	}
	return c, nil
}
