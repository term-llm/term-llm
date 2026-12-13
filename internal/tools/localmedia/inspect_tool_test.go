package localmedia

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestInspectMediaTemporalReads(t *testing.T) {
	ffmpeg := requireInspectMediaFFmpeg(t)
	dir := t.TempDir()
	// MP4 with the moov atom at the end (the ordinary muxer default). This
	// exercises real seekable fd input rather than a streamable special case.
	clip := filepath.Join(dir, "clip.mp4")
	renderInspectMedia(t, ffmpeg, "-f", "lavfi", "-i",
		"color=blue:s=96x64:r=20:d=2,drawbox=c=red:t=fill:enable='gte(t,0.8)*lt(t,1.2)'",
		"-f", "lavfi", "-i", `aevalsrc=0.35*sin(2*PI*880*t)*gte(t\,0.9)*lt(t\,1.1):s=48000:d=2`,
		"-c:v", "mpeg4", "-c:a", "aac", clip)
	tool := newFixtureInspectTool(dir)
	meta := executeInspectMedia(t, tool, `{"path":"clip.mp4"}`)
	if !strings.Contains(meta.Content, "2000 ms") || !strings.Contains(meta.Content, "Video: mpeg4") || !strings.Contains(meta.Content, "Audio: aac") || len(meta.ContentParts) != 0 || len(meta.Media) != 0 {
		t.Fatalf("unexpected metadata result: %+v", meta)
	}
	coarse := executeInspectMedia(t, tool, `{"path":"clip.mp4","mode":"read","start_ms":0,"end_ms":2000,"fps":2,"include_audio":true}`)
	coarseTimes, coarseColors, coarseAudio := inspectMediaTracks(t, coarse, 96, 64)
	if !slices.Equal(coarseTimes, []int{0, 500, 1000, 1500}) || coarseColors != "BBRB" {
		t.Fatalf("coarse frames: %v %s", coarseTimes, coarseColors)
	}
	assertInspectMediaBeep(t, coarseAudio, 2000, 0)

	fine := executeInspectMedia(t, tool, `{"path":"clip.mp4","mode":"read","start_ms":600,"end_ms":1400,"fps":10,"max_width":48,"max_height":48,"include_audio":true}`)
	// Exercise the actual tool result message path (not just the decoder).
	message := core.ToolResultMessageFromOutput("refine", InspectToolName, fine, nil)
	fine.ContentParts = message.Parts[0].ToolResult.ContentParts
	fineTimes, fineColors, fineAudio := inspectMediaTracks(t, fine, 48, 32)
	if !slices.Equal(fineTimes, []int{600, 700, 800, 900, 1000, 1100, 1200, 1300}) || fineColors != "BBRRRRBB" {
		t.Fatalf("refined frames: %v %s", fineTimes, fineColors)
	}
	assertInspectMediaBeep(t, fineAudio, 800, 600)
	assertInspectMediaError(t, tool, `{"path":"clip.mp4","mode":"read","start_ms":1800,"end_ms":2100}`, "INVALID_PARAMS")
}

func TestInspectMediaSilentAndAudioOnly(t *testing.T) {
	ffmpeg := requireInspectMediaFFmpeg(t)
	dir := t.TempDir()
	renderInspectMedia(t, ffmpeg, "-f", "lavfi", "-i", "color=blue:s=64x64:r=10:d=1", "-c:v", "mpeg4", filepath.Join(dir, "silent.mp4"))
	renderInspectMedia(t, ffmpeg, "-f", "lavfi", "-i", "sine=f=880:d=1", "-c:a", "pcm_s16le", filepath.Join(dir, "tone.wav"))
	tool := newFixtureInspectTool(dir)
	silent := executeInspectMedia(t, tool, `{"path":"silent.mp4","mode":"read","start_ms":0,"end_ms":500,"include_audio":true}`)
	if !strings.Contains(silent.Content, "No audio stream") || len(silent.ContentParts) != 4 || silent.ContentParts[2].ImageData == nil {
		t.Fatalf("silent result: %s, %d parts", silent.Content, len(silent.ContentParts))
	}
	audio := executeInspectMedia(t, tool, `{"path":"tone.wav","mode":"read","start_ms":100,"end_ms":400,"fps":0,"include_audio":true}`)
	_, _, recording := inspectMediaTracks(t, audio, 0, 0)
	pcm := inspectMediaPCM(t, recording, 300)
	if rms := meanInspectMediaPower(pcm); rms < 1_000_000 {
		t.Fatalf("audio-only sample did not contain a tone: mean square=%d", rms)
	}
	noAudio := executeInspectMedia(t, tool, `{"path":"tone.wav","mode":"read","start_ms":0,"end_ms":400}`)
	if len(noAudio.ContentParts) != 2 || !strings.Contains(noAudio.Content, "use include_audio=true") {
		t.Fatalf("audio unexpectedly emitted without opt-in: %s", noAudio.Content)
	}
}

func TestInspectMediaRejectsNonlocalInputsAndInvalidRanges(t *testing.T) {
	dir := t.TempDir()
	writeInspectMediaFile(t, filepath.Join(dir, "playlist.mp4"), []byte("#EXTM3U\n#EXTINF:4,\nhttps://example.invalid/clip.mp4\n"))
	writeInspectMediaFile(t, filepath.Join(dir, "concat.mp4"), []byte("ffconcat version 1.0\nfile 'private.wav'\n"))
	tool := newFixtureInspectTool(dir)
	for _, args := range []string{
		`{"path":"https://example.invalid/clip.mp4"}`, `{"path":"file:/local.wav"}`,
		`{"path":"demo.wav","mode":"read"}`, `{"path":"demo.wav","mode":"read","start_ms":-1,"end_ms":100}`,
		`{"path":"demo.wav","mode":"read","start_ms":90,"end_ms":90}`, `{"path":"demo.wav","mode":"read","start_ms":0,"end_ms":12001}`,
		`{"path":"demo.wav","mode":"read","start_ms":0,"end_ms":1500,"fps":12}`,
		`{"path":"demo.wav","mode":"read","start_ms":0,"end_ms":400,"max_height":641}`,
		`{"path":"demo.wav","mode":"read","start_ms":0,"end_ms":100,"fps":0}`, `{"path":"demo.wav","include_audio":true}`,
	} {
		assertInspectMediaError(t, tool, args, "INVALID_PARAMS")
	}
	for _, path := range []string{"playlist.mp4", "concat.mp4"} {
		assertInspectMediaError(t, tool, fmt.Sprintf(`{"path":%q}`, path), "UNSUPPORTED_FORMAT")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	out, err := tool.Execute(ctx, json.RawMessage(`{"path":"playlist.mp4"}`))
	if !errors.Is(err, context.Canceled) || out.Content != "" || len(out.ContentParts) != 0 {
		t.Fatalf("cancelled result = %+v, %v", out, err)
	}
}

func requireInspectMediaFFmpeg(t *testing.T) string {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	for _, tool := range []string{ffmpeg, ffprobe} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		output, err := exec.CommandContext(ctx, tool, "-hide_banner", "-h", "protocol=fd").CombinedOutput()
		cancel()
		if err != nil || !bytes.Contains(output, []byte("fd AVOptions")) {
			t.Skipf("%s lacks seekable fd input support", tool)
		}
	}
	return ffmpeg
}

func renderInspectMedia(t *testing.T, ffmpeg string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	args = append([]string{"-hide_banner", "-v", "error", "-nostdin", "-cpucount", "1", "-filter_threads", "1"}, args...)
	if result, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
		t.Fatalf("render fixture: %v: %s", err, result)
	}
}

func writeInspectMediaFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func executeInspectMedia(t *testing.T, tool core.Tool, args string) core.ToolOutput {
	t.Helper()
	out, err := tool.Execute(t.Context(), json.RawMessage(args))
	if err != nil || out.IsError {
		t.Fatalf("inspect_media(%s): %v: %s", args, err, out.Content)
	}
	if len(out.Media) != 0 || len(out.Images) != 0 {
		t.Fatal("inspect_media unexpectedly published local media")
	}
	return out
}

func assertInspectMediaError(t *testing.T, tool core.Tool, args, want string) {
	t.Helper()
	out, err := tool.Execute(t.Context(), json.RawMessage(args))
	if err != nil || !out.IsError || !strings.Contains(out.Content, want) || len(out.ContentParts) != 0 || len(out.Media) != 0 {
		t.Fatalf("inspect_media(%s) = %+v, %v; want %q and no samples", args, out, err, want)
	}
}

func inspectMediaTracks(t *testing.T, out core.ToolOutput, width, height int) ([]int, string, *core.ToolAudioData) {
	t.Helper()
	var times []int
	var colors strings.Builder
	var audio *core.ToolAudioData
	for i, p := range out.ContentParts {
		if p.Type == core.ToolContentPartText {
			continue
		}
		if i == 0 || out.ContentParts[i-1].Type != core.ToolContentPartText {
			t.Fatalf("unlabeled sample at part %d", i)
		}
		label := out.ContentParts[i-1].Text
		switch p.Type {
		case core.ToolContentPartImageData:
			var at int
			if _, err := fmt.Sscanf(label, "Frame at %d ms.", &at); err != nil {
				t.Fatalf("invalid frame label %q: %v", label, err)
			}
			times = append(times, at)
			colors.WriteByte(inspectMediaColor(t, p.ImageData, width, height))
		case core.ToolContentPartAudioData:
			if i != len(out.ContentParts)-1 || !strings.HasPrefix(label, "Audio from ") {
				t.Fatalf("audio is out of order, label %q", label)
			}
			audio = p.AudioData
		default:
			t.Fatalf("unexpected part type %s", p.Type)
		}
	}
	return times, colors.String(), audio
}

func inspectMediaColor(t *testing.T, p *core.ToolImageData, width, height int) byte {
	t.Helper()
	if p == nil || p.MediaType != "image/jpeg" || p.Width != width || p.Height != height {
		t.Fatal("invalid JPEG part metadata")
	}
	raw, err := base64.StdEncoding.DecodeString(p.Base64)
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil || img.Bounds().Dx() != width || img.Bounds().Dy() != height {
		t.Fatalf("bad sample JPEG: %v", err)
	}
	r, _, b, _ := img.At(width/2, height/2).RGBA()
	if r > 60000 && b < 1200 {
		return 'R'
	}
	if b > 60000 && r < 1200 {
		return 'B'
	}
	t.Fatalf("expected red or blue, got R=%d B=%d", r, b)
	return 0
}

func assertInspectMediaBeep(t *testing.T, audio *core.ToolAudioData, duration, start int) {
	t.Helper()
	pcm := inspectMediaPCM(t, audio, duration)
	for _, window := range []struct {
		lo, hi int
		beep   bool
	}{{730, 780, false}, {820, 870, false}, {950, 1050, true}, {1140, 1190, false}, {1230, 1280, false}} {
		power := meanInspectMediaPower(pcm[(window.lo-start)*48 : (window.hi-start)*48])
		if (window.beep && power < 1_000_000) || (!window.beep && power > 100_000) {
			t.Errorf("beep at %d-%d ms: power %d; want tone=%v", window.lo, window.hi, power, window.beep)
		}
	}
}

func inspectMediaPCM(t *testing.T, audio *core.ToolAudioData, duration int) []byte {
	t.Helper()
	if audio == nil || audio.MediaType != "audio/wav" || audio.DurationMS != int64(duration) {
		t.Fatal("invalid WAV part metadata")
	}
	b, err := base64.StdEncoding.DecodeString(audio.Base64)
	if err != nil || len(b) != 44+48*duration || string(b[:4]) != "RIFF" || string(b[8:12]) != "WAVE" ||
		binary.LittleEndian.Uint16(b[22:24]) != 1 || binary.LittleEndian.Uint32(b[24:28]) != 24000 ||
		binary.LittleEndian.Uint32(b[40:44]) != uint32(len(b)-44) {
		t.Fatalf("bad WAV sample: %d bytes, %v", len(b), err)
	}
	return b[44:]
}

func meanInspectMediaPower(pcm []byte) int64 {
	var sum int64
	for i := 0; i < len(pcm); i += 2 {
		sample := int64(int16(binary.LittleEndian.Uint16(pcm[i : i+2])))
		sum += sample * sample
	}
	return sum / int64(len(pcm)/2)
}

// The integration fixtures use already-approved files. The owning tools package
// separately tests the real registry and exact-file approval path.
func newFixtureInspectTool(dir string) *InspectTool { return NewInspectTool(fixtureApproval(dir)) }

type fixtureApproval string

func (dir fixtureApproval) ApproveFile(_ context.Context, name string) (string, os.FileInfo, error) {
	path, err := filepath.EvalSymlinks(filepath.Join(string(dir), name))
	if err != nil {
		return "", nil, err
	}
	info, err := os.Lstat(path)
	return path, info, err
}

func (dir fixtureApproval) ApprovalError(err error) core.ToolOutput {
	return inspectMediaError("APPROVAL_FAILED", err)
}

func TestInspectMediaStreamedWebM(t *testing.T) {
	ffmpeg := requireInspectMediaFFmpeg(t)
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-nostdin", "-cpucount", "1", "-f", "lavfi", "-i", "color=blue:s=64x64:r=10:d=1", "-c:v", "libvpx", "-f", "webm", "pipe:1")
	data, err := cmd.Output()
	if err != nil {
		if e, ok := err.(*exec.ExitError); ok && bytes.Contains(e.Stderr, []byte("Unknown encoder")) {
			t.Skip("WebM encoder not installed")
		}
		t.Fatal(err)
	}
	writeInspectMediaFile(t, filepath.Join(dir, "stream.webm"), data)
	tool := newFixtureInspectTool(dir)
	out := executeInspectMedia(t, tool, `{"path":"stream.webm","mode":"read","start_ms":0,"end_ms":1000,"fps":2}`)
	times, colors, _ := inspectMediaTracks(t, out, 64, 64)
	if !strings.Contains(out.Content, "unknown") || !slices.Equal(times, []int{0, 500}) || colors != "BB" {
		t.Fatalf("durationless video: %s %v %s", out.Content, times, colors)
	}
}
