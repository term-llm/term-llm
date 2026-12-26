package live

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
	"github.com/term-llm/term-llm/internal/providerhttp"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

const chatGPTCallTimeout = 30 * time.Second

// ChatGPTProvider runs gpt-live over the ChatGPT backend using the stored
// OAuth session. The browser owns the media path; this side owns auth, the
// control channel, and delegation.
type ChatGPTProvider struct {
	cfg    config.LiveConfig
	auth   AuthFunc
	ready  func(ctx context.Context) error
	client *http.Client
	dialer *websocket.Dialer
}

// NewChatGPTProvider builds the ChatGPT live provider. A nil auth uses the
// stored OAuth credentials; a nil client uses a default with a call timeout.
func NewChatGPTProvider(cfg config.LiveConfig, auth AuthFunc, client *http.Client) *ChatGPTProvider {
	ready := func(ctx context.Context) error {
		_, err := auth(ctx, false)
		return err
	}
	if auth == nil {
		auth = func(ctx context.Context, refresh bool) (Auth, error) {
			return chatGPTAuthForEndpoint(ctx, refresh, cfg.ChatGPT.CallBaseURL)
		}
		// Capability checks run on every UI bootstrap, so readiness only looks
		// for stored credentials; refreshing is left to session start.
		ready = func(context.Context) error {
			_, err := credentials.GetChatGPTCredentialsForEndpoint(cfg.ChatGPT.CallBaseURL)
			return err
		}
	}
	if client == nil {
		client = &http.Client{Timeout: chatGPTCallTimeout}
	}
	return &ChatGPTProvider{cfg: cfg, auth: auth, ready: ready, client: client}
}

// Name reports the provider name.
func (p *ChatGPTProvider) Name() string { return config.LiveProviderChatGPT }

// Ready reports whether a live session could be started right now.
func (p *ChatGPTProvider) Ready(ctx context.Context) error { return p.ready(ctx) }

// Start creates the call and joins the control channel.
func (p *ChatGPTProvider) Start(ctx context.Context, offerSDP string, opts SessionOptions) (Session, error) {
	if strings.TrimSpace(offerSDP) == "" {
		return nil, errors.New("live: empty sdp offer")
	}
	resolved := *p
	callBase, err := config.ResolveBaseURL("live.chatgpt.call_base_url", p.cfg.ChatGPT.CallBaseURL, config.DefaultLiveChatGPTCallBaseURL)
	if err != nil {
		return nil, err
	}
	sideBase, err := resolveLiveEndpoint("live.chatgpt.sideband_base_url", p.cfg.ChatGPT.SidebandBaseURL, config.DefaultLiveChatGPTSidebandBaseURL)
	if err != nil {
		return nil, err
	}
	callHeaders, sideHeaders, err := chatGPTLiveHeaders(p.cfg.ChatGPT.Headers, callBase, sideBase)
	if err != nil {
		return nil, err
	}
	resolved.cfg.ChatGPT.CallBaseURL = callBase
	resolved.cfg.ChatGPT.SidebandBaseURL = sideBase
	p = &resolved
	sessionJSON, err := SessionJSON(p.cfg, opts)
	if err != nil {
		return nil, err
	}
	request := CallRequest{SDP: offerSDP, Session: sessionJSON}

	auth, err := p.auth(ctx, false)
	if err != nil {
		return nil, err
	}
	call, err := createChatGPTCall(ctx, p.client, p.callBaseURL(), auth, callHeaders, opts.SessionID, request)
	if errors.Is(err, ErrUnauthorized) {
		refreshed, refreshErr := p.auth(ctx, true)
		if refreshErr != nil {
			return nil, fmt.Errorf("%w (refresh failed: %v)", err, refreshErr)
		}
		call, err = createChatGPTCall(ctx, p.client, p.callBaseURL(), refreshed, callHeaders, opts.SessionID, request)
	}
	if err != nil {
		return nil, err
	}

	channel, err := dialSideband(ctx, sidebandConfig{
		BaseURL:   p.sidebandBaseURL(),
		CallID:    call.CallID,
		SessionID: opts.SessionID,
		Auth:      p.auth,
		Headers:   sideHeaders,
		Dialer:    p.dialer,
	})
	if err != nil {
		return nil, err
	}
	return &chatGPTSession{
		handoverPhrase: p.cfg.ChatGPT.HandoverPhrase,
		answerSDP:      call.AnswerSDP,
		channel:        channel,
		initialVoice:   ConfigCapabilities(p.cfg).Voice,
	}, nil
}

// The built-in call/sideband roots are explicitly paired. For custom
// connections, only roots configured for that connection receive extras:
// overriding one half does not send its headers to the untouched default.
func chatGPTLiveHeaders(raw map[string]string, callBase, sideBase string) (call, side map[string]string, err error) {
	callDefault := providerhttp.SameRoot(callBase, config.DefaultLiveChatGPTCallBaseURL)
	// Compare the actual handshake destination so an explicit wss:// URL
	// or a trailing /live does not turn the built-in sideband into a custom root.
	const comparisonCall = "rtc_scope"
	sideEndpoint, err := sidebandURL(sideBase, comparisonCall)
	if err != nil {
		return nil, nil, err
	}
	defaultSideEndpoint, _ := sidebandURL(config.DefaultLiveChatGPTSidebandBaseURL, comparisonCall)
	sideDefault := providerhttp.SameRoot(sideEndpoint, defaultSideEndpoint)
	callEndpoint, err := callURL(callBase)
	if err != nil {
		return nil, nil, err
	}
	_, callDelegated := proxyclient.Lookup(callEndpoint)
	_, sideDelegated := proxyclient.Lookup(sideEndpoint)
	useCall := !callDelegated && (!callDefault || sideDefault)
	useSide := !sideDelegated && (!sideDefault || callDefault)
	if !useCall && !useSide {
		return nil, nil, nil
	}
	headers, err := resolveLiveHeaders(raw, config.ProviderTypeChatGPT, "User-Agent", "Origin")
	if err != nil {
		return nil, nil, fmt.Errorf("live.chatgpt.%w", err)
	}
	if useCall {
		call = headers
	}
	if useSide {
		side = headers
	}
	return call, side, nil
}

func (p *ChatGPTProvider) callBaseURL() string {
	if base := strings.TrimSpace(p.cfg.ChatGPT.CallBaseURL); base != "" {
		return base
	}
	return config.DefaultLiveChatGPTCallBaseURL
}

func (p *ChatGPTProvider) sidebandBaseURL() string {
	if base := strings.TrimSpace(p.cfg.ChatGPT.SidebandBaseURL); base != "" {
		return base
	}
	return config.DefaultLiveChatGPTSidebandBaseURL
}

func chatGPTAuthForEndpoint(_ context.Context, refresh bool, endpoint string) (Auth, error) {
	creds, err := credentials.GetChatGPTCredentialsForEndpoint(endpoint)
	if err != nil {
		return Auth{}, err
	}
	if refresh || creds.IsExpired() {
		if err := credentials.RefreshChatGPTCredentials(creds); err != nil {
			return Auth{}, fmt.Errorf("refresh ChatGPT session: %w", err)
		}
	}
	return Auth{
		AccessToken: creds.AccessToken,
		AccountID:   creds.AccountID,
		Headers:     responsesproviders.ChatGPTRequestHeaders(creds),
	}, nil
}

type chatGPTSession struct {
	handoverPhrase string
	initialVoice   string
	answerSDP      string
	channel        *sideband
}

func (s *chatGPTSession) AnswerSDP() string { return s.answerSDP }

func (s *chatGPTSession) Events() <-chan Event { return s.channel.Events() }

func (s *chatGPTSession) AppendDelegation(ctx context.Context, delegationID string, chunk DelegationChunk) error {
	host := IsSpeechHandover(delegationID)
	// Session-scoped context is also used for typed input. Label the answer
	// before chunking to preserve the wire limit and distinguish it from speech.
	if host && chunk.Channel == ChannelSpeakable && !chunk.Progress {
		chunk.Text = "[BACKEND] " + chunk.Text
	}
	for _, part := range ChunkText(chunk.Text, MaxAppendBytes) {
		frame := DelegationContextAppend(delegationID, chunk.Channel, part)
		if host {
			frame = SessionContextAppend(chunk.Channel, part)
		}
		if err := s.channel.Send(ctx, frame); err != nil {
			return err
		}
	}
	return nil
}

func (s *chatGPTSession) AppendText(ctx context.Context, text string) error {
	for _, part := range ChunkText(text, MaxAppendBytes) {
		if err := s.channel.Send(ctx, SessionContextAppend(ChannelSpeakable, part)); err != nil {
			return err
		}
	}
	return nil
}

func (s *chatGPTSession) CurrentVoice() string {
	s.channel.voiceMu.Lock()
	defer s.channel.voiceMu.Unlock()
	if s.channel.currentVoice != "" {
		return s.channel.currentVoice
	}
	return s.initialVoice
}

// SetVoice updates only the session's audio output voice and returns after the
// provider acknowledges that exact voice in session.updated.
func (s *chatGPTSession) SetVoice(ctx context.Context, voice string) error {
	voice = strings.TrimSpace(voice)
	if voice == "" {
		return errors.New("live: voice must not be empty")
	}
	if err := (config.LiveChatGPTConfig{Voice: voice}).ValidateVoice(); err != nil {
		return err
	}
	payload, err := voiceUpdateJSON(voice)
	if err != nil {
		return err
	}
	return s.channel.updateVoice(ctx, voice, SessionUpdate(payload))
}

var _ VoiceSession = (*chatGPTSession)(nil)

func (s *chatGPTSession) Close(ctx context.Context) error {
	sendErr := s.channel.Send(ctx, SessionClose())
	s.channel.Close()
	if sendErr != nil && !errors.Is(sendErr, errSidebandEnded) {
		return sendErr
	}
	return nil
}
