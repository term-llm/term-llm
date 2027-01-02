package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/cli"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestResolveAudioTextFromArgs(t *testing.T) {
	text, err := resolveAudioText(&cli.Command{}, []string{"hello", "world"})
	must.NoErr(t, err, "resolveAudioText")
	if text != "hello world" {
		t.Fatalf("text = %q, want hello world", text)
	}
}

func TestSaveAudioOutputCustomPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "clip.mp3")
	got, err := saveAudioOutput(dir, "hello", path, "mp3", []byte("audio-bytes"))
	must.NoErr(t, err, "saveAudioOutput")
	if got != path {
		t.Fatalf("path = %q, want %q", got, path)
	}
	data, err := os.ReadFile(path)
	must.NoErr(t, err, "read output")
	if string(data) != "audio-bytes" {
		t.Fatalf("data = %q, want audio-bytes", string(data))
	}
}

func TestEmitAudioJSON(t *testing.T) {
	oldJSON := audioJSON
	audioJSON = true
	defer func() { audioJSON = oldJSON }()

	var out bytes.Buffer
	cmd := &cli.Command{}
	cmd.SetOut(&out)

	must.NoErr(t, emitAudioJSON(cmd, audioJSONResult{
		Provider: "venice",
		Text:     "hello",
		Model:    "tts-kokoro",
		Voice:    "af_sky",
		Format:   "mp3",
		Output:   &audioJSONOutput{Path: "clip.mp3", MimeType: "audio/mpeg", Bytes: 5},
	}), "emitAudioJSON")
	var got map[string]any
	must.NoErr(t, json.Unmarshal(out.Bytes(), &got), "unmarshal")
	if got["provider"] != "venice" || got["voice"] != "af_sky" {
		t.Fatalf("unexpected json: %#v", got)
	}
}

func TestGeminiAudioJSONReportsSpeakerVoices(t *testing.T) {
	resetMediaFlags(t, audioCmd)
	must.NoErr(t, audioCmd.ParseFlags([]string{
		"--speaker1", " Joe ", "--voice1", " Kore ", "--speaker2", "Jane", "--voice2", "Puck",
		"--voice", "Aoede", "--json",
	}), "parse audio flags")
	var out bytes.Buffer
	audioCmd.SetOut(&out)

	type speakerVoice struct {
		Speaker string `json:"speaker"`
		Voice   string `json:"voice"`
	}
	var sent []speakerVoice
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	http.DefaultTransport = mediaDeadlineTransport(func(r *http.Request) (*http.Response, error) {
		var body struct {
			GenerationConfig struct {
				SpeechConfig struct {
					MultiSpeakerVoiceConfig struct {
						SpeakerVoiceConfigs []struct {
							Speaker     string
							VoiceConfig struct {
								PrebuiltVoiceConfig struct{ VoiceName string }
							}
						}
					}
				}
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, err
		}
		for _, speaker := range body.GenerationConfig.SpeechConfig.MultiSpeakerVoiceConfig.SpeakerVoiceConfigs {
			sent = append(sent, speakerVoice{speaker.Speaker, speaker.VoiceConfig.PrebuiltVoiceConfig.VoiceName})
		}
		const pcm = `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"audio/l16","data":"AQIDBA=="}}]}}]}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(pcm))}, nil
	})
	cfg := &config.Config{Audio: config.AudioConfig{
		OutputDir: t.TempDir(),
		Gemini:    config.AudioGeminiConfig{BaseURL: "https://audio.fixture.invalid", APIKey: "fixture", Format: "pcm"},
	}}
	must.NoErr(t, runGeminiAudio(audioCmd, cfg, "Joe: Hi. Jane: Hello.", nil, nil), "run Gemini audio")
	if want := []speakerVoice{{"Joe", "Kore"}, {"Jane", "Puck"}}; !slices.Equal(sent, want) {
		t.Fatalf("sent speakers = %v, want %v", sent, want)
	}

	var got struct {
		Voice    *string        `json:"voice"`
		Speakers []speakerVoice `json:"speakers"`
	}
	must.NoErr(t, json.Unmarshal(out.Bytes(), &got), "decode audio receipt")
	if got.Voice == nil || *got.Voice != "" || !slices.Equal(got.Speakers, sent) {
		t.Fatalf("receipt should keep an empty voice and report the sent speakers %v; got %s", sent, out.String())
	}
}
