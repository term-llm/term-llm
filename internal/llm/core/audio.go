package core

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"mime"
	"strings"
)

const (
	WAVMediaType             = "audio/wav"
	MaxAudioDurationMS int64 = 20 * 60 * 1000
	MaxInputAudioBytes       = 64 << 20

	AudioUnsupportedNotice = "[Recording omitted: native audio is unavailable in this input. No transcript was provided.]"
	AudioUnavailableNotice = "[Recording omitted: earlier audio is unavailable, invalid or over the request limit. No transcript was provided.]"
)

// AudioMediaType canonicalizes recording labels independently of document policy.
func AudioMediaType(mediaType string) string {
	mt, _, _ := mime.ParseMediaType(mediaType)
	switch mt {
	case "audio/wave", "audio/x-wav", "audio/vnd.wave", "audio/x-pn-wav":
		return WAVMediaType
	case "audio/mp3", "audio/x-mp3", "audio/x-mpeg":
		return "audio/mpeg"
	case "audio/m4a", "audio/x-m4a":
		return "audio/mp4"
	case "audio/x-ogg", "application/ogg", "audio/opus":
		return "audio/ogg"
	}
	if strings.HasPrefix(mt, "audio/") {
		return mt
	}
	return ""
}

func IsAudioFilePart(part Part) bool {
	return part.Type == PartFile && part.FileData != nil && AudioMediaType(part.FileData.MediaType) != ""
}

// HasWAVHeader recognizes a candidate WAV; validation requires the complete file.
func HasWAVHeader(raw []byte) bool {
	return len(raw) >= 12 && string(raw[:4]) == "RIFF" && string(raw[8:12]) == "WAVE"
}

var errInvalidWAV = errors.New("invalid WAV recording")

// WAVDurationMS validates a bounded RIFF/WAVE container carrying uncompressed
// PCM or IEEE float samples. Duration is computed from actual frames, not a
// caller-supplied duration, chunk offset, or byte-rate hint.
func WAVDurationMS(raw []byte) (int64, error) {
	if !HasWAVHeader(raw) || int64(binary.LittleEndian.Uint32(raw[4:8]))+8 != int64(len(raw)) {
		return 0, errInvalidWAV
	}
	var rate, align, samples int64
	for chunks := raw[12:]; len(chunks) > 0; {
		if len(chunks) < 8 {
			return 0, errInvalidWAV
		}
		n := int64(binary.LittleEndian.Uint32(chunks[4:8]))
		end := 8 + n + n%2
		if end > int64(len(chunks)) {
			return 0, errInvalidWAV
		}
		switch string(chunks[:4]) {
		case "fmt ":
			if rate != 0 {
				return 0, errInvalidWAV
			}
			rate, align = wavFormat(chunks[8 : 8+n])
			if rate == 0 {
				return 0, errors.New("unsupported WAV encoding: use uncompressed PCM or IEEE float WAV")
			}
		case "data":
			if align == 0 || samples != 0 || n == 0 || n%align != 0 {
				return 0, errInvalidWAV
			}
			samples = n / align
		}
		chunks = chunks[end:]
	}
	if samples == 0 {
		return 0, errInvalidWAV
	}
	duration := (samples*1000 + rate - 1) / rate
	if duration > MaxAudioDurationMS {
		return 0, errAudioDurationLimit
	}
	return duration, nil
}

func wavFormat(fmtChunk []byte) (rate, align int64) {
	if len(fmtChunk) < 16 {
		return 0, 0
	}
	format := binary.LittleEndian.Uint16(fmtChunk[0:2])
	channels := int64(binary.LittleEndian.Uint16(fmtChunk[2:4]))
	rate = int64(binary.LittleEndian.Uint32(fmtChunk[4:8]))
	byteRate := int64(binary.LittleEndian.Uint32(fmtChunk[8:12]))
	align = int64(binary.LittleEndian.Uint16(fmtChunk[12:14]))
	bits := int64(binary.LittleEndian.Uint16(fmtChunk[14:16]))
	if format == 0xfffe && len(fmtChunk) >= 40 && string(fmtChunk[26:40]) == "\x00\x00\x00\x00\x10\x00\x80\x00\x00\xaa\x00\x38\x9b\x71" {
		format = binary.LittleEndian.Uint16(fmtChunk[24:26])
	}
	if !wavSampleEncoding(format, bits) || rate == 0 || channels == 0 || align != channels*bits/8 || byteRate != rate*align {
		return 0, 0
	}
	return rate, align
}

func wavSampleEncoding(format uint16, bits int64) bool {
	switch format {
	case 1:
		return bits == 8 || bits == 16 || bits == 24 || bits == 32
	case 3:
		return bits == 32 || bits == 64
	default:
		return false
	}
}

// DecodeAudioBase64 bounds decoded allocation before validating the encoding.
func DecodeAudioBase64(encoded string, maxBytes int64) ([]byte, error) {
	if encoded == "" || strings.ContainsAny(encoded, "\r\n") || len(encoded)%4 != 0 {
		return nil, errors.New("invalid audio base64")
	}
	decodedSize := int64(base64.StdEncoding.DecodedLen(len(encoded)))
	if strings.HasSuffix(encoded, "=") {
		decodedSize--
	}
	if strings.HasSuffix(encoded, "==") {
		decodedSize--
	}
	if decodedSize > maxBytes {
		return nil, fmt.Errorf("%w (%d bytes remaining)", ErrAudioByteLimit, maxBytes)
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return nil, errors.New("invalid audio base64")
	}
	return raw, nil
}

// EstimateAudioTokens charges approximately 10 context tokens per second. It
// is only a context estimate, not a billable usage estimate.
func EstimateAudioTokens(durationMS int64) int {
	if durationMS <= 0 {
		return 0
	}
	return int((min(durationMS, MaxAudioDurationMS) + 99) / 100)
}

// EstimatePartAudioTokens accounts for prompt and tool audio by duration only.
func EstimatePartAudioTokens(part Part) int {
	if IsAudioFilePart(part) {
		return EstimateAudioTokens(part.FileData.DurationMS)
	}
	total := 0
	if part.Type == PartToolResult && part.ToolResult != nil {
		for _, item := range part.ToolResult.ContentParts {
			if item.Type == ToolContentPartAudioData && item.AudioData != nil {
				total += EstimateAudioTokens(item.AudioData.DurationMS)
			}
		}
	}
	return total
}

// DisplayToolContentParts excludes model-only audio from events, displays and
// any consumers that serialize the event independently of the transcript.
func DisplayToolContentParts(parts []ToolContentPart) []ToolContentPart {
	for i, part := range parts {
		if part.Type == ToolContentPartAudioData {
			out := append([]ToolContentPart(nil), parts[:i]...)
			for _, next := range parts[i+1:] {
				if next.Type != ToolContentPartAudioData {
					out = append(out, next)
				}
			}
			return out
		}
	}
	return parts
}
