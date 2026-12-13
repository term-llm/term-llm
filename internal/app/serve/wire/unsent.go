package wire

import (
	"errors"
	"net/http"
	"path/filepath"

	"github.com/term-llm/term-llm/internal/app/uploads"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
)

// Recovery never dispatches input. The browser can request the rich payload
// explicitly, without putting file bytes or local paths in every state poll.
func UnsentSteering(w http.ResponseWriter, r *http.Request, storeBase session.Store, sid, id string, discarded func()) {
	store, ok := session.AsUnsentSteeringStore(storeBase)
	if !ok || id == "" {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodDelete:
		if err := store.DeleteUnsentSteering(r.Context(), sid, id); errors.Is(err, session.ErrSteeringConflict) {
			http.NotFound(w, r)
			return
		} else if err != nil {
			WriteOpenAIError(w, 500, "server_error", "could not discard unsent guidance")
			return
		}
		discarded()
		WriteJSON(w, 200, map[string]any{"discarded": true})
	case http.MethodGet:
		entries, err := store.ListUnsentSteering(r.Context(), sid)
		if err != nil {
			WriteOpenAIError(w, 500, "server_error", "could not load unsent guidance")
			return
		}
		for _, entry := range entries {
			if entry.ID != id {
				continue
			}
			parts, err := unsentInput(entry.Message)
			if err != nil {
				WriteOpenAIError(w, 409, "attachment_unavailable", err.Error())
				return
			}
			WriteJSON(w, 200, map[string]any{"text": entry.DisplayText, "content": parts})
			return
		}
		http.NotFound(w, r)
	default:
		w.Header().Set("Allow", "GET, DELETE")
		WriteOpenAIError(w, 405, "invalid_request_error", "GET or DELETE required")
	}
}

func unsentInput(message core.Message) ([]map[string]any, error) {
	parts := make([]map[string]any, 0, len(message.Parts))
	for _, part := range message.Parts {
		var input map[string]any
		switch part.Type {
		case core.PartText:
			text := part.Text
			if part.PromptExcerpt != nil {
				text = *part.PromptExcerpt
			}
			input = map[string]any{"type": "input_text", "text": text}
		case core.PartDiffComment:
			input = map[string]any{"type": "diff_comment", "diff_comment": part.DiffComment}
		case core.PartFile, core.PartImage:
			path := part.FilePath
			if part.Type == core.PartImage {
				path = part.ImagePath
			}
			id := filepath.Base(path)
			switch {
			case uploads.IsReferenceID(id):
				input = map[string]any{"type": "input_upload", "upload_id": id}
			case part.ImageData != nil && part.ImageData.Base64 != "":
				input = map[string]any{"type": "input_image", "image_url": "data:" + part.ImageData.MediaType + ";base64," + part.ImageData.Base64}
			case part.FileData != nil && part.FileData.Base64 != "":
				input = map[string]any{"type": "input_file", "filename": part.FileData.Filename, "file_data": "data:" + part.FileData.MediaType + ";base64," + part.FileData.Base64}
			default:
				return nil, errors.New("original attachment unavailable; guidance is still unsent")
			}
		default:
			continue
		}
		parts = append(parts, input)
	}
	return parts, nil
}
