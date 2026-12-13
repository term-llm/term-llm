package uploadstore

import (
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/term-llm/term-llm/internal/appdata"
	"github.com/term-llm/term-llm/internal/llm/core"
)

// PartsJSONForStorage serializes transcript parts with storage-safe media.
func PartsJSONForStorage(parts []core.Part, stripImageBase64 bool) (string, error) {
	parts, err := audioPartsForStorage(parts)
	if err != nil {
		return "", err
	}
	if stripImageBase64 {
		parts = partsForStorage(parts)
	}
	data, err := json.Marshal(parts)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func partsForStorage(parts []core.Part) []core.Part {
	var out []core.Part
	for i, part := range parts {
		if part.Type == core.PartImage && isUploadPath(part.ImagePath) && part.ImageData != nil && strings.TrimSpace(part.ImageData.Base64) != "" {
			if out == nil {
				out = append([]core.Part(nil), parts[:i]...)
			}
			copyPart := part
			imageData := *part.ImageData
			imageData.Base64 = ""
			copyPart.ImageData = &imageData
			out = append(out, copyPart)
			continue
		}
		if out != nil {
			out = append(out, part)
		}
	}
	if out != nil {
		return out
	}
	return parts
}

func isUploadPath(path string) bool {
	dataDir, err := appdata.GetDataDir()
	if err != nil {
		return false
	}
	uploadsDir := filepath.Join(dataDir, "uploads")
	uploadsDir, err = filepath.EvalSymlinks(uploadsDir)
	if err != nil {
		return false
	}
	path, err = filepath.EvalSymlinks(strings.TrimSpace(path))
	if err != nil {
		return false
	}
	if path == uploadsDir {
		return false
	}
	return strings.HasPrefix(path, uploadsDir+string(filepath.Separator))
}
