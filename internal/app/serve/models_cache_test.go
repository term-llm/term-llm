package serve

import (
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/modelcatalog"
	"github.com/term-llm/term-llm/internal/llm/core"
)

func (s *serveServer) setCachedModelsForProvider(name string, models []core.ModelInfo) {
	s.modelsCache.Store(name, models, time.Now(), modelcatalog.FreshFor(s.cfgRef, name))
}
