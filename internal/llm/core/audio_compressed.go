package core

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"sync"
	"time"
)

// ErrAudioByteLimit distinguishes a logical request budget failure from an
// unavailable or malformed recording, especially during historical replay.
var ErrAudioByteLimit = errors.New("audio exceeds the decoded byte limit")

const (
	compressedAudioRate = 24000
	pcmBytesPerSecond   = compressedAudioRate * 2
	pcmWAVHeaderBytes   = 44
	maxAudioPCMBytes    = MaxAudioDurationMS / 1000 * pcmBytesPerSecond
	maxAudioCacheBytes  = MaxInputAudioBytes
	maxAudioCacheItems  = 32
	audioDecodeTimeout  = 30 * time.Second
)

var errAudioDurationLimit = errors.New("audio recording exceeds the 20-minute limit")

var audioDecodeSlots = make(chan struct{}, 2)

// PrepareAudio validates a recording and returns WAV suitable for native input.
// PCM/float WAV is checked in-process. Supported compressed containers decode to
// mono PCM16 at 24 kHz using a bounded, pipe-only local ffmpeg invocation.
func PrepareAudio(ctx context.Context, mediaType string, raw []byte, maxDecodedBytes int64) ([]byte, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	mediaType = AudioMediaType(mediaType)
	if mediaType == WAVMediaType {
		if int64(len(raw)) > maxDecodedBytes {
			return nil, 0, ErrAudioByteLimit
		}
		duration, err := WAVDurationMS(raw)
		return raw, duration, err
	}
	demuxer := audioDemuxer(mediaType)
	if demuxer == "" {
		return nil, 0, errors.New("unsupported audio format: use WAV, MP3, M4A, Ogg or audio WebM")
	}
	if len(raw) == 0 {
		return nil, 0, errors.New("empty audio recording")
	}
	if len(raw) > MaxInputAudioBytes || maxDecodedBytes <= pcmWAVHeaderBytes {
		return nil, 0, ErrAudioByteLimit
	}
	if mediaType == "audio/webm" && !IsAudioOnlyWebM(raw) {
		return nil, 0, errors.New("invalid WebM recording: attach a WebM with audio tracks only")
	}
	return prepareCompressedAudio(ctx, demuxer, raw, maxDecodedBytes)
}

func audioDemuxer(mediaType string) string {
	switch mediaType {
	case "audio/mpeg":
		return "mp3"
	case "audio/mp4":
		return "mov"
	case "audio/ogg":
		return "ogg"
	case "audio/webm", "audio/x-matroska":
		return "matroska"
	default:
		return ""
	}
}

func prepareCompressedAudio(ctx context.Context, demuxer string, raw []byte, maxBytes int64) ([]byte, int64, error) {
	key := preparedAudioKey{digest: sha256.Sum256(raw), demuxer: demuxer}
	if wav, duration, ok, err := preparedAudio.get(key, maxBytes); ok {
		return wav, duration, err
	}
	ctx, cancel := context.WithTimeout(ctx, audioDecodeTimeout)
	defer cancel()
	select {
	case audioDecodeSlots <- struct{}{}:
		defer func() { <-audioDecodeSlots }()
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
	if wav, duration, ok, err := preparedAudio.get(key, maxBytes); ok {
		return wav, duration, err
	}
	pcm, err := decodeCompressedAudio(ctx, cancel, demuxer, raw, maxBytes-pcmWAVHeaderBytes)
	if err != nil {
		return nil, 0, err
	}
	wav := wrapPCM16AsWAV(pcm)
	duration := (int64(len(pcm))*1000 + pcmBytesPerSecond - 1) / pcmBytesPerSecond
	preparedAudio.put(key, wav, duration)
	return wav, duration, nil
}

func decodeCompressedAudio(ctx context.Context, cancel context.CancelFunc, demuxer string, raw []byte, maxPCM int64) ([]byte, error) {
	// Do not auto-probe arbitrary formats (including playlists). The input
	// is always process stdin; MOV external data references are disabled.
	formatWhitelist := demuxer
	if demuxer == "matroska" {
		formatWhitelist = "matroska,webm"
	}
	protocols, input := "pipe", "pipe:0"
	if demuxer == "mov" {
		// Ordinary non-faststart M4A needs to seek back from a trailing moov.
		// FFmpeg's cache wraps only our bounded stdin, never a caller URL/path.
		protocols, input = "pipe,cache", "cache:pipe:0"
	}
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error", "-xerror", "-max_alloc", "67108864", "-filter_threads", "1", "-threads", "1",
		"-protocol_whitelist", protocols, "-format_whitelist", formatWhitelist, "-f", demuxer}
	if demuxer == "mov" {
		args = append(args, "-read_ahead_limit", "-1", "-enable_drefs", "0", "-use_absolute_path", "0")
	}
	args = append(args, "-i", input, "-map", "0:a:0", "-vn", "-sn", "-dn", "-ac", "1", "-ar", "24000", "-c:a", "pcm_s16le", "-f", "s16le", "pipe:1")
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	cmd.Env = audioDecoderEnv()
	cmd.Stdin = bytes.NewReader(raw)
	cmd.WaitDelay = time.Second
	limit := &audioPCMBuffer{maxBytes: min(maxPCM, maxAudioPCMBytes), cancel: cancel}
	cmd.Stdout = limit
	err := cmd.Run()
	if limit.full {
		if maxPCM < maxAudioPCMBytes {
			return nil, ErrAudioByteLimit
		}
		return nil, errAudioDurationLimit
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("decode compressed audio: %w", ctx.Err())
	}
	if errors.Is(err, exec.ErrNotFound) {
		return nil, errors.New("ffmpeg is required for compressed audio; install it or attach an uncompressed WAV")
	}
	if err != nil || limit.pcm.Len() == 0 || limit.pcm.Len()%2 != 0 {
		return nil, errors.New("cannot decode compressed audio recording")
	}
	return limit.pcm.Bytes(), nil
}

// Keep credentials, FFREPORT and FFmpeg configuration out of the decoder's
// environment. Temporary-directory hints are needed by its bounded seek cache.
func audioDecoderEnv() []string {
	env := []string{"LANG=C", "LC_ALL=C"}
	for _, key := range []string{"TMPDIR", "TEMP", "TMP", "SystemRoot"} {
		if value := os.Getenv(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env
}

type audioPCMBuffer struct {
	pcm      bytes.Buffer // Do not embed: io.Copy would bypass the capped Write via Buffer.ReadFrom.
	maxBytes int64
	cancel   context.CancelFunc
	full     bool
}

func (b *audioPCMBuffer) Write(p []byte) (int, error) {
	if int64(b.pcm.Len())+int64(len(p)) > b.maxBytes {
		b.full = true
		b.cancel()
		return 0, ErrAudioByteLimit
	}
	return b.pcm.Write(p)
}

func wrapPCM16AsWAV(pcm []byte) []byte {
	wav := make([]byte, pcmWAVHeaderBytes+len(pcm))
	copy(wav, "RIFF")
	binary.LittleEndian.PutUint32(wav[4:], uint32(len(wav)-8))
	copy(wav[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(wav[16:], 16)
	binary.LittleEndian.PutUint16(wav[20:], 1)
	binary.LittleEndian.PutUint16(wav[22:], 1)
	binary.LittleEndian.PutUint32(wav[24:], compressedAudioRate)
	binary.LittleEndian.PutUint32(wav[28:], pcmBytesPerSecond)
	binary.LittleEndian.PutUint16(wav[32:], 2)
	binary.LittleEndian.PutUint16(wav[34:], 16)
	copy(wav[36:], "data")
	binary.LittleEndian.PutUint32(wav[40:], uint32(len(pcm)))
	copy(wav[pcmWAVHeaderBytes:], pcm)
	return wav
}

type preparedAudioKey struct {
	digest  [sha256.Size]byte
	demuxer string
}

type preparedAudioEntry struct {
	key      preparedAudioKey
	wav      []byte
	duration int64
}

type preparedAudioCache struct {
	mu    sync.Mutex
	order list.List
	byKey map[preparedAudioKey]*list.Element
	bytes int
}

var preparedAudio = preparedAudioCache{byKey: make(map[preparedAudioKey]*list.Element)}

func (c *preparedAudioCache) get(key preparedAudioKey, maxBytes int64) ([]byte, int64, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem := c.byKey[key]
	if elem == nil {
		return nil, 0, false, nil
	}
	entry := elem.Value.(preparedAudioEntry)
	if int64(len(entry.wav)) > maxBytes {
		return nil, 0, true, ErrAudioByteLimit
	}
	c.order.MoveToFront(elem)
	return slices.Clone(entry.wav), entry.duration, true, nil
}

func (c *preparedAudioCache) put(key preparedAudioKey, wav []byte, duration int64) {
	if len(wav) > maxAudioCacheBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byKey[key] != nil {
		return
	}
	for len(c.byKey) >= maxAudioCacheItems || c.bytes+len(wav) > maxAudioCacheBytes {
		tail := c.order.Back()
		old := c.order.Remove(tail).(preparedAudioEntry)
		delete(c.byKey, old.key)
		c.bytes -= len(old.wav)
	}
	entry := preparedAudioEntry{key: key, wav: slices.Clone(wav), duration: duration}
	c.byKey[key] = c.order.PushFront(entry)
	c.bytes += len(wav)
}
