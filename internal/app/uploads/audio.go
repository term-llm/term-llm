package uploads

import (
	"context"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/uploadstore"
)

// StoreAudioPart stages an explicitly attached recording for durable replay.
func StoreAudioPart(ctx context.Context, filename, mediaType string, raw []byte) (core.Part, error) {
	return uploadstore.StoreAudioPart(ctx, filename, mediaType, raw)
}
