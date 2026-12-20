package opensearch

import (
	"context"
	"net/url"
	"time"

	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/logs/source"
)

// A new index rolling into the pattern may carry a field the old ones did not.
const fieldTypeTTL = 15 * time.Minute

// _field_caps type for the indices of the pattern that lack the field.
const unmappedType = "unmapped"

// A type mapped with index: false; a query on it fails instead of matching nothing.
const unsearchableType = "unsearchable"

type fieldTypeEntry struct {
	types map[string][]string
	at    time.Time
}

// An unreadable mapping narrows nothing: a phrase sent to a keyword field matches
// no record, and a silently empty answer is worse than a large scan.
// Terms go as a whole or not at all.
func (p *Provider) Narrow(ctx context.Context, sp source.StreamParams) source.Narrowed {
	out := source.Narrowed{ //nolint:exhaustruct
		Filter: source.Filter{ //nolint:exhaustruct
			Severities: sp.Filter.Severities,
			Host:       sp.Filter.Host,
		},
		TextSkip: source.SkipText(sp.Filter, source.TextSkipUnsupported),
	}

	if len(sp.Filter.Terms) > 0 {
		out.TextSkip = source.TextSkipMapping
	}

	def, ok := p.streams[sp.Stream]
	if !ok || (sp.Filter.QueryID == nil && len(sp.Filter.Words) == 0 && len(sp.Filter.Terms) == 0) {
		return out
	}

	index, err := expandIndex(def.index, source.TemplateData{Cluster: sp.Cluster.Name.String()})
	if err != nil {
		return out
	}

	types := p.fieldTypes(ctx, index)
	if types == nil {
		return out
	}

	fm := def.fields

	if sp.Filter.QueryID != nil && fm.QueryID != "" && exact(types, fm.Keyword(fm.QueryID)) {
		out.QueryID = sp.Filter.QueryID
	}

	if !fullyAnalyzed(types, fm.Text) {
		return out
	}

	out.Words = sp.Filter.Words

	if len(sp.Filter.Terms) > 0 {
		out.Terms = sp.Filter.Terms
		out.TextSkip = source.TextSkipNone
	}

	return out
}

// A phrase sent to an index that maps the field as a keyword matches nothing there.
func fullyAnalyzed(types map[string][]string, field string) bool {
	if len(types[field]) == 0 {
		return false
	}

	for _, t := range types[field] {
		if !analyzedType(t) {
			return false
		}
	}

	return true
}

func analyzedType(t string) bool {
	return t == "text" || t == "match_only_text"
}

// An index without the field answers nothing for a term, hence include_unmapped
// in fieldCaps.
func exact(types map[string][]string, field string) bool {
	if len(types[field]) == 0 {
		return false
	}

	for _, t := range types[field] {
		if t == unmappedType || t == unsearchableType || analyzedType(t) {
			return false
		}
	}

	return true
}

func (p *Provider) fieldTypes(ctx context.Context, index string) map[string][]string {
	if v, ok := p.fieldTypeCache.Load(index); ok {
		if e, valid := v.(fieldTypeEntry); valid && time.Since(e.at) < fieldTypeTTL {
			return e.types
		}
	}

	caps, err := p.fieldCaps(ctx, index)
	if err != nil {
		p.logger.Warn("opensearch: field mapping unavailable, scan not narrowed",
			zap.String("index", index), zap.Error(err))

		return nil
	}

	types := fieldTypesOf(caps)
	p.fieldTypeCache.Store(index, fieldTypeEntry{types: types, at: time.Now()})

	return types
}

func fieldTypesOf(caps fieldCapsResponse) map[string][]string {
	types := make(map[string][]string, len(caps.Fields))

	for field, byType := range caps.Fields {
		names := make([]string, 0, len(byType))
		for name, c := range byType {
			if !c.Searchable && name != unmappedType {
				name = unsearchableType
			}

			names = append(names, name)
		}

		types[field] = names
	}

	return types
}

func (p *Provider) fieldCaps(ctx context.Context, index string) (fieldCapsResponse, error) {
	var caps fieldCapsResponse

	err := p.client.JSON(ctx, "GET",
		"/"+url.PathEscape(index)+"/_field_caps?fields=*&include_unmapped=true", nil, &caps)

	return caps, err
}
