package proxy

import (
	"slices"
	"strings"
	"switchai/config"
)

// Only inspect typed content blocks. Tool arguments, JSON schemas, file
// names and arbitrary strings must never be mistaken for media requests.
func permitsContent(profile config.ModelProfile, raw any) bool {
	if text, ok := raw.(string); ok {
		return text == "" || profile.Accepts("text")
	}
	for _, v := range asSlice(raw) {
		if _, ok := v.(string); ok {
			if !profile.Accepts("text") {
				return false
			}
			continue
		}
		block := asMap(v)
		var kind string
		switch asString(block["type"]) {
		case "text", "input_text", "output_text":
			kind = "text"
		case "audio", "audio_url", "input_audio":
			kind = "audio"
		case "video", "video_url", "input_video":
			kind = "video"
		case "file", "input_file", "document":
			kind = "file"
		case "function_call_output", "custom_tool_call_output":
			if !permitsContent(profile, block["output"]) {
				return false
			}
		case "message", "tool_result", "":
			if !permitsContent(profile, block["content"]) {
				return false
			}
		}
		if kind != "" && !profile.Accepts(kind) {
			return false
		}
	}
	return true
}

func (in *gatewayInput) modalityRestriction(profile config.ModelProfile) string {
	if len(profile.InputModalities) > 0 {
		if in.images > 0 && !profile.Accepts("image") {
			return "input_modality"
		}
		for _, field := range []string{"messages", "input", "system", "instructions"} {
			if !permitsContent(profile, in.payload[field]) {
				return "input_modality"
			}
		}
	}
	if len(profile.OutputModalities) > 0 {
		output := asSlice(in.payload["modalities"])
		if len(output) == 0 {
			output = asSlice(in.payload["output_modalities"])
		}
		if len(output) == 0 && !profile.Produces("text") {
			return "output_modality"
		}
		for _, v := range output {
			if !profile.Produces(strings.ToLower(asString(v))) {
				return "output_modality"
			}
		}
	}
	return ""
}

// Windows describe the primary. Supplement its declared modalities with
// those reachable via enabled backups, without exposing upstream names.
// Leave unconfigured groups unspecified so legacy clients see no change.
func aliasProfile(providers map[string]config.Provider, m config.ModelMapping, path string) config.ModelProfile {
	p := providers[m.ProviderID]
	profile, ok := p.Capabilities.Models.Lookup(m.ProviderModel)
	inputs, outputs := len(profile.InputModalities) > 0, len(profile.OutputModalities) > 0
	if !ok {
		return profile
	}
	direct := m.FallbackEnabled && m.FallbackOnImage
	if direct || p.Capabilities.TextOnly || profile.TextOnly {
		profile.InputModalities = slices.DeleteFunc(profile.InputModalities, func(kind string) bool { return kind == "image" })
	}
	for _, target := range m.Fallbacks() {
		backup := providers[target.ProviderID]
		if target.Disabled || !backup.IsActive || !backup.SupportsEndpoint(path) {
			continue
		}
		alt := backup.Capabilities.ForModel(target.Model)
		profile.NoTools = profile.NoTools && alt.NoTools
		profile.NoStream = profile.NoStream && alt.NoStream
		profile.TextOnly = profile.TextOnly && (target.TextOnly || alt.TextOnly)
		if inputs {
			noImage := target.TextOnly || alt.TextOnly
			// Existing explicit vision routes may predate model profiles.
			if direct && len(alt.InputModalities) == 0 {
				alt.InputModalities = []string{"image"}
			}
			for _, kind := range alt.InputModalities {
				if kind == "image" && noImage || slices.Contains(profile.InputModalities, kind) {
					continue
				}
				profile.InputModalities = append(profile.InputModalities, kind)
			}
		}
		if outputs {
			for _, kind := range alt.OutputModalities {
				if !slices.Contains(profile.OutputModalities, kind) {
					profile.OutputModalities = append(profile.OutputModalities, kind)
				}
			}
		}
	}
	return profile
}
