package core

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWAVValidation(t *testing.T) {
	good := wrapPCM16AsWAV(make([]byte, pcmBytesPerSecond/2))
	if duration, err := WAVDurationMS(good); err != nil || duration != 500 {
		t.Fatalf("duration = %d, error = %v", duration, err)
	}
	for _, tc := range []struct {
		name string
		edit func([]byte) []byte
	}{
		{"trailing data", func(b []byte) []byte { return append(b, 1) }},
		{"truncated", func(b []byte) []byte { return b[:len(b)-1] }},
		{"oversized chunk", func(b []byte) []byte { binary.LittleEndian.PutUint32(b[40:44], 0xffffffff); return b }},
		{"incorrect byte rate", func(b []byte) []byte { binary.LittleEndian.PutUint32(b[28:32], 1); return b }},
		{"unrecognized sample encoding", func(b []byte) []byte { binary.LittleEndian.PutUint16(b[20:22], 17); return b }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := WAVDurationMS(tc.edit(bytes.Clone(good))); err == nil {
				t.Fatal("malformed WAV accepted")
			}
		})
	}
	encoded := base64.StdEncoding.EncodeToString(good)
	if _, err := DecodeAudioBase64(encoded, int64(len(good)-1)); !errors.Is(err, ErrAudioByteLimit) {
		t.Fatalf("base64 size = %v", err)
	}
	if _, err := DecodeAudioBase64(encoded, int64(len(good))); err != nil {
		t.Fatalf("exact limit = %v", err)
	}
}

func TestPrepareCompressedRecordings(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("optional local ffmpeg is unavailable")
	}
	for _, tc := range []struct {
		filename, mediaType, encoder string
	}{
		{"clip.mp3", "audio/mp3", "libmp3lame"},
		{"clip.m4a", "audio/x-m4a", "aac"}, // Default FFmpeg container: moov follows mdat.
		{"clip.ogg", "application/ogg", "libvorbis"},
		{"clip.webm", "audio/webm", "libopus"},
	} {
		t.Run(tc.filename, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.filename)
			cmd := exec.Command(ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=700:sample_rate=48000", "-t", "0.25", "-c:a", tc.encoder, path)
			if output, err := cmd.CombinedOutput(); err != nil {
				if strings.Contains(string(output), "Unknown encoder") {
					t.Skipf("optional encoder %s unavailable", tc.encoder)
				}
				t.Fatalf("create fixture: %v, %s", err, output)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			report := filepath.Join(t.TempDir(), "ffmpeg-report.log")
			t.Setenv("FFREPORT", "file="+report+":level=32")
			if _, _, err := PrepareAudio(context.Background(), tc.mediaType, raw, 500); !errors.Is(err, ErrAudioByteLimit) {
				t.Fatalf("decoded PCM limit before caching = %v", err)
			}
			wave, duration, err := PrepareAudio(context.Background(), tc.mediaType, raw, MaxInputAudioBytes)
			if err != nil || duration < 200 || duration > 400 || !HasWAVHeader(wave) {
				t.Fatalf("compressed preprocess = %d ms, %v", duration, err)
			}
			actual, err := WAVDurationMS(wave)
			if err != nil || actual != duration || binary.LittleEndian.Uint32(wave[24:28]) != 24000 {
				t.Fatalf("normalized 24 kHz WAV duration = %d ms, %v", actual, err)
			}
			if _, err := os.Stat(report); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("FFREPORT environment leaked into decoder: %v", err)
			}
			wave[0] = 'X' // Returned byte slices must never mutate the process cache.
			if cached, ms, err := PrepareAudio(context.Background(), tc.mediaType, raw, MaxInputAudioBytes); err != nil || ms != duration || !HasWAVHeader(cached) {
				t.Fatalf("digest cache did not preserve a validated recording: %v", err)
			}
			if _, _, err := PrepareAudio(context.Background(), tc.mediaType, raw, int64(len(wave)-1)); !errors.Is(err, ErrAudioByteLimit) {
				t.Fatalf("decoded PCM limit after caching = %v", err)
			}
		})
	}
}

func TestPrepareAudioRejectsDisguisedPlaylistAndCancellation(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("optional local ffmpeg is unavailable")
	}
	playlist := []byte("#EXTM3U\nfile:///local/path.wav\n")
	if wav, _, err := PrepareAudio(context.Background(), "audio/mpeg", playlist, MaxInputAudioBytes); err == nil || wav != nil {
		t.Fatal("a playlist must not be decoded as a claimed MP3")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := PrepareAudio(ctx, "audio/mpeg", playlist, MaxInputAudioBytes); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled decode returned %v", err)
	}
}

func TestAudioOnlyWebMRequiresAllTrackDeclarations(t *testing.T) {
	// The segment can have an unknown size, as used by browser MediaRecorder.
	header := []byte{0x1a, 0x45, 0xdf, 0xa3, 0x87, 0x42, 0x82, 0x84, 'w', 'e', 'b', 'm', 0x18, 0x53, 0x80, 0x67, 0xff}
	trackID := []byte{0x16, 0x54, 0xae, 0x6b}
	audio := []byte{0xae, 0x83, 0x83, 0x81, 0x02}
	video := []byte{0xae, 0x83, 0x83, 0x81, 0x01}
	prefix := append(bytes.Clone(header), trackID...)
	good := append(append(bytes.Clone(prefix), 0x85), audio...)
	mixed := append(append(append(bytes.Clone(prefix), 0x8a), audio...), video...)
	if !IsAudioOnlyWebM(good) || IsAudioOnlyWebM(mixed) || IsAudioOnlyWebM(mixed[:len(good)]) {
		t.Fatal("WebM track detection could not distinguish audio-only from video or a truncated track table")
	}
}
