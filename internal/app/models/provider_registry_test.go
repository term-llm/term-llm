package models

import (
	"testing"

	"github.com/term-llm/term-llm/internal/providerspec"
)

func TestModelListerRegistryComplete(t *testing.T) {
	t.Parallel()
	for _, spec := range providerspec.Types() {
		constructor := modelListerConstructors[spec.ModelListing]
		if spec.ListModels && constructor == nil {
			t.Errorf("%s supports model listing but has no constructor/behavior", spec.Type)
		}
		if !spec.ListModels && constructor != nil {
			t.Errorf("%s has a lister but listing is disabled", spec.Type)
		}
	}
	for kind := range modelListerConstructors {
		found := false
		for _, spec := range providerspec.Types() {
			found = found || spec.ModelListing == kind
		}
		if !found {
			t.Errorf("unused model-listing behavior %s", kind)
		}
	}
}
