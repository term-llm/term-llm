package sessions

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/config"
	internalreasoning "github.com/term-llm/term-llm/internal/reasoning"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/session/export"
	sharepkg "github.com/term-llm/term-llm/internal/share"
)

type ShareOutput struct {
	Provider   sharepkg.ProviderID `json:"provider"`
	ID         string              `json:"id"`
	URL        string              `json:"url"`
	SourceURL  string              `json:"source_url,omitempty"`
	Visibility sharepkg.Visibility `json:"visibility"`
	Ready      bool                `json:"ready"`
	Scope      session.ShareScope  `json:"scope"`
	Updated    bool                `json:"updated"`
}

func (a App) Share(cmd *cli.Command, args []string) error {
	cfg, err := a.LoadConfig()
	if err != nil {
		return err
	}
	storeCfg := a.SessionStoreConfig(cfg)
	if !storeCfg.Enabled {
		return fmt.Errorf("session storage is disabled (check sessions.enabled and --no-session)")
	}
	store, err := session.NewStore(storeCfg)
	if err != nil {
		return err
	}
	defer store.Close()

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	sess, err := store.GetByPrefix(ctx, args[0])
	if err != nil {
		return fmt.Errorf("failed to get session: %w", err)
	}
	if sess == nil {
		return fmt.Errorf("session %q not found", args[0])
	}

	requestedVisibility := sharepkg.Visibility(strings.ToLower(strings.TrimSpace(a.ShareVisibility)))
	if requestedVisibility != "" && !sharepkg.ValidVisibility(requestedVisibility) {
		return fmt.Errorf("invalid visibility %q: expected public, unlisted, or private", a.ShareVisibility)
	}
	publisher, capabilities, visibility, err := a.prepareShareProvider(ctx, cmd, cfg.Share, sess.Share, requestedVisibility)
	if err != nil {
		return err
	}

	messages, _, err := session.LoadScrollbackWithBoundary(ctx, store, sess)
	if err != nil {
		return fmt.Errorf("failed to get messages: %w", err)
	}
	exportOptions, err := ShareExportOptions(cfg, sess, a.ShareIncludeRawReasoning)
	if err != nil {
		return err
	}
	if a.ShareIncludeRawReasoning {
		fmt.Fprintln(cmd.ErrOrStderr(), "WARNING: raw model reasoning was explicitly requested and may contain private or sensitive information.")
	}
	hadExistingShare := sess.Share.Exists()
	if hadExistingShare {
		sess.Share.Normalize()
	}
	updater, canUpdate := publisher.(sharepkg.Updater)
	willUpdate := !a.ShareNew && hadExistingShare && canUpdate &&
		isSessionShareFor(sess.Share, capabilities.Provider.ID) && capabilities.Supports(sharepkg.OperationUpdate)
	excludeTools, excludeImages, err := a.shareExclusions(sess.Share, willUpdate)
	if err != nil {
		return err
	}
	// Audio consent is never inherited from an earlier share or configuration.
	exportOptions.IncludeAudio = a.ShareIncludeAudio
	exportOptions.Images, exportOptions.AssetMediaTypes = export.ShareImageOptions(capabilities, !excludeImages)
	visible := export.VisibleMessages(messages)
	if excludeTools {
		visible, exportOptions.Media = export.StripToolActivity(visible)
	}
	files, exportResult, err := export.ShareBundleWithResult(sess, visible, exportOptions)
	if err != nil {
		return err
	}
	if a.ShareIncludeAudio {
		reportAudioOmissions(cmd, exportResult)
	}
	name := strings.TrimSpace(sess.PreferredShortTitle())
	if name == "" {
		name = fmt.Sprintf("#%d", sess.Number)
	}
	request := sharepkg.Request{
		RequestID: sharepkg.NewRequestID(), Title: name,
		Description: "term-llm session: " + name, Visibility: visibility,
		Entrypoint: "index.html", Files: files,
	}

	var result sharepkg.Result
	if willUpdate {
		result, err = updater.Update(ctx, sess.Share.ID, request)
	} else {
		if hadExistingShare {
			fmt.Fprintf(cmd.ErrOrStderr(), "WARNING: creating a new %s share will replace the saved share state; the previous %s link may remain active and must be managed with that provider.\n", capabilities.Provider.Name, sess.Share.Provider)
		}
		result, err = publisher.Create(ctx, request)
	}
	if err != nil {
		return err
	}
	if result.Provider == "" {
		result.Provider = capabilities.Provider.ID
	}

	reportRemovedShareAudio(cmd, sess.Share, willUpdate, exportResult)
	now := time.Now()
	sharedAt := now
	if willUpdate && !sess.Share.SharedAt.IsZero() {
		sharedAt = sess.Share.SharedAt
	}
	state := &session.ShareState{
		Provider: string(result.Provider), ID: result.ID, URL: result.URL, SourceURL: result.SourceURL,
		Visibility: string(result.Visibility), Scope: session.ShareScopeSession,
		ExcludeTools: excludeTools, ExcludeImages: excludeImages, IncludedAudio: exportResult.AudioEmbedded > 0,
		SharedAt: sharedAt, UpdatedAt: now,
	}
	state.Normalize()
	if err := session.UpdateShare(ctx, store, sess.ID, state); err != nil {
		return fmt.Errorf("share created, but saving share state failed: %w", err)
	}

	return a.writeShareOutput(cmd, capabilities.Provider.Name, requestedVisibility, ShareOutput{
		Provider: result.Provider, ID: result.ID, URL: result.URL, SourceURL: result.SourceURL,
		Visibility: result.Visibility, Ready: result.Ready, Scope: session.ShareScopeSession, Updated: willUpdate,
	})
}

func (a App) prepareShareProvider(ctx context.Context, cmd *cli.Command, cfg config.ShareConfig, previous *session.ShareState, requested sharepkg.Visibility) (sharepkg.Publisher, sharepkg.Capabilities, sharepkg.Visibility, error) {
	publisher, err := a.newSharePublisher()(cfg)
	if err != nil {
		return nil, sharepkg.Capabilities{}, "", err
	}
	capabilities, err := publisher.Capabilities(ctx)
	if err != nil {
		return nil, sharepkg.Capabilities{}, "", err
	}
	if err := sharepkg.ValidateCapabilities(capabilities); err != nil {
		return nil, sharepkg.Capabilities{}, "", sharepkg.NewError(sharepkg.ErrorProtocol, "sharing provider returned invalid capabilities")
	}
	visibility := requested
	if visibility == "" {
		visibility = capabilities.DefaultVisibility
		previous.Normalize()
		if isSessionShareFor(previous, capabilities.Provider.ID) && sharepkg.ValidVisibility(sharepkg.Visibility(previous.Visibility)) {
			visibility = sharepkg.Visibility(previous.Visibility)
		}
	}
	if !capabilities.SupportsVisibility(visibility) {
		return nil, sharepkg.Capabilities{}, "", sharepkg.NewError(sharepkg.ErrorUnsupportedVisibility, fmt.Sprintf("%s visibility is not supported by %s", visibility, capabilities.Provider.Name))
	}
	if !a.ShareJSON {
		for _, note := range capabilities.Notes {
			fmt.Fprintf(cmd.OutOrStdout(), "Note: %s\n", note)
		}
		if capabilities.Provider.Help != "" {
			fmt.Fprintf(cmd.OutOrStdout(), "Help: %s\n", capabilities.Provider.Help)
		}
	}
	return publisher, capabilities, visibility, nil
}

func isSessionShareFor(state *session.ShareState, provider sharepkg.ProviderID) bool {
	return state != nil && state.Provider == string(provider) && state.Scope == session.ShareScopeSession
}

func (a App) writeShareOutput(cmd *cli.Command, providerName string, requestedVisibility sharepkg.Visibility, output ShareOutput) error {
	if a.ShareJSON {
		encoder := json.NewEncoder(cmd.OutOrStdout())
		encoder.SetIndent("", "  ")
		return encoder.Encode(output)
	}
	action := "Created share"
	if output.Updated {
		action = "Updated share"
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s with %s\n%s\n", action, providerName, output.URL)
	if output.SourceURL != "" {
		fmt.Fprintf(cmd.OutOrStdout(), "Source: %s\n", output.SourceURL)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Visibility: %s\n", output.Visibility)
	if output.Updated && requestedVisibility != "" && requestedVisibility != output.Visibility {
		fmt.Fprintf(cmd.OutOrStdout(), "Visibility unchanged: the provider kept this share %s instead of %s.\n", output.Visibility, requestedVisibility)
	}
	if !output.Ready {
		fmt.Fprintln(cmd.OutOrStdout(), "The share was created, but anonymous readiness could not be confirmed yet.")
	}
	return nil
}

func ShareExportOptions(cfg *config.Config, sess *session.Session, includeRaw bool) (export.Options, error) {
	reasoningCfg := config.DefaultReasoningConfig()
	if cfg != nil {
		reasoningCfg = cfg.ResolveReasoning(sessionExportReasoningSurface(sess))
	}
	opts := export.Options{IncludeReasoningSummaries: internalreasoning.ExportSummaries(reasoningCfg)}
	if !includeRaw {
		return opts, nil
	}
	opts.IncludeReasoningSummaries = true
	switch {
	case !reasoningCfg.Raw:
		return export.Options{}, fmt.Errorf("raw reasoning sharing is disabled; set reasoning.raw=true or TERM_LLM_SHOW_RAW_REASONING=1")
	case !internalreasoning.SourceAllowsRaw(reasoningCfg):
		return export.Options{}, fmt.Errorf("raw reasoning sharing is disabled by reasoning.source; set reasoning.source=all")
	default:
		opts.IncludeRawReasoning = true
	}
	return opts, nil
}

func reportAudioOmissions(cmd *cli.Command, result export.Result) {
	if result.AudioOmitted > 0 {
		fmt.Fprintf(cmd.ErrOrStderr(), "Note: %d audio recording(s) omitted (unavailable, invalid, or over the 2 MiB audio export budget).\n", result.AudioOmitted)
	}
}

func (a App) shareExclusions(previous *session.ShareState, update bool) (bool, bool, error) {
	excludeTools, excludeImages := a.ShareNoTools, a.ShareNoImages
	if !update {
		return excludeTools, excludeImages, nil
	}
	// An existing URL must not gain previously excluded recordings. The
	// persisted bit detects content; it never grants consent for an update.
	if a.ShareIncludeAudio && !previous.IncludedAudio {
		return false, false, fmt.Errorf("cannot add audio recordings to an existing share that had no audio; use --new --include-audio to avoid widening an already-distributed URL")
	}
	// Updates keep earlier exclusions so the same URL is never widened.
	return excludeTools || previous.ExcludeTools, excludeImages || previous.ExcludeImages, nil
}

func reportRemovedShareAudio(cmd *cli.Command, previous *session.ShareState, updated bool, result export.Result) {
	if updated && previous.IncludedAudio && result.AudioEmbedded == 0 {
		fmt.Fprintln(cmd.ErrOrStderr(), "Note: audio recordings were removed from the existing share; consent is never inherited from an earlier share.")
	}
}
