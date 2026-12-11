package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func (e CompactionEnv) runHandoverWithFallback(
	ctx context.Context,
	provider core.Provider,
	config CompactionConfig,
	model, currentSystemPrompt string,
	messages []core.Message,
	policy, trigger core.Message,
	allowFork bool,
) (core.TextStreamResult, error) {
	collected, err := e.runHandoverAttempt(ctx, provider, config, model, currentSystemPrompt, messages, policy, trigger, allowFork)
	if err != nil && allowFork && errors.Is(err, core.ErrHelperForkUnavailable) {
		return e.runHandoverAttempt(ctx, provider, config, model, currentSystemPrompt, messages, policy, trigger, false)
	}
	return collected, err
}

func (e CompactionEnv) runHandoverAttempt(
	ctx context.Context,
	provider core.Provider,
	config CompactionConfig,
	model, currentSystemPrompt string,
	messages []core.Message,
	policy, trigger core.Message,
	useFork bool,
) (core.TextStreamResult, error) {
	var handoverProvider core.Provider
	var reqMessages []core.Message
	if useFork {
		var ok bool
		handoverProvider, ok = e.forkProvider(provider)
		if !ok {
			useFork = false
		}
	}
	if useFork {
		// Claude CLI consumes this out-of-band as --system-prompt. Responses
		// continuation deliberately filters it and sends only policy + trigger.
		if currentSystemPrompt != "" {
			reqMessages = append(reqMessages, core.SystemText(currentSystemPrompt))
		}
		reqMessages = append(reqMessages, policy, trigger)
	} else {
		handoverProvider = e.isolatedProvider(provider)
		inputLimit := config.InputLimit
		if inputLimit <= 0 {
			inputLimit = e.inputLimitForModel(model)
		}
		reqMessages = buildHelperRequestMessages(
			currentSystemPrompt,
			messages,
			inputLimit,
			"I'll now prepare the handover briefing.",
			policy,
			trigger,
		)
	}
	if handoverProvider != provider {
		if cleaner, ok := handoverProvider.(ProviderCleaner); ok {
			defer cleaner.CleanupMCP()
		}
	}

	budget := e.clampOutputTokens(12_000, model)
	stream, err := handoverProvider.Stream(ctx, core.Request{
		Model:                          model,
		Messages:                       reqMessages,
		MaxOutputTokens:                budget,
		MaxTurns:                       1,
		Ephemeral:                      !useFork,
		IncludeDeveloperInContinuation: useFork,
	})
	if err != nil {
		return core.TextStreamResult{}, fmt.Errorf("handover stream failed: %w", err)
	}
	defer stream.Close()

	collected, err := core.CollectTextStream(stream, nil)
	if err != nil {
		return core.TextStreamResult{}, fmt.Errorf("handover recv failed: %w", err)
	}
	return collected, nil
}
