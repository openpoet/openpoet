package modelcatalog

// antigravityBundledModels is the Antigravity list shown before anyone asks
// agy for the account's own list (the reload button), so the picker is never
// empty and no form render starts agy. Taken from T3 Code's bundled model
// manifest (apps/server/src/provider/model-manifest.json, MIT, 2026-12-13),
// current models first. A model outside it is still accepted.
var antigravityBundledModels = []Model{
	{ID: "gemini-4-carbon", Label: "Gemini 4 Carbon"},
	{ID: "gemini-4-argon", Label: "Gemini 4 Argon"},
	{ID: "gemini-3.8-flash", Label: "Gemini 3.8 Flash"},
	{ID: "gemini-3.8-flash-high", Label: "Gemini 3.8 Flash (High)"},
	{ID: "gemini-3.8-flash-medium", Label: "Gemini 3.8 Flash (Medium)"},
	{ID: "gemini-3.8-flash-low", Label: "Gemini 3.8 Flash (Low)"},
	{ID: "gemini-3.7-flash-high", Label: "Gemini 3.7 Flash (High)", Description: "legacy"},
	{ID: "gemini-3.7-flash-medium", Label: "Gemini 3.7 Flash (Medium)", Description: "legacy"},
	{ID: "gemini-3.7-flash-low", Label: "Gemini 3.7 Flash (Low)", Description: "legacy"},
	{ID: "gemini-3.6-flash-high", Label: "Gemini 3.6 Flash (High)", Description: "legacy"},
	{ID: "gemini-3.6-flash-medium", Label: "Gemini 3.6 Flash (Medium)", Description: "legacy"},
	{ID: "gemini-3.6-flash-low", Label: "Gemini 3.6 Flash (Low)", Description: "legacy"},
	{ID: "gemini-pro-agent", Label: "Gemini 3.1 Pro (High)", Description: "legacy"},
	{ID: "gemini-3.1-pro-low", Label: "Gemini 3.1 Pro (Low)", Description: "legacy"},
}
