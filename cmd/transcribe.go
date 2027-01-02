package cmd

import (
	"github.com/term-llm/term-llm/internal/app/transcribe"
	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/signal"
)

var transcribeOptions transcribe.Options

var transcribeCmd = &cli.Command{
	Use:   "transcribe <file>",
	Short: "Transcribe an audio file to text",
	Args:  cli.ExactArgs(1),
	RunE:  runTranscribe,
}

func init() {
	transcribeCmd.Flags().StringVar(&transcribeOptions.Language, "language", "", "Language hint for transcription (e.g. \"en\", \"ja\")")
	transcribeCmd.Flags().StringVar(&transcribeOptions.Model, "model", "", "Transcription model override (a model file for whisper-cli)")
	transcribeCmd.Flags().BoolVar(&transcribeOptions.Timestamps, "timestamps", false, "Request timestamp metadata where supported (ElevenLabs emits JSON with word timestamps, whisper-cli one line per segment)")
	transcribeCmd.Flags().BoolVar(&transcribeOptions.Porcelain, "porcelain", false, "Output only the transcript text")
	transcribeCmd.Flags().StringVar(&transcribeOptions.Provider, "provider", "", `Transcription provider override: "openai", "chatgpt" (ChatGPT login, experimental), "mistral" (Voxtral), "venice", "elevenlabs", "local" (whisper.cpp server), "whisper-cli" (whisper.cpp program, no server). Defaults to transcription.provider in config, or "openai".`)
	_ = transcribeCmd.RegisterFlagCompletionFunc("provider", staticCompletion("openai", "chatgpt", "mistral", "venice", "elevenlabs", "local", "whisper-cli"))
	_ = transcribeCmd.RegisterFlagCompletionFunc("model", transcribeModelCompletion)

	rootCmd.AddCommand(transcribeCmd)
}

func transcribeModelCompletion(cmd *cli.Command, _ []string, _ string) ([]string, cli.ShellCompDirective) {
	switch completionProvider(cmd) {
	case "venice":
		return []string{"nvidia/parakeet-tdt-0.6b-v3", "openai/whisper-large-v3", "fal-ai/wizper", "elevenlabs/scribe-v2", "stt-xai-v1"}, cli.ShellCompDirectiveNoFileComp
	case "elevenlabs":
		return []string{"scribe_v2", "scribe_v1"}, cli.ShellCompDirectiveNoFileComp
	case "mistral":
		return []string{"voxtral-mini-latest", "voxtral-small-latest"}, cli.ShellCompDirectiveNoFileComp
	case "chatgpt":
		return nil, cli.ShellCompDirectiveNoFileComp
	case "whisper-cli":
		return nil, cli.ShellCompDirectiveDefault // A model file.
	default:
		return []string{"whisper-1", "gpt-4o-transcribe", "gpt-4o-mini-transcribe"}, cli.ShellCompDirectiveNoFileComp
	}
}

func runTranscribe(cmd *cli.Command, args []string) error {
	ctx, stop := signal.NotifyContext()
	defer stop()

	cfg, err := loadConfigWithSetup()
	if err != nil {
		return err
	}
	return transcribe.Run(ctx, cfg, transcribeOptions, args[0], cmd.OutOrStdout(), cmd.ErrOrStderr())
}
