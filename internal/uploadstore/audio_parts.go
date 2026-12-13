package uploadstore

import (
	"context"
	"fmt"
	"slices"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// audioPartsForStorage keeps approval IDs and metadata in the transcript, not
// audio bytes. Tool recordings retain their original position and use a private
// shared blob across active copies, compacted archives and branched sessions.
func audioPartsForStorage(parts []core.Part) ([]core.Part, error) {
	var out []core.Part
	for i, original := range parts {
		part, changed, err := audioPartForStorage(original)
		if err != nil {
			return nil, err
		}
		if changed {
			if out == nil {
				out = slices.Clone(parts)
			}
			out[i] = part
		}
	}
	if out == nil {
		return parts, nil
	}
	return out, nil
}

func audioPartForStorage(part core.Part) (core.Part, bool, error) {
	if core.IsAudioFilePart(part) && part.FileData.Base64 != "" {
		file := *part.FileData
		file.Base64 = ""
		part.FileData = &file
		return part, true, nil
	}
	if part.Type != core.PartToolResult || part.ToolResult == nil {
		return part, false, nil
	}
	var copyParts []core.ToolContentPart
	for i, item := range part.ToolResult.ContentParts {
		if item.Type != core.ToolContentPartAudioData || item.AudioData == nil || item.AudioData.Base64 == "" {
			continue
		}
		if copyParts == nil {
			copyParts = slices.Clone(part.ToolResult.ContentParts)
		}
		stored, err := storeToolAudio(*item.AudioData)
		if err != nil {
			return core.Part{}, false, err
		}
		copyParts[i].AudioData = &stored
	}
	if copyParts == nil {
		return part, false, nil
	}
	result := *part.ToolResult
	result.ContentParts = copyParts
	part.ToolResult = &result
	return part, true, nil
}

func storeToolAudio(audio core.ToolAudioData) (core.ToolAudioData, error) {
	raw, err := core.DecodeAudioBase64(audio.Base64, core.MaxInputAudioBytes)
	var duration int64
	if err == nil {
		raw, duration, err = core.PrepareAudio(context.Background(), audio.MediaType, raw, core.MaxInputAudioBytes)
	}
	audio.Base64, audio.BlobID = "", ""
	audio.DurationMS, audio.SizeBytes = 0, 0
	if err != nil {
		// Retain the position but never persist malformed payloads. Replay will
		// give the model an unavailable-media notice rather than a transcript.
		return audio, nil
	}
	id, err := StoreAudioBlob(raw)
	if err != nil {
		return audio, fmt.Errorf("store tool recording: %w", err)
	}
	audio.BlobID = id
	audio.MediaType = core.WAVMediaType
	audio.DurationMS, audio.SizeBytes = duration, int64(len(raw))
	return audio, nil
}
