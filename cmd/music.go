package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/music"
	"github.com/term-llm/term-llm/internal/signal"
)

var (
	musicProvider                 string
	musicOutput                   string
	musicModel                    string
	musicFormat                   string
	musicDuration                 float64
	musicLyrics                   string
	musicLyricsFile               string
	musicLyricsOptimizer          bool
	musicVoice                    string
	musicLanguage                 string
	musicSpeed                    float64
	musicStreaming                bool
	musicDetailed                 bool
	musicCompositionPlanFile      string
	musicSectionsFile             string
	musicExtend                   string
	musicSeed                     string
	musicForceInstrumental        bool
	musicRespectSectionsDurations bool
	musicStoreForInpainting       bool
	musicSignWithC2PA             bool
	musicWithTimestamps           bool
	musicDeleteMediaOnCompletion  bool
	musicQuote                    bool
	musicPollInterval             time.Duration
	musicPollTimeout              time.Duration
	musicJSON                     bool
	musicDebug                    bool
)

var musicCmd = &cli.Command{
	Use:   "music <prompt>",
	Short: "Generate music or sound effects",
	Long: `Generate music, songs, or sound effects using Venice, ElevenLabs, Gemini Lyria, or ChatGPT Sound.

By default:
  - Saves to ~/Music/term-llm/
  - Uses Venice elevenlabs-sound-effects-v2 so short smoke clips are cheap and fast
  - Reads prompt text from stdin when no positional prompt is supplied

Examples:
  term-llm music "a one second clean synth blip" --duration 1
  term-llm music "upbeat chiptune victory sting" --provider venice --model mmaudio-v2-text-to-audio --duration 1
  term-llm music "polished instrumental funk loop" --provider elevenlabs --duration 3 --force-instrumental
  term-llm music "80s synth pop song" --model minimax-music-v25 --lyrics "Verse 1: Neon lights..." --duration 60
  term-llm music "dreamy piano and strings" -p gemini:lyria-3-clip-preview
  term-llm music "warm lo-fi rhodes loop" -p chatgpt --duration 8.5 --seed 42
  term-llm music "quote this first" --quote --duration 1
  echo "cinematic whoosh" | term-llm music -o - > whoosh.mp3
  term-llm music "machine readable" --json`,
	Args: cli.ArbitraryArgs,
	RunE: runMusic,
}

func init() {
	musicCmd.Flags().StringVarP(&musicProvider, "provider", "p", "", "Music provider or provider:model (venice, elevenlabs, gemini, chatgpt, or a Gemini/ChatGPT alias)")
	musicCmd.Flags().StringVarP(&musicOutput, "output", "o", "", "Custom output path, or - for stdout")
	musicCmd.Flags().StringVar(&musicModel, "model", "", "Music model to use")
	musicCmd.Flags().StringVar(&musicFormat, "format", "", "Output format (Venice: mp3, wav, flac; ElevenLabs: mp3_44100_128, wav_44100, etc.; Lyria: mp3, wav on lyria-3.5; ChatGPT: wav)")
	musicCmd.Flags().Float64Var(&musicDuration, "duration", 0, "Duration in seconds (ChatGPT: 0.1-180 in 0.1s steps; Venice model-specific; ElevenLabs: 3-600; Lyria Clip: 30)")
	musicCmd.Flags().StringVar(&musicLyrics, "lyrics", "", "Lyrics prompt/text for Lyria or lyric-capable Venice models")
	musicCmd.Flags().StringVar(&musicLyricsFile, "lyrics-file", "", "Read lyrics prompt/text from a file")
	musicCmd.Flags().BoolVar(&musicLyricsOptimizer, "lyrics-optimizer", false, "Venice: auto-generate lyrics from prompt where supported")
	musicCmd.Flags().StringVar(&musicVoice, "voice", "", "Voice for Venice voice-enabled models")
	musicCmd.Flags().StringVar(&musicLanguage, "language", "", "Language code for Venice models that support language_code")
	musicCmd.Flags().Float64Var(&musicSpeed, "speed", 0, "Speed multiplier for Venice models that support speed")
	musicCmd.Flags().BoolVar(&musicStreaming, "streaming", false, "ElevenLabs: use streaming music endpoint")
	musicCmd.Flags().BoolVar(&musicDetailed, "detailed", false, "ElevenLabs: use detailed endpoint and keep metadata when returned")
	musicCmd.Flags().StringVar(&musicCompositionPlanFile, "composition-plan-file", "", "ElevenLabs: JSON composition plan file; cannot be combined with prompt-only seed")
	musicCmd.Flags().StringVar(&musicSectionsFile, "sections-file", "", "ChatGPT: JSON file of timed section events")
	musicCmd.Flags().StringVar(&musicExtend, "extend", "", "ChatGPT (direct): paired .dat continuation file to extend")
	musicCmd.Flags().StringVar(&musicSeed, "seed", "", "Seed for variations (ElevenLabs: 0..2147483647; ChatGPT: 0..9007199254740991; not guaranteed identical)")
	musicCmd.Flags().BoolVar(&musicForceInstrumental, "force-instrumental", false, "Force instrumental generation where supported")
	musicCmd.Flags().BoolVar(&musicRespectSectionsDurations, "respect-sections-durations", true, "ElevenLabs composition-plan mode: strictly respect section durations")
	musicCmd.Flags().BoolVar(&musicStoreForInpainting, "store-for-inpainting", false, "ElevenLabs enterprise: store generated song for inpainting")
	musicCmd.Flags().BoolVar(&musicSignWithC2PA, "sign-with-c2pa", false, "ElevenLabs: sign generated mp3 with C2PA")
	musicCmd.Flags().BoolVar(&musicWithTimestamps, "with-timestamps", false, "ElevenLabs detailed endpoint: include word timestamps")
	musicCmd.Flags().BoolVar(&musicDeleteMediaOnCompletion, "delete-media-on-completion", true, "Venice: delete queued provider-side media after retrieval")
	musicCmd.Flags().BoolVar(&musicQuote, "quote", false, "Venice: return price quote instead of queueing generation")
	musicCmd.Flags().DurationVar(&musicPollInterval, "poll-interval", 2*time.Second, "Async poll interval (Venice, ChatGPT)")
	musicCmd.Flags().DurationVar(&musicPollTimeout, "poll-timeout", 10*time.Minute, "Async poll timeout (Venice, ChatGPT)")
	musicCmd.Flags().BoolVar(&musicJSON, "json", false, "Emit machine-readable JSON to stdout")
	musicCmd.Flags().BoolVarP(&musicDebug, "debug", "d", false, "Show debug information")
	_ = musicCmd.RegisterFlagCompletionFunc("provider", musicProviderCompletion)
	_ = musicCmd.RegisterFlagCompletionFunc("model", musicModelCompletion)
	_ = musicCmd.RegisterFlagCompletionFunc("format", musicFormatCompletion)
	_ = musicCmd.RegisterFlagCompletionFunc("voice", staticCompletion(music.VeniceVoices...))

	rootCmd.AddCommand(musicCmd)
}

func runMusic(cmd *cli.Command, args []string) error {
	prompt, err := resolveMusicPrompt(cmd, args)
	if err != nil {
		return err
	}
	lyrics, err := resolveMusicLyrics()
	if err != nil {
		return err
	}
	plan, err := readOptionalFile(musicCompositionPlanFile)
	if err != nil {
		return err
	}

	cfg, err := loadConfigWithSetup()
	if err != nil {
		return err
	}
	initThemeFromConfig(cfg)

	providerName, inlineModel := config.ParseProviderModel(firstNonEmpty(musicProvider, cfg.Music.Provider, config.DefaultMusicProvider))
	if math.IsNaN(musicDuration) || math.IsInf(musicDuration, 0) || musicDuration < 0 {
		return fmt.Errorf("--duration must be a non-negative finite number")
	}
	isChatGPT := music.IsChatGPTProvider(cfg, providerName)
	var sections []byte
	var extendPath string
	var durationSeconds int
	pollInterval := musicPollInterval
	if isChatGPT {
		sections, err = readBoundedOptionalFile(musicSectionsFile, 256<<10)
		if err != nil {
			return err
		}
		if strings.TrimSpace(musicExtend) != "" {
			extendPath = expandOutputPath(musicExtend)
		}
		if !cmd.Flags().Changed("poll-interval") {
			pollInterval = 0
		}
	} else {
		if strings.TrimSpace(musicSectionsFile) != "" {
			return fmt.Errorf("--sections-file is only supported by ChatGPT Sound")
		}
		if strings.TrimSpace(musicExtend) != "" {
			return fmt.Errorf("--extend is only supported by ChatGPT Sound")
		}
		if musicDuration != math.Trunc(musicDuration) {
			return fmt.Errorf("--duration must be an integer number of seconds for %s", providerName)
		}
		durationSeconds = int(musicDuration)
	}
	req := music.Request{
		Model:                       firstNonEmpty(musicModel, inlineModel),
		Prompt:                      prompt,
		CompositionPlan:             plan,
		Sections:                    sections,
		ExtendPath:                  extendPath,
		IncludeContinuation:         musicOutput != "-",
		Format:                      musicFormat,
		DurationSeconds:             durationSeconds,
		Duration:                    musicDuration,
		DurationSet:                 cmd.Flags().Changed("duration"),
		LyricsPrompt:                lyrics,
		LyricsOptimizer:             musicLyricsOptimizer,
		LyricsOptimizerSet:          cmd.Flags().Changed("lyrics-optimizer"),
		Voice:                       musicVoice,
		LanguageCode:                musicLanguage,
		Speed:                       musicSpeed,
		Streaming:                   musicStreaming,
		Detailed:                    musicDetailed,
		Seed:                        musicSeed,
		ForceInstrumental:           musicForceInstrumental,
		ForceInstrumentalSet:        cmd.Flags().Changed("force-instrumental"),
		RespectSectionsDurations:    musicRespectSectionsDurations,
		RespectSectionsDurationsSet: cmd.Flags().Changed("respect-sections-durations"),
		StoreForInpainting:          musicStoreForInpainting,
		SignWithC2PA:                musicSignWithC2PA,
		WithTimestamps:              musicWithTimestamps,
		DeleteMediaOnCompletion:     musicDeleteMediaOnCompletion,
		QuoteOnly:                   musicQuote,
		PollInterval:                pollInterval,
		PollTimeout:                 musicPollTimeout,
		Debug:                       musicDebug,
		DebugRaw:                    debugRaw,
	}

	switch providerName {
	case "venice":
		return runVeniceMusic(cmd, cfg, req)
	case "elevenlabs":
		return runElevenLabsMusic(cmd, cfg, req)
	default:
		if isChatGPT {
			return runChatGPTMusic(cmd, cfg, providerName, req)
		}
		if !music.IsGeminiProvider(cfg, providerName) {
			return fmt.Errorf("unsupported music provider %q (choose venice, elevenlabs, gemini, chatgpt, or a configured Gemini/ChatGPT alias)", providerName)
		}
		return runGeminiMusic(cmd, cfg, providerName, req)
	}
}

func runVeniceMusic(cmd *cli.Command, cfg *config.Config, req music.Request) error {
	apiKey, err := config.ResolveFirstCredential(cfg.Music.VeniceKey(), cfg.Audio.VeniceKey(), cfg.Image.VeniceKey())
	if err != nil {
		return fmt.Errorf("venice music credentials: %w", err)
	}
	if apiKey == "" {
		return fmt.Errorf("VENICE_API_KEY not configured. Set environment variable or add to music.venice.api_key in config")
	}
	req.Model = firstNonEmpty(req.Model, cfg.Music.Venice.Model, config.DefaultMusicVeniceModel)
	if req.Format == "" {
		req.Format = firstNonEmpty(cfg.Music.Venice.Format, music.VeniceDefaultFormatForModel(req.Model))
	}
	ctx, stop := signal.NotifyContext()
	defer stop()
	provider, err := music.NewConfiguredVeniceProvider(cfg, apiKey)
	if err != nil {
		return fmt.Errorf("venice music base_url: %w", err)
	}
	result, err := provider.Generate(ctx, req)
	if err != nil {
		return fmt.Errorf("music generation failed: %w", err)
	}
	return writeMusicResult(cmd, cfg.Music.OutputDir, "venice", req.Prompt, req.Model, req.Format, result, false)
}

func runElevenLabsMusic(cmd *cli.Command, cfg *config.Config, req music.Request) error {
	apiKey, err := config.ResolveFirstCredential(cfg.Music.ElevenLabsKey(), cfg.Audio.ElevenLabsKey())
	if err != nil {
		return fmt.Errorf("elevenlabs music credentials: %w", err)
	}
	if apiKey == "" {
		elevenLabsProvider, err := cfg.GetResolvedProviderConfig("elevenlabs")
		if err != nil {
			return fmt.Errorf("elevenlabs provider: %w", err)
		}
		if elevenLabsProvider != nil {
			apiKey = strings.TrimSpace(elevenLabsProvider.ResolvedAPIKey)
		}
	}
	if apiKey == "" {
		return fmt.Errorf("ELEVENLABS_API_KEY not configured. Set environment variable or add to music.elevenlabs.api_key in config")
	}
	req.Model = firstNonEmpty(req.Model, cfg.Music.ElevenLabs.Model, config.DefaultMusicElevenLabsModel)
	if req.Format == "" {
		req.Format = firstNonEmpty(cfg.Music.ElevenLabs.Format, config.DefaultMusicElevenLabsFormat)
	}
	ctx, stop := signal.NotifyContext()
	defer stop()
	provider, err := music.NewConfiguredElevenLabsProvider(cfg, apiKey)
	if err != nil {
		return fmt.Errorf("elevenlabs music base_url: %w", err)
	}
	result, err := provider.Generate(ctx, req)
	if err != nil {
		return fmt.Errorf("music generation failed: %w", err)
	}
	return writeMusicResult(cmd, cfg.Music.OutputDir, "elevenlabs", req.Prompt, req.Model, req.Format, result, false)
}

func runGeminiMusic(cmd *cli.Command, cfg *config.Config, name string, req music.Request) error {
	req.Model = music.GeminiModel(cfg, name, req.Model)
	if err := llm.CheckProviderModelAllowed(cfg, name, req.Model); err != nil {
		return err
	}
	provider, err := music.NewConfiguredGeminiProvider(cfg, name)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext()
	defer stop()
	result, err := provider.Generate(ctx, req)
	if err != nil {
		return fmt.Errorf("music generation failed: %w", err)
	}
	return writeMusicResult(cmd, cfg.Music.OutputDir, name, req.Prompt, req.Model, req.Format, result, false)
}

func runChatGPTMusic(cmd *cli.Command, cfg *config.Config, name string, req music.Request) error {
	if strings.TrimSpace(req.Model) != "" {
		return fmt.Errorf("ChatGPT Sound uses a fixed Sound connector and does not accept --model")
	}
	outPath := strings.TrimSpace(musicOutput)
	if outPath != "" && outPath != "-" {
		outPath = expandOutputPath(outPath)
	}
	if err := music.ValidateChatGPTOutputTarget(outPath, req.ExtendPath); err != nil {
		return err
	}
	req.Format = firstNonEmpty(req.Format, "wav")
	provider, err := music.NewConfiguredChatGPTProvider(cfg, name)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext()
	defer stop()
	result, err := provider.Generate(ctx, req)
	if err != nil {
		return fmt.Errorf("music generation failed: %w", err)
	}
	return writeMusicResult(cmd, cfg.Music.OutputDir, name, req.Prompt, "", req.Format, result, true)
}

func resolveMusicPrompt(cmd *cli.Command, args []string) (string, error) {
	if len(args) > 0 {
		text := strings.TrimSpace(strings.Join(args, " "))
		if text == "" {
			return "", fmt.Errorf("prompt is required")
		}
		return text, nil
	}
	stat, err := os.Stdin.Stat()
	if err == nil && (stat.Mode()&os.ModeCharDevice) == 0 {
		data, err := io.ReadAll(cmd.InOrStdin())
		if err != nil {
			return "", fmt.Errorf("read stdin: %w", err)
		}
		text := strings.TrimSpace(string(data))
		if text != "" {
			return text, nil
		}
	}
	if strings.TrimSpace(musicCompositionPlanFile) != "" {
		return "", nil
	}
	return "", fmt.Errorf("prompt is required")
}

func resolveMusicLyrics() (string, error) {
	if strings.TrimSpace(musicLyricsFile) == "" {
		return musicLyrics, nil
	}
	if strings.TrimSpace(musicLyrics) != "" {
		return "", fmt.Errorf("use either --lyrics or --lyrics-file, not both")
	}
	data, err := os.ReadFile(expandOutputPath(musicLyricsFile))
	if err != nil {
		return "", fmt.Errorf("read lyrics file: %w", err)
	}
	return string(data), nil
}

func readOptionalFile(path string) ([]byte, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	data, err := os.ReadFile(expandOutputPath(path))
	if err != nil {
		return nil, fmt.Errorf("read file %s: %w", path, err)
	}
	return data, nil
}

func readBoundedOptionalFile(path string, maxBytes int64) ([]byte, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	expanded := expandOutputPath(path)
	f, err := os.Open(expanded)
	if err != nil {
		return nil, fmt.Errorf("read file %s: %w", path, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read file %s: %w", path, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %s exceeds %d byte limit", path, maxBytes)
	}
	return data, nil
}

func writeMusicResult(cmd *cli.Command, outputDir, providerName, prompt, model, format string, result *music.Result, checkContinuation bool) error {
	if result.Quote != nil {
		if musicJSON {
			return emitMusicJSON(cmd, musicJSONResult{Provider: providerName, Prompt: prompt, Model: model, Format: format, Quote: result.Quote})
		}
		fmt.Fprintf(cmd.OutOrStdout(), "$%.4f\n", *result.Quote)
		return nil
	}
	if musicOutput == "-" {
		_, err := cmd.OutOrStdout().Write(result.Data)
		return err
	}
	outputPath, err := saveMusicOutput(outputDir, prompt, musicOutput, result.Format, result.Data)
	if err != nil {
		return err
	}
	saveContinuationBesideOutput(cmd, outputPath, checkContinuation, result)
	if !musicJSON {
		fmt.Fprintf(cmd.ErrOrStderr(), "Saved to: %s\n", outputPath)
	}
	return emitMusicJSON(cmd, musicJSONResult{Provider: providerName, Prompt: prompt, Model: model, Format: result.Format, Output: &musicJSONOutput{Path: outputPath, MimeType: result.MimeType, Bytes: len(result.Data)}, Metadata: result.Metadata})
}

func saveContinuationBesideOutput(cmd *cli.Command, outputPath string, checkContinuation bool, result *music.Result) {
	if !checkContinuation && len(result.ContinuationData) == 0 && result.ContinuationWarning == "" {
		return
	}
	contPath := music.ContinuationPathForOutput(outputPath)
	if len(result.ContinuationData) > 0 {
		if err := music.WriteContinuationExclusive(contPath, result.ContinuationData); err != nil {
			if os.IsExist(err) {
				fmt.Fprintln(cmd.ErrOrStderr(), "Warning: paired continuation not saved because a .dat file already exists beside the output WAV; existing file was left untouched and does not match this clip.")
			} else {
				fmt.Fprintln(cmd.ErrOrStderr(), "Warning: WAV saved, but paired continuation file could not be written.")
			}
		}
		return
	}
	if result.ContinuationWarning != "" {
		fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s\n", result.ContinuationWarning)
	}
	if _, err := os.Lstat(contPath); err == nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "Warning: an existing .dat file beside the output WAV was not updated and does not match this clip.")
	}
}

func saveMusicOutput(outputDir, prompt, outputPath, format string, data []byte) (string, error) {
	if strings.TrimSpace(outputPath) == "" {
		return music.Save(data, outputDir, prompt, format)
	}
	path := expandOutputPath(outputPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("create output directory: %w", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", fmt.Errorf("write music: %w", err)
	}
	return path, nil
}

type musicJSONResult struct {
	Provider string           `json:"provider"`
	Prompt   string           `json:"prompt"`
	Model    string           `json:"model,omitempty"`
	Format   string           `json:"format"`
	Quote    *float64         `json:"quote,omitempty"`
	Output   *musicJSONOutput `json:"output,omitempty"`
	Metadata json.RawMessage  `json:"metadata,omitempty"`
}

type musicJSONOutput struct {
	Path     string `json:"path"`
	MimeType string `json:"mime_type"`
	Bytes    int    `json:"bytes"`
}

func emitMusicJSON(cmd *cli.Command, result musicJSONResult) error {
	if !musicJSON {
		return nil
	}
	encoder := json.NewEncoder(cmd.OutOrStdout())
	encoder.SetIndent("", "  ")
	return encoder.Encode(result)
}

func musicProviderCompletion(_ *cli.Command, _ []string, prefix string) ([]string, cli.ShellCompDirective) {
	cfg, _ := config.LoadWithoutCredentials()
	name, modelPrefix := config.ParseProviderModel(prefix)
	if strings.Contains(prefix, ":") {
		var models []string
		for _, model := range musicModels(cfg, name) {
			if strings.HasPrefix(model, modelPrefix) {
				models = append(models, name+":"+model)
			}
		}
		return models, cli.ShellCompDirectiveNoFileComp
	}
	names := []string{"chatgpt", "elevenlabs", "gemini", "venice"}
	if cfg != nil {
		for alias := range cfg.Providers {
			if alias != "chatgpt" && alias != "gemini" && alias != "venice" && alias != "elevenlabs" && (music.IsGeminiProvider(cfg, alias) || music.IsChatGPTProvider(cfg, alias)) && !cfg.ProviderDisabled(alias) {
				names = append(names, alias)
			}
		}
	}
	sort.Strings(names)
	return names, cli.ShellCompDirectiveNoFileComp
}

func musicModels(cfg *config.Config, name string) []string {
	switch {
	case name == "elevenlabs":
		return music.ElevenLabsModels
	case music.IsGeminiProvider(cfg, name):
		return music.GeminiModels
	case name == "venice":
		return music.VeniceModels
	default:
		return nil
	}
}

func musicCompletionSelection(cmd *cli.Command) (*config.Config, string, string) {
	cfg, _ := config.LoadWithoutCredentials()
	provider, _ := cmd.Flags().GetString("provider")
	if cfg != nil {
		provider = firstNonEmpty(provider, cfg.Music.Provider)
	}
	name, inlineModel := config.ParseProviderModel(firstNonEmpty(provider, config.DefaultMusicProvider))
	model, _ := cmd.Flags().GetString("model")
	return cfg, name, firstNonEmpty(model, inlineModel)
}

func musicModelCompletion(cmd *cli.Command, _ []string, _ string) ([]string, cli.ShellCompDirective) {
	cfg, name, _ := musicCompletionSelection(cmd)
	return musicModels(cfg, name), cli.ShellCompDirectiveNoFileComp
}

func musicFormatCompletion(cmd *cli.Command, _ []string, _ string) ([]string, cli.ShellCompDirective) {
	cfg, name, model := musicCompletionSelection(cmd)
	var formats []string
	switch {
	case name == "elevenlabs":
		formats = music.ElevenLabsFormats
	case music.IsChatGPTProvider(cfg, name):
		formats = music.ChatGPTFormats
	case music.IsGeminiProvider(cfg, name):
		formats = music.GeminiFormats(music.GeminiModel(cfg, name, model))
	case name == "venice":
		formats = music.VeniceFormats
	}
	return formats, cli.ShellCompDirectiveNoFileComp
}
