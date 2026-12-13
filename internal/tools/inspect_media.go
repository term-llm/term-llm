package tools

import (
	"context"
	"os"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/tools/localmedia"
)

func NewInspectMediaTool(approval *ApprovalManager, configs ...*ToolConfig) *localmedia.InspectTool {
	return localmedia.NewInspectTool(inspectMediaApproval{approval, optionalToolConfig(configs)})
}

type inspectMediaApproval struct {
	approval *ApprovalManager
	config   *ToolConfig
}

func (bind inspectMediaApproval) ApprovalError(err error) core.ToolOutput {
	return pathApprovalErrorOutput("", err)
}

func (bind inspectMediaApproval) ApproveFile(ctx context.Context, requested string) (string, os.FileInfo, error) {
	if bind.approval == nil {
		return "", nil, NewToolError(ErrPermissionDenied, "inspect_media requires a read approval manager")
	}
	path, err := resolveToolPathWithConfig(requested, false, bind.config)
	if err != nil {
		return "", nil, err
	}
	if !localmedia.IsLocalPath(path) {
		return "", nil, NewToolError(ErrInvalidParams, "media must resolve to a local file")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", nil, NewToolError(ErrInvalidParams, "media path must be a regular file")
	}
	outcome, err := bind.approval.CheckPathApprovalWithContext(ctx, InspectMediaToolName, path,
		requested+" (read-only; requested samples are sent to the model)", false)
	if err != nil {
		return "", nil, err
	}
	switch outcome {
	case ProceedOnce, ProceedAlways, ProceedAlwaysAndSave:
		return path, info, nil
	default:
		return "", nil, NewToolError(ErrPermissionDenied, "inspect_media read denied")
	}
}
