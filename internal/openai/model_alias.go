package openai

import (
	"context"
	"encoding/json"
	"strings"

	"bohrium-club-auto/internal/bohrium"
	"bohrium-club-auto/internal/config"
)

// modelAlias returns the ID a canonical SciX model is published under, or "" when the
// model keeps its own ID. Aliases only rename the gateway edge: every upstream call
// keeps the canonical model ID.
func (g *Gateway) modelAlias(canonicalID string) string {
	if g == nil || g.cfg == nil {
		return ""
	}
	return g.cfg.Get().Gateway.ModelAlias(canonicalID)
}

// canonicalModelID maps a requested model alias back to its canonical SciX ID.
func (g *Gateway) canonicalModelID(requested string) string {
	if g == nil || g.cfg == nil {
		return ""
	}
	return g.cfg.Get().Gateway.CanonicalModelID(requested)
}

// CanonicalModelID is the exported form used by the admin API to map a published alias
// back to the canonical settings key.
func (g *Gateway) CanonicalModelID(requested string) string {
	return g.canonicalModelID(requested)
}

// exposedModelID is the ID a model is listed and accepted under on /v1/*.
func (g *Gateway) exposedModelID(canonicalID string) string {
	if alias := g.modelAlias(canonicalID); alias != "" {
		return alias
	}
	return canonicalID
}

// canonicalHint resolves a requested model to the canonical ID for bookkeeping that must
// not depend on how the caller named the model (session bindings), falling back to the
// request itself when it names no configured alias.
func (g *Gateway) canonicalHint(requested string) string {
	if canonical := g.canonicalModelID(requested); canonical != "" {
		return canonical
	}
	return strings.TrimSpace(requested)
}

// findCatalogModel resolves a requested model ID against a catalog with an explicit
// precedence: an exact catalog ID always wins, then an exact configured alias, and only
// then the catalog's own display-name fallback. The alias stage is what keeps a published
// ID resolvable when another model happens to carry the same display name.
func (g *Gateway) findCatalogModel(cat *bohrium.SciXModelCatalog, requested string) (bohrium.SciXModel, bool) {
	if cat == nil {
		return bohrium.SciXModel{}, false
	}
	m, ok := cat.FindModel(requested)
	if ok && catalogIDMatches(requested, m.ID) {
		return m, true
	}
	if canonical := g.canonicalModelID(requested); canonical != "" {
		if aliased, aliasedOK := cat.FindModel(canonical); aliasedOK {
			return aliased, true
		}
	}
	return m, ok
}

// catalogIDMatches reports whether requested names the model by ID rather than by a
// display name, using the same normalization the alias table applies.
func catalogIDMatches(requested, modelID string) bool {
	if strings.TrimSpace(modelID) == "" {
		return false
	}
	return config.NormalizeModelID(requested) == config.NormalizeModelID(modelID)
}

// toOpenAIModelView renders a catalog model for /v1/models, publishing the configured
// alias as the model ID while keeping the human name from the catalog.
func (g *Gateway) toOpenAIModelView(m bohrium.SciXModel) OpenAIModel {
	out := toOpenAIModel(m)
	if alias := g.modelAlias(m.ID); alias != "" {
		out.ID = alias
	}
	return out
}

// keyAllowsCatalogModel checks the caller's model allowlist against both identities a
// client may legitimately use for this model. A published ID only extends the allowlist
// while it is unambiguous: an alias that also names another catalog model's ID belongs to
// that model, so it must not admit this one.
func (g *Gateway) keyAllowsCatalogModel(ctx context.Context, cat *bohrium.SciXModelCatalog, canonicalID string) bool {
	if keyAllowsModel(ctx, canonicalID) {
		return true
	}
	alias := g.modelAlias(canonicalID)
	if alias == "" {
		return false
	}
	if cat != nil {
		if other, ok := cat.FindModel(alias); ok && catalogIDMatches(alias, other.ID) &&
			config.NormalizeModelID(other.ID) != config.NormalizeModelID(canonicalID) {
			return false
		}
	}
	return keyAllowsModel(ctx, alias)
}

// clientModelID is the ID the gateway names back to this caller: the published alias,
// unless the caller addressed the model by its canonical ID itself (in which case echoing
// the ID it used is both truthful and unsurprising).
func (g *Gateway) clientModelID(requested, canonicalID string) string {
	if strings.TrimSpace(requested) != "" && catalogIDMatches(requested, canonicalID) {
		return canonicalID
	}
	return g.exposedModelID(canonicalID)
}

// exposeParsedChatModel rewrites the model of an already-parsed chat completion that the
// gateway is about to write, so the payload names the same ID `GET /v1/models` published.
func exposeParsedChatModel(resp *ChatCompletionResponse, clientModelID string) {
	if resp == nil || clientModelID == "" {
		return
	}
	resp.Model = clientModelID
}

// exposeResponseMapModel does the same for a Responses payload held as a map.
func exposeResponseMapModel(respMap map[string]any, clientModelID string) {
	if respMap == nil || clientModelID == "" {
		return
	}
	if got, ok := respMap["model"].(string); ok && got == clientModelID {
		return
	}
	respMap["model"] = clientModelID
}

// rewriteChatChunkModel replaces the top-level model of a chat completion chunk that the
// gateway relays verbatim, so a client that was given the alias never reads the canonical
// upstream ID back. It returns the original bytes when no rename is needed, keeping the
// default (alias-free) path byte-identical.
func rewriteChatChunkModel(data []byte, clientModelID string) []byte {
	if clientModelID == "" {
		return data
	}
	var chunk map[string]any
	if json.Unmarshal(data, &chunk) != nil {
		return data
	}
	got, _ := chunk["model"].(string)
	if got == clientModelID {
		return data
	}
	chunk["model"] = clientModelID
	patched, err := json.Marshal(chunk)
	if err != nil {
		return data
	}
	return patched
}

// exposeResponseSnapshot returns ev with the nested response snapshot's model rewritten
// for the client. The snapshot itself is shared with settlement bookkeeping, so it is
// shallow-copied instead of mutated.
func exposeResponseSnapshot(ev map[string]any, clientModelID string) map[string]any {
	if clientModelID == "" || ev == nil {
		return ev
	}
	respObj, ok := ev["response"].(map[string]any)
	if !ok || respObj == nil {
		return ev
	}
	if got, _ := respObj["model"].(string); got == clientModelID {
		return ev
	}
	patchedResp := make(map[string]any, len(respObj))
	for k, v := range respObj {
		patchedResp[k] = v
	}
	patchedResp["model"] = clientModelID
	patchedEv := make(map[string]any, len(ev))
	for k, v := range ev {
		patchedEv[k] = v
	}
	patchedEv["response"] = patchedResp
	return patchedEv
}
