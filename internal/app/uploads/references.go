package uploads

import (
	"context"
	"io"

	"github.com/term-llm/term-llm/internal/uploadstore"
)

var (
	ErrUploadNotFound         = uploadstore.ErrUploadNotFound
	ErrInvalidUpload          = uploadstore.ErrInvalidUpload
	ErrUploadTooLarge         = uploadstore.ErrUploadTooLarge
	errUploadStoreUnavailable = uploadstore.ErrUploadStoreUnavailable
)

// Reference is immutable metadata for a completed upload.
type Reference = uploadstore.Reference

func ValidateMetadata(filename, mediaType string) error {
	return uploadstore.ValidateMetadata(filename, mediaType)
}

func IsReferenceID(id string) bool { return uploadstore.IsReferenceID(id) }

func StoreReference(ctx context.Context, filename, mediaType string, body io.Reader) (Reference, error) {
	return uploadstore.StoreReference(ctx, filename, mediaType, body, NormalizeMediaType)
}

func ResolveReference(id string) (Reference, string, []byte, error) {
	return uploadstore.ResolveReference(id)
}

func LookupReference(id string) (Reference, error) { return uploadstore.LookupReference(id) }
