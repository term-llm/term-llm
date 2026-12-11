package providerspec

// ManagedHeaders lists protocol-specific fields that cannot be set by an
// endpoint's extra headers. Common framing and Authorization are protected by
// providerhttp. Returning a new slice keeps the list safe for callers to extend.
func ManagedHeaders(kind Type) []string {
	switch kind {
	case TypeAnthropic, TypeBedrock:
		return []string{"X-Api-Key", "Anthropic-Version"}
	case TypeGemini:
		return []string{"X-Goog-Api-Key", "X-Goog-User-Project", "X-Goog-Api-Client"}
	case TypeOpenRouter:
		return []string{"HTTP-Referer", "X-Title"}
	case TypeOpenAI:
		return []string{"Session-Id"}
	case TypeChatGPT:
		return []string{"ChatGPT-Account-ID", "Originator", "OpenAI-Beta", "OpenAI-Alpha", "Session-Id", "X-Session-Id"}
	case TypeGrok:
		return []string{"OpenAI-Beta", "Session-Id", "X-Userid", "X-Xai-Token-Auth", "X-AuthenticateResponse",
			"X-Grok-User-Id", "X-Grok-Client-Mode", "X-Grok-Client-Version", "X-Grok-Client-Identifier", "X-Grok-Model-Override", "X-Grok-Req-Id", "X-Grok-Conv-Id", "X-Grok-Session-Id"}
	case TypeCopilot:
		return []string{"OpenAI-Beta", "Session-Id", "Copilot-Integration-Id", "Editor-Version", "Editor-Plugin-Version", "OpenAI-Intent", "X-GitHub-Api-Version", "Copilot-Vision-Request"}
	case TypeOpenCodeGo:
		return []string{"X-OpenCode-Client", "X-OpenCode-Session", "X-Api-Key", "X-Goog-Api-Key", "X-Goog-User-Project", "X-Goog-Api-Client",
			"Anthropic-Version", "OpenAI-Beta", "Session-Id"}
	case "flux":
		return []string{"X-Key"}
	case "elevenlabs":
		return []string{"Xi-Api-Key"}
	default:
		return nil
	}
}
