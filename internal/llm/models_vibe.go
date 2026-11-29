package llm

// vibeBinModels is the offline fallback for the aliases the Mistral Vibe CLI
// offers a Vibe subscription. The account's live catalog is listed by
// vibe-acp (VibeBinProvider.ListModels) and cached; it takes precedence over
// this list whenever available, and vibe-bin reports the live list when a
// requested alias is not offered.
var vibeBinModels = []ModelEntry{
	{ID: "mistral-large-4-0"},
	{ID: "mistral-medium-latest"},
	{ID: "zai-glm-5-3"},
	{ID: "zai-glm-5-3-flash"},
	{ID: "deepseek-v4-1-flash-1017"},
}

func init() { ProviderModels["vibe-bin"] = vibeBinModels }
