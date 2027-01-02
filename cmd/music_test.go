package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/cli"
	"github.com/term-llm/term-llm/internal/music"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestMusicGeminiAccountAlias(t *testing.T) {
	var gotModel, gotInput string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/paid/v1beta/interactions" || r.Header.Get("x-goog-api-key") != "test-paid-key" {
			t.Error("Lyria request did not use the configured alias endpoint and key")
		}
		var body struct{ Model, Input string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		gotModel, gotInput = body.Model, body.Input
		fmt.Fprint(w, `{"status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"Lyrics"},{"type":"audio","data":"SUQz","mime_type":"audio/mpeg"}]}]}`)
	}))
	defer srv.Close()
	writeMusicGeminiConfig(t, srv.URL)

	t.Run("provider:model with raw output", func(t *testing.T) {
		resetMediaFlags(t, musicCmd)
		out, stderr, err := runMediaCommand(t, musicCmd, "-p", "gemini-paid:lyria-3-clip-preview", "-o", "-", "piano riff")
		if err != nil || out != "ID3" || stderr != "" || gotModel != "lyria-3-clip-preview" || gotInput != "piano riff" {
			t.Fatalf("out=%q stderr=%q model=%q prompt=%q err=%v", out, stderr, gotModel, gotInput, err)
		}
	})

	t.Run("explicit model wins and results identify selected account", func(t *testing.T) {
		resetMediaFlags(t, musicCmd)
		path := filepath.Join(t.TempDir(), "song.mp3")
		out, _, err := runMediaCommand(t, musicCmd, "-p", "gemini-paid:lyria-3-clip-preview", "--model", "lyria-3-pro-preview", "--force-instrumental", "--json", "-o", path, "piano riff")
		must.NoErr(t, err)
		var result musicJSONResult
		must.NoErr(t, json.Unmarshal([]byte(out), &result))
		var metadata struct{ Text []string }
		must.NoErr(t, json.Unmarshal(result.Metadata, &metadata))
		if result.Provider != "gemini-paid" || result.Model != "lyria-3-pro-preview" || result.Model != gotModel || !strings.Contains(gotInput, "Instrumental only, no vocals.") || result.Output == nil || result.Output.Path != path || !slices.Equal(metadata.Text, []string{"Lyrics"}) {
			t.Fatalf("unexpected output: %s (prompt %q)", out, gotInput)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "ID3" {
			t.Fatalf("unexpected saved output %q: %v", data, err)
		}
	})

	t.Run("bare alias defaults to Lyria Clip instead of its chat model", func(t *testing.T) {
		resetMediaFlags(t, musicCmd)
		_, _, err := runMediaCommand(t, musicCmd, "-p", "gemini-paid", "-o", "-", "piano riff")
		if err != nil || gotModel != "lyria-3-clip-preview" {
			t.Fatalf("model=%q err=%v", gotModel, err)
		}
	})

	t.Run("mismatched format does not write output", func(t *testing.T) {
		resetMediaFlags(t, musicCmd)
		path := filepath.Join(t.TempDir(), "song.wav")
		_, _, err := runMediaCommand(t, musicCmd, "-p", "gemini-paid:lyria-3.5", "--format", "wav", "-o", path, "piano riff")
		if err == nil || !strings.Contains(err.Error(), "returned mp3 audio instead of requested wav") {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("mismatched response did not leave output absent: %v", err)
		}
	})

	t.Run("alias completion", func(t *testing.T) {
		resetMediaFlags(t, musicCmd)
		models, _ := musicProviderCompletion(musicCmd, nil, "gemini-paid:lyria-3.")
		if !slices.Equal(models, []string{"gemini-paid:lyria-3.5"}) {
			t.Fatalf("unexpected model completion: %v", models)
		}
		must.NoErr(t, musicCmd.Flags().Set("provider", "gemini-paid:lyria-3.5"))
		formats, _ := musicFormatCompletion(musicCmd, nil, "")
		if !slices.Equal(formats, []string{"mp3", "wav"}) {
			t.Fatalf("unexpected format completion: %v", formats)
		}
	})

	t.Run("alias must not fall back to the ambient key", func(t *testing.T) {
		resetMediaFlags(t, musicCmd)
		t.Setenv("TEST_MUSIC_GEMINI_PAID_KEY", "")
		_, _, err := runMediaCommand(t, musicCmd, "-p", "gemini-paid:lyria-3.5", "piano riff")
		if err == nil || !strings.Contains(err.Error(), "providers.gemini-paid.api_key") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func writeMusicGeminiConfig(t *testing.T, root string) {
	t.Helper()
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("GEMINI_API_KEY", "test-unrelated-key")
	t.Setenv("TEST_MUSIC_GEMINI_PAID_KEY", "test-paid-key")
	path := filepath.Join(configHome, "term-llm", "config.yaml")
	must.NoErr(t, os.MkdirAll(filepath.Dir(path), 0700))
	cfg := fmt.Sprintf(`default_provider: gemini
providers:
  gemini:
    base_url: http://127.0.0.1:1/not-used
  gemini-paid:
    type: gemini
    api_key: $TEST_MUSIC_GEMINI_PAID_KEY
    base_url: %s/paid/v1beta/
    model: gemini-3.8-flash
`, root)
	must.NoErr(t, os.WriteFile(path, []byte(cfg), 0600))
}

func TestMusicChatGPTFlagsCompletionsAndPrivateContinuation(t *testing.T) {
	// Exercise flag validation without triggering first-run provider discovery.
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	cfgPath := filepath.Join(configHome, "term-llm", "config.yaml")
	must.NoErr(t, os.MkdirAll(filepath.Dir(cfgPath), 0700))
	must.NoErr(t, os.WriteFile(cfgPath, []byte("providers:\n  chatgpt-work:\n    type: chatgpt\n"), 0600))

	t.Run("non-chatgpt rejects fractional duration, sections-file, and extend", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			t.Error("invalid CLI request should not reach upstream")
		}))
		defer srv.Close()
		writeMusicGeminiConfig(t, srv.URL)

		resetMediaFlags(t, musicCmd)
		if _, _, err := runMediaCommand(t, musicCmd, "-p", "gemini-paid:lyria-3.5", "--duration", "1.5", "piano"); err == nil || !strings.Contains(err.Error(), "integer") {
			t.Fatalf("expected integer duration error, got %v", err)
		}

		sectionsPath := filepath.Join(t.TempDir(), "sections.json")
		must.NoErr(t, os.WriteFile(sectionsPath, []byte(`[{"description":"intro","start":0,"end":1}]`), 0600))
		resetMediaFlags(t, musicCmd)
		if _, _, err := runMediaCommand(t, musicCmd, "-p", "gemini-paid:lyria-3.5", "--sections-file", sectionsPath, "piano"); err == nil || !strings.Contains(err.Error(), "--sections-file") {
			t.Fatalf("expected --sections-file rejection, got %v", err)
		}

		datPath := filepath.Join(t.TempDir(), "take.dat")
		must.NoErr(t, os.WriteFile(datPath, []byte("dat"), 0600))
		resetMediaFlags(t, musicCmd)
		if _, _, err := runMediaCommand(t, musicCmd, "-p", "gemini-paid:lyria-3.5", "--extend", datPath, "piano"); err == nil || !strings.Contains(err.Error(), "--extend") {
			t.Fatalf("expected --extend rejection, got %v", err)
		}
	})

	t.Run("completions include chatgpt, aliases, wav format, and no fake sound model", func(t *testing.T) {
		resetMediaFlags(t, musicCmd)
		providers, _ := musicProviderCompletion(musicCmd, nil, "")
		if !slices.Contains(providers, "chatgpt") || !slices.Contains(providers, "chatgpt-work") {
			t.Fatalf("missing chatgpt completions: %v", providers)
		}
		models, _ := musicProviderCompletion(musicCmd, nil, "chatgpt:")
		if len(models) != 0 {
			t.Fatalf("chatgpt should not offer model completions: %v", models)
		}
		must.NoErr(t, musicCmd.Flags().Set("provider", "chatgpt"))
		formats, _ := musicFormatCompletion(musicCmd, nil, "")
		if !slices.Equal(formats, []string{"wav"}) {
			t.Fatalf("unexpected chatgpt formats: %v", formats)
		}
	})

	t.Run("chatgpt rejects .dat output, input continuation collision, and --model before submission", func(t *testing.T) {
		dir := t.TempDir()
		datIn := filepath.Join(dir, "clip.dat")
		must.NoErr(t, os.WriteFile(datIn, []byte("dat"), 0600))

		if err := music.ValidateChatGPTOutputTarget(filepath.Join(dir, "out.dat"), ""); err == nil || !strings.Contains(err.Error(), ".dat") {
			t.Fatalf("expected .dat output rejection, got %v", err)
		}
		if err := music.ValidateChatGPTOutputTarget(filepath.Join(dir, "clip.wav"), datIn); err == nil || !strings.Contains(err.Error(), "collide") {
			t.Fatalf("expected input continuation collision rejection, got %v", err)
		}

		resetMediaFlags(t, musicCmd)
		if _, _, err := runMediaCommand(t, musicCmd, "-p", "chatgpt:sound", "piano"); err == nil || !strings.Contains(err.Error(), "fixed Sound connector") {
			t.Fatalf("expected fixed connector --model rejection, got %v", err)
		}
	})

	t.Run("writeMusicResult saves paired private .dat safely and warns on stderr without overwriting", func(t *testing.T) {
		resetMediaFlags(t, musicCmd)
		dir := t.TempDir()
		wavPath := filepath.Join(dir, "clip.wav")
		datPath := filepath.Join(dir, "clip.dat")
		musicOutput = wavPath
		musicJSON = true
		var stdout, stderr bytes.Buffer
		cmd := &cli.Command{}
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)

		err := writeMusicResult(cmd, dir, "chatgpt", "warm piano", "", "wav", &music.Result{
			Data:             []byte("RIFF\x00\x00\x00\x00WAVE"),
			ContinuationData: []byte("private-continuation"),
			MimeType:         "audio/wav",
			Format:           "wav",
		}, true)
		must.NoErr(t, err)

		if got, err := os.ReadFile(wavPath); err != nil || string(got) != "RIFF\x00\x00\x00\x00WAVE" {
			t.Fatalf("wav file = %q, err = %v", got, err)
		}
		info, err := os.Stat(datPath)
		must.NoErr(t, err)
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("continuation mode = %o, want 0600", info.Mode().Perm())
		}
		if got, err := os.ReadFile(datPath); err != nil || string(got) != "private-continuation" {
			t.Fatalf("dat file = %q, err = %v", got, err)
		}
		if strings.Contains(stdout.String(), ".dat") || strings.Contains(stderr.String(), ".dat") || strings.Contains(stdout.String(), "private-continuation") {
			t.Fatalf("continuation leaked in output: stdout=%q stderr=%q", stdout.String(), stderr.String())
		}

		// Re-writing clip.wav must NOT overwrite existing clip.dat and must warn on stderr only.
		stdout.Reset()
		stderr.Reset()
		err = writeMusicResult(cmd, dir, "chatgpt", "new piano", "", "wav", &music.Result{
			Data:             []byte("RIFF\x01\x00\x00\x00WAVE"),
			ContinuationData: []byte("new-continuation"),
			MimeType:         "audio/wav",
			Format:           "wav",
		}, true)
		must.NoErr(t, err)
		if got, err := os.ReadFile(datPath); err != nil || string(got) != "private-continuation" {
			t.Fatalf("existing .dat was overwritten: %q (%v)", got, err)
		}
		if !strings.Contains(stderr.String(), "already exists") || strings.Contains(stdout.String(), "Warning:") {
			t.Fatalf("expected stderr-only existing .dat warning: stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		var parsed musicJSONResult
		must.NoErr(t, json.Unmarshal(stdout.Bytes(), &parsed))
		if parsed.Output == nil || parsed.Output.Path != wavPath {
			t.Fatalf("valid WAV not reported in JSON: %s", stdout.String())
		}

		// Continuation download warning still saves/reports WAV and warns on stderr only.
		stdout.Reset()
		stderr.Reset()
		wavPath2 := filepath.Join(dir, "clip2.wav")
		musicOutput = wavPath2
		err = writeMusicResult(cmd, dir, "chatgpt", "piano 2", "", "wav", &music.Result{
			Data:                []byte("RIFF\x02\x00\x00\x00WAVE"),
			ContinuationWarning: "paired continuation download failed; WAV was saved without a continuation file",
			MimeType:            "audio/wav",
			Format:              "wav",
		}, true)
		must.NoErr(t, err)
		if _, err := os.Stat(wavPath2); err != nil {
			t.Fatalf("wavPath2 not saved: %v", err)
		}
		if !strings.Contains(stderr.String(), "paired continuation download failed") || strings.Contains(stdout.String(), "Warning:") {
			t.Fatalf("expected stderr-only continuation warning: stdout=%q stderr=%q", stdout.String(), stderr.String())
		}

		// Stale .dat beside a newly written WAV with no returned continuation warns on stderr.
		stdout.Reset()
		stderr.Reset()
		musicOutput = wavPath
		err = writeMusicResult(cmd, dir, "chatgpt", "piano 3", "", "wav", &music.Result{
			Data:     []byte("RIFF\x03\x00\x00\x00WAVE"),
			MimeType: "audio/wav",
			Format:   "wav",
		}, true)
		must.NoErr(t, err)
		if !strings.Contains(stderr.String(), "was not updated") || strings.Contains(stdout.String(), "Warning:") {
			t.Fatalf("expected stale .dat warning on stderr: stdout=%q stderr=%q", stdout.String(), stderr.String())
		}

		// Stdout mode writes raw WAV and creates no .dat file.
		stdout.Reset()
		stderr.Reset()
		musicOutput = "-"
		musicJSON = false
		stdoutDir := t.TempDir()
		err = writeMusicResult(cmd, stdoutDir, "chatgpt", "warm piano", "", "wav", &music.Result{
			Data:             []byte("RIFF\x00\x00\x00\x00WAVE"),
			ContinuationData: []byte("private-continuation"),
			MimeType:         "audio/wav",
			Format:           "wav",
		}, true)
		must.NoErr(t, err)
		if stdout.String() != "RIFF\x00\x00\x00\x00WAVE" || stderr.Len() != 0 {
			t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		entries, err := os.ReadDir(stdoutDir)
		must.NoErr(t, err)
		if len(entries) != 0 {
			t.Fatalf("stdout mode unexpectedly wrote files: %v", entries)
		}
	})
}
