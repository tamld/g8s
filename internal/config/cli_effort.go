package config

import "strings"

// CLIEffortStyle checks the operator's model and provider before falling
// back to the repository catalog. Some CLI callers only have a provider name.
func (p ProviderEntry) CLIEffortStyle(model string) string {
	if len(p.Models) == 0 && p.EffortStyle == "" {
		if file, err := LoadProvidersConfig(); err == nil {
			if entry, ok := file.FindProvider(p.Name); ok {
				p = *entry
			}
		}
	}
	base, _, _ := strings.Cut(model, "#")
	if style := p.modelEffortStyle(model, base); style != "" {
		return style
	}
	cat, err := LoadDefaultCatalog()
	if err != nil {
		return ""
	}
	prov, ok := cat.FindProvider(p.Name)
	if !ok && strings.EqualFold(p.Name, "codex") {
		prov, _ = cat.FindProvider("openai")
	}
	if m, found := prov.FindModel(base); found && m.EffortStyle != "" {
		return m.EffortStyle
	}
	return prov.EffortStyle
}

func (p ProviderEntry) modelEffortStyle(model, base string) string {
	style := p.EffortStyle
	for _, m := range p.Models {
		if m.EffortStyle == "" {
			continue
		}
		switch {
		case strings.EqualFold(m.ID, model), strings.EqualFold(m.ID, base):
			return m.EffortStyle
		case m.EffortStyle == EffortStyleBakedName && strings.EqualFold(bakedBase(m.ID), bakedBase(base)):
			style = EffortStyleBakedName
		case style != EffortStyleBakedName && strings.HasSuffix(m.ID, "*") && strings.HasPrefix(strings.ToLower(base), strings.ToLower(strings.TrimSuffix(m.ID, "*"))):
			style = m.EffortStyle
		}
	}
	return style
}

// Submit can realign a baked model to a sibling level before dispatch.
func bakedBase(id string) string {
	if i := strings.LastIndexByte(id, '-'); i >= 0 && (id[i+1:] == "{effort}" || IsValidEffortLevel(id[i+1:])) {
		return id[:i]
	}
	return id
}
