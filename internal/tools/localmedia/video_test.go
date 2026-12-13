package localmedia

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestReadVideoWireRequestAndAlignedSamples(t *testing.T) {
	ffmpeg := requireInspectMediaFFmpeg(t)
	clip := filepath.Join(t.TempDir(), "clip.mp4")
	renderInspectMedia(t, ffmpeg, "-f", "lavfi", "-i",
		"color=blue:s=96x64:r=30000/1001:d=2,drawbox=c=red:t=fill:enable='gte(t,0.8)*lt(t,1.2)'",
		"-f", "lavfi", "-i", `aevalsrc=0.35*sin(2*PI*880*t)*gte(t\,0.9)*lt(t\,1.1):s=48000:d=2`,
		"-c:v", "mpeg4", "-c:a", "aac", clip)
	f := openVideoFixture(t, clip)
	if err := os.Remove(clip); err != nil {
		t.Skipf("cannot unlink open video fixture: %v", err)
	}
	if _, err := f.Seek(7, 0); err != nil {
		t.Fatal(err)
	}
	meta, err := ReadVideo(t.Context(), f, nil)
	if err != nil {
		t.Fatal(err)
	}
	var m videoMetadata
	var keys map[string]json.RawMessage
	if err := json.Unmarshal([]byte(meta.Content), &m); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(meta.Content), &keys); err != nil || len(keys) != 5 || len(meta.ContentParts) != 0 {
		t.Fatalf("unexpected metadata output: %q", meta.Content)
	}
	if m.Width != 96 || m.Height != 64 || !m.HasAudio || math.Abs(m.DurationSeconds-2.002) > 0.005 || math.Abs(m.SourceFPS-30000.0/1001) > 0.001 {
		t.Fatalf("unexpected metadata: %+v", m)
	}
	out := readVideoFixture(t, f, `{
		"type":"video_read_call", "id":"vrc_test", "call_id":"call_test",
		"execution":"client", "video_id":"fixture", "compression":0.05,
		"start_seconds":0.65025, "end_seconds":1.85025, "modalities":["frames","audio"],
		"frames":{"fps":2.5,"size":{"width":768,"height":432}}
	}`)
	if len(out.ContentParts) != 4 {
		t.Fatalf("got %d parts, want 3 JPEGs and 1 WAV", len(out.ContentParts))
	}
	for i, want := range []float64{0.65025, 1.05025, 1.45025} {
		part := out.ContentParts[i]
		if part.Type != core.ToolContentPartImageData || part.Text != "" || math.Abs(part.TimestampSeconds-want) > 1e-12 {
			t.Fatalf("part %d: unexpected type %q or timestamp %.9g, want %.9g", i, part.Type, part.TimestampSeconds, want)
		}
		if color := inspectMediaColor(t, part.ImageData, 768, 432); color != "BRB"[i] {
			t.Errorf("frame %d at %.5f: color %c, want %c", i, part.TimestampSeconds, color, "BRB"[i])
		}
	}
	audio := out.ContentParts[3]
	if audio.Type != core.ToolContentPartAudioData || audio.Text != "" || audio.TimestampSeconds != 0.65025 {
		t.Fatalf("unexpected audio type %q or start %.9g", audio.Type, audio.TimestampSeconds)
	}
	assertInspectMediaBeep(t, audio.AudioData, 1200, 650)
	if pos, err := f.Seek(0, 1); pos != 7 || err != nil {
		t.Fatalf("caller descriptor position = %d, %v", pos, err)
	}
}

func TestReadVideoDisplayCropAndSilentSource(t *testing.T) {
	ffmpeg := requireInspectMediaFFmpeg(t)
	dir := t.TempDir()
	coded, rotated := filepath.Join(dir, "coded.mp4"), filepath.Join(dir, "rotated.mp4")
	renderInspectMedia(t, ffmpeg, "-f", "lavfi", "-i",
		"color=c=blue:s=96x64:r=10:d=1,drawbox=x=48:y=0:w=48:h=64:c=red:t=fill,setsar=2", "-c:v", "mpeg4", coded)
	renderInspectMedia(t, ffmpeg, "-display_rotation", "90", "-i", coded, "-c", "copy", rotated)
	f := openVideoFixture(t, rotated)
	meta, err := ReadVideo(t.Context(), f, nil)
	if err != nil {
		t.Fatal(err)
	}
	var m videoMetadata
	if err := json.Unmarshal([]byte(meta.Content), &m); err != nil || m.Width != 64 || m.Height != 192 || m.HasAudio {
		t.Fatalf("unexpected display metadata: %q (%v)", meta.Content, err)
	}
	out := readVideoFixture(t, f, `{
		"start_seconds":0.75,"end_seconds":1.5,"modalities":["audio","frames"],
		"frames":{"fps":4,"crop":{"x":1,"y":2,"width":63,"height":79},"size":{"width":77,"height":43}}
	}`)
	if len(out.ContentParts) != 1 || out.ContentParts[0].TimestampSeconds != 0.75 ||
		inspectMediaColor(t, out.ContentParts[0].ImageData, 77, 43) != 'R' {
		t.Fatal("expected one red frame cropped in rotated display pixels, without audio or a frame at EOF")
	}
	// A sub-frame interval at EOF still samples the frame visible at its start.
	tail := readVideoFixture(t, f, `{"start_seconds":0.99925,"end_seconds":1,"modalities":["frames"],"frames":{"fps":0.5}}`)
	if len(tail.ContentParts) != 1 || tail.ContentParts[0].TimestampSeconds != 0.99925 ||
		tail.ContentParts[0].ImageData == nil || tail.ContentParts[0].ImageData.Width != 64 || tail.ContentParts[0].ImageData.Height != 192 {
		t.Fatal("expected a full display-size frame at the start of the last interval")
	}
	for _, tc := range []struct {
		request string
		want    error
	}{
		{`{"end_seconds":1,"modalities":["frames"],"frames":{"fps":1,"crop":{"x":2,"y":0,"width":63,"height":16}}}`, ErrInvalidVideoRequest},
		{`{"end_seconds":1,"modalities":["audio"]}`, ErrVideoUnavailable},
		{`{"start_seconds":1,"end_seconds":2,"modalities":["frames"],"frames":{"fps":1}}`, ErrInvalidVideoRequest},
	} {
		var req VideoRequest
		if err := json.Unmarshal([]byte(tc.request), &req); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadVideo(t.Context(), f, &req); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.request, err, tc.want)
		}
	}
}

func TestReadVideoWebMTimeline(t *testing.T) {
	ffmpeg := requireInspectMediaFFmpeg(t)
	for _, tc := range []struct{ name, offset string }{
		{"offset", "10"},
		{"normal_with_opus_preroll", "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clip := filepath.Join(t.TempDir(), "clip.webm")
			renderInspectMedia(t, ffmpeg, "-f", "lavfi", "-i", "color=blue:s=64x64:r=10:d=2",
				"-f", "lavfi", "-i", "sine=f=880:d=2", "-c:v", "libvpx", "-c:a", "libopus",
				"-output_ts_offset", tc.offset, clip)
			f := openVideoFixture(t, clip)
			meta, err := ReadVideo(t.Context(), f, nil)
			if err != nil {
				t.Fatal(err)
			}
			var m videoMetadata
			if err := json.Unmarshal([]byte(meta.Content), &m); err != nil || !m.HasAudio || math.Abs(m.DurationSeconds-2) > 0.03 {
				t.Fatalf("expected a two-second WebM on the read timeline, got %q (%v)", meta.Content, err)
			}
			out := readVideoFixture(t, f, `{"start_seconds":0.25,"end_seconds":1.25,"modalities":["frames","audio"],"frames":{"fps":2}}`)
			parts := out.ContentParts
			if len(parts) != 3 || parts[0].TimestampSeconds != 0.25 || parts[1].TimestampSeconds != 0.75 || parts[2].TimestampSeconds != 0.25 {
				t.Fatal("expected two frames and aligned audio on the rebased timeline")
			}
			for _, part := range parts[:2] {
				if inspectMediaColor(t, part.ImageData, 64, 64) != 'B' {
					t.Fatal("expected a blue frame")
				}
			}
			if pcm := inspectMediaPCM(t, parts[2].AudioData, 1000); meanInspectMediaPower(pcm) < 1_000_000 {
				t.Fatal("expected the fixture tone")
			}
			beyondEOF := &VideoRequest{StartSeconds: 5, EndSeconds: 6, Modalities: []string{"frames"}, Frames: &VideoFrameOptions{FPS: 1}}
			if _, err := ReadVideo(t.Context(), f, beyondEOF); !errors.Is(err, ErrInvalidVideoRequest) {
				t.Fatalf("read beyond the rebased EOF: got %v, want %v", err, ErrInvalidVideoRequest)
			}
		})
	}
}

func TestReadVideoDelayedSoundtrack(t *testing.T) {
	ffmpeg := requireInspectMediaFFmpeg(t)
	clip := filepath.Join(t.TempDir(), "delayed.mp4")
	renderInspectMedia(t, ffmpeg, "-f", "lavfi", "-i", "color=blue:s=64x64:r=10:d=2",
		"-itsoffset", "0.7", "-f", "lavfi", "-i", "sine=f=880:d=0.5", "-c:v", "mpeg4", "-c:a", "aac", clip)
	f := openVideoFixture(t, clip)
	out := readVideoFixture(t, f, `{"start_seconds":0.5,"end_seconds":1.5,"modalities":["audio"]}`)
	if len(out.ContentParts) != 1 || out.ContentParts[0].TimestampSeconds != 0.5 {
		t.Fatal("expected only the soundtrack at the requested start")
	}
	pcm := inspectMediaPCM(t, out.ContentParts[0].AudioData, 1000)
	for _, w := range []struct {
		start, end int
		tone       bool
	}{{0, 150, false}, {300, 600, true}, {750, 1000, false}} {
		if got := meanInspectMediaPower(pcm[w.start*audioBytesMS : w.end*audioBytesMS]); (got > 1_000_000) != w.tone {
			t.Errorf("power at %d–%d ms = %d, want tone=%v", w.start, w.end, got, w.tone)
		}
	}
	for _, request := range []string{
		`{"start_seconds":0.1,"end_seconds":0.2,"modalities":["audio"]}`,
		`{"start_seconds":1.8,"end_seconds":1.9,"modalities":["audio"]}`,
	} {
		out := readVideoFixture(t, f, request)
		if got := meanInspectMediaPower(inspectMediaPCM(t, out.ContentParts[0].AudioData, 100)); got != 0 {
			t.Errorf("%s: expected silence, got power %d", request, got)
		}
	}
}

func TestReadVideoRejectsUnsafeOrOutOfBoundsRequests(t *testing.T) {
	req := func(start, end float64, modalities []string, frames *VideoFrameOptions) *VideoRequest {
		return &VideoRequest{StartSeconds: start, EndSeconds: end, Modalities: modalities, Frames: frames}
	}
	frames := []string{"frames"}
	for _, tc := range []struct {
		name string
		req  *VideoRequest
		want error
	}{
		{"non-finite", req(0, math.NaN(), nil, nil), ErrInvalidVideoRequest},
		{"negative", req(-1, 1, nil, nil), ErrInvalidVideoRequest},
		{"max timestamp", req(0, 90_000, nil, nil), ErrVideoLimit},
		{"modality", req(0, 1, []string{"unknown"}, nil), ErrInvalidVideoRequest},
		{"repeated modality", req(0, 1, []string{"audio", "audio"}, nil), ErrInvalidVideoRequest},
		{"missing options", req(0, 1, frames, nil), ErrInvalidVideoRequest},
		{"fps", req(0, 1, frames, &VideoFrameOptions{FPS: 25}), ErrVideoLimit},
		{"crop", req(0, 1, frames, &VideoFrameOptions{FPS: 1, Crop: &VideoCrop{X: -1, Width: 2, Height: 2}}), ErrInvalidVideoRequest},
		{"dimensions", req(0, 1, frames, &VideoFrameOptions{FPS: 1, Size: &VideoSize{Width: math.MaxInt, Height: 432}}), ErrVideoLimit},
		{"pixel area", req(0, 1, frames, &VideoFrameOptions{FPS: 1, Size: &VideoSize{Width: 2048, Height: 2048}}), ErrVideoLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ReadVideo(t.Context(), nil, tc.req); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
	p := videoProbe{videoMetadata: videoMetadata{DurationSeconds: 60, HasAudio: true}}
	var source *sourceFile // these bounds must fail before decoding
	for _, r := range []*VideoRequest{
		req(0, 31, []string{"audio"}, nil),
		req(0, .01249, []string{"audio"}, nil),
		req(0, 3, frames, &VideoFrameOptions{FPS: 24}),
	} {
		if _, err := source.readVideo(t.Context(), p, r); !errors.Is(err, ErrVideoLimit) {
			t.Errorf("expected video limit, got %v", err)
		}
	}
	playlist := filepath.Join(t.TempDir(), "playlist.mp4")
	writeInspectMediaFile(t, playlist, []byte("#EXTM3U\nhttps://example.invalid/clip.mp4\n"))
	f := openVideoFixture(t, playlist)
	if _, err := ReadVideo(t.Context(), f, nil); !errors.Is(err, ErrVideoUnavailable) {
		t.Fatalf("did not reject an unsupported local container: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ReadVideo(ctx, f, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled read returned %v", err)
	}
}

func openVideoFixture(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func readVideoFixture(t *testing.T, f *os.File, wire string) core.ToolOutput {
	t.Helper()
	var req VideoRequest
	if err := json.Unmarshal([]byte(wire), &req); err != nil {
		t.Fatal(err)
	}
	out, err := ReadVideo(t.Context(), f, &req)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
