package lsp

import (
	"path"
	"sort"
	"strings"

	"github.com/braccae/code-sandbox/internal/config"
)

// ServerSpec describes a resolved language server entry.
type ServerSpec struct {
	Language   string
	Command    []string
	Extensions []string
	LanguageID string
}

// Registry resolves workspace file paths to language server specifications.
type Registry struct {
	byLang map[string]ServerSpec
	byExt  map[string]ServerSpec
}

// NewRegistry builds the effective language server registry from built-in defaults
// merged with optional admin overrides from cfg.LSP.Servers.
func NewRegistry(lspCfg *config.LSPConfig) *Registry {
	merged := config.DefaultLSPServers()
	if lspCfg != nil {
		for lang, override := range lspCfg.Servers {
			if override.Disabled {
				delete(merged, lang)
				continue
			}
			eff := merged[lang]
			if len(override.Command) > 0 {
				eff.Command = append([]string(nil), override.Command...)
			}
			if len(override.Extensions) > 0 {
				eff.Extensions = make([]string, 0, len(override.Extensions))
				for _, ext := range override.Extensions {
					eff.Extensions = append(eff.Extensions, strings.ToLower(strings.TrimSpace(ext)))
				}
			}
			if strings.TrimSpace(override.LanguageID) != "" {
				eff.LanguageID = strings.TrimSpace(override.LanguageID)
			}
			if eff.LanguageID == "" {
				eff.LanguageID = lang
			}
			merged[lang] = eff
		}
	}

	r := &Registry{
		byLang: make(map[string]ServerSpec, len(merged)),
		byExt:  make(map[string]ServerSpec),
	}
	for lang, sc := range merged {
		spec := ServerSpec{
			Language:   lang,
			Command:    append([]string(nil), sc.Command...),
			Extensions: append([]string(nil), sc.Extensions...),
			LanguageID: sc.LanguageID,
		}
		if spec.LanguageID == "" {
			spec.LanguageID = lang
		}
		r.byLang[lang] = spec
		for _, ext := range spec.Extensions {
			r.byExt[strings.ToLower(ext)] = spec
		}
	}
	return r
}

// ResolveFile returns the matching language server spec and LSP textDocument.languageId for relPath.
func (r *Registry) ResolveFile(relPath string) (ServerSpec, string, bool) {
	ext := strings.ToLower(path.Ext(relPath))
	if ext == "" {
		return ServerSpec{}, "", false
	}
	spec, ok := r.byExt[ext]
	if !ok {
		return ServerSpec{}, "", false
	}
	return spec, languageIDForExt(spec, ext), true
}

// Get returns a language server spec by language key.
func (r *Registry) Get(lang string) (ServerSpec, bool) {
	spec, ok := r.byLang[lang]
	return spec, ok
}

// Languages returns all enabled language keys sorted alphabetically.
func (r *Registry) Languages() []string {
	out := make([]string, 0, len(r.byLang))
	for k := range r.byLang {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func languageIDForExt(spec ServerSpec, ext string) string {
	switch ext {
	case ".tsx":
		return "typescriptreact"
	case ".jsx":
		return "javascriptreact"
	case ".js", ".mjs", ".cjs":
		return "javascript"
	case ".jsonc":
		return "jsonc"
	case ".sh", ".bash":
		return "shellscript"
	default:
		if spec.LanguageID != "" {
			return spec.LanguageID
		}
		return spec.Language
	}
}
