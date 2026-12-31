import type { ToolCall } from './types';

export interface ToolSegment {
  tools: ToolCall[];
  images: string[];
}

function viewedImages(tool: ToolCall): string[] {
  if (tool.name !== 'view_image' || tool.parentToolCallId) return [];
  const ordered = (tool.contentParts || []).flatMap((part) =>
    part.type === 'image' && part.url ? [part.url] : [],
  );
  return ordered.length ? ordered : tool.images || [];
}

export function withoutViewedImages(tool: ToolCall): ToolCall {
  if (!viewedImages(tool).length) return tool;
  return {
    ...tool,
    images: undefined,
    contentParts: tool.contentParts?.filter((part) => part.type !== 'image'),
  };
}

export function toolSegments(tools: ToolCall[]): ToolSegment[] {
  const segments: ToolSegment[] = [];
  for (const tool of tools) {
    let segment = segments.at(-1);
    if (!segment || (segment.images.length && tool.name !== 'view_image'))
      segments.push((segment = { tools: [], images: [] }));
    segment.tools.push(tool);
    segment.images.push(...viewedImages(tool));
  }
  return segments;
}
