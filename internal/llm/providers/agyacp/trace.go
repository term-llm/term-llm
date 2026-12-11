package agyacp

import (
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

func trace(req core.Request, method string) {
	if req.Debug || req.DebugRaw {
		runtimeoutput.Printf("[agy ACP] %s\n", method)
	}
}
