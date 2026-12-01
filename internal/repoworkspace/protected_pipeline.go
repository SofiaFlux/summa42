package repoworkspace

import (
	_ "embed"
	"encoding/json"
	"path"
	"path/filepath"
	"strings"
)

//go:embed protected_pipeline_paths.json
var protectedPipelineJSON []byte

type protectedPipelineSpec struct {
	Prefixes      []string `json:"prefixes"`
	Exact         []string `json:"exact"`
	BasenameGlobs []string `json:"basename_globs"`
}

var defaultProtectedPipelines = mustParseProtectedPipelineSpec(protectedPipelineJSON)

func mustParseProtectedPipelineSpec(raw []byte) protectedPipelineSpec {
	var spec protectedPipelineSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		panic("invalid embedded protected_pipeline_paths.json: " + err.Error())
	}
	return spec
}

// IsProtectedPipelinePath reports whether relPath matches built-in CI/pipeline
// definitions or any Project manifest pipeline_paths pattern (case-insensitive).
func IsProtectedPipelinePath(relPath string, extraPatterns []string) bool {
	norm := normalizePipelineMatchPath(relPath)
	if norm == "" || norm == "." {
		return false
	}
	base := path.Base(norm)
	for _, pref := range defaultProtectedPipelines.Prefixes {
		cleanPref := strings.ToLower(strings.TrimLeft(strings.TrimSpace(pref), "/"))
		if cleanPref != "" && strings.HasPrefix(norm, cleanPref) {
			return true
		}
	}
	for _, ex := range defaultProtectedPipelines.Exact {
		cleanEx := strings.ToLower(strings.TrimLeft(strings.TrimSpace(ex), "/"))
		if cleanEx != "" && (norm == cleanEx || base == cleanEx) {
			return true
		}
	}
	for _, glob := range defaultProtectedPipelines.BasenameGlobs {
		cleanGlob := strings.ToLower(strings.TrimSpace(glob))
		if cleanGlob != "" {
			if ok, _ := filepath.Match(cleanGlob, base); ok {
				return true
			}
		}
	}
	for _, pat := range extraPatterns {
		cleanPat := normalizePipelineMatchPath(pat)
		if cleanPat == "" {
			continue
		}
		origTrim := strings.ToLower(strings.TrimLeft(strings.ReplaceAll(strings.TrimSpace(pat), "\\", "/"), "/"))
		if strings.HasSuffix(origTrim, "/") {
			if strings.HasPrefix(norm, origTrim) {
				return true
			}
			continue
		}
		if strings.ContainsAny(cleanPat, "*?[") {
			if ok, _ := filepath.Match(cleanPat, norm); ok {
				return true
			}
			if !strings.Contains(cleanPat, "/") {
				if ok, _ := filepath.Match(cleanPat, base); ok {
					return true
				}
			}
			continue
		}
		if norm == cleanPat || strings.HasPrefix(norm, cleanPat+"/") {
			return true
		}
	}
	return false
}

func normalizePipelineMatchPath(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	p = strings.TrimLeft(p, "/")
	if p == "" {
		return ""
	}
	cleaned := path.Clean(p)
	return strings.ToLower(strings.TrimLeft(cleaned, "/"))
}
