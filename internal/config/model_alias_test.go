package config

import "testing"

func TestModelAliasLookupIsNormalized(t *testing.T) {
	g := GatewayConfig{ModelAliases: map[string]string{
		"dsflash-high": "DeepSeek-V4.1-Flash",
		"kimi-k3":      "Kimi-K3-Preview",
	}}
	for _, requested := range []string{"dsflash-high", "DSFlash-High", " scix/dsflash-high "} {
		if got := g.ModelAlias(requested); got != "DeepSeek-V4.1-Flash" {
			t.Fatalf("ModelAlias(%q)=%q, want DeepSeek-V4.1-Flash", requested, got)
		}
	}
	if got := g.ModelAlias("dspro-high"); got != "" {
		t.Fatalf("unmapped model returned alias %q", got)
	}
}

func TestModelAliasIgnoresSelfMappingAndEmptyValue(t *testing.T) {
	g := GatewayConfig{ModelAliases: map[string]string{
		"dsflash-high": "",
		"kimi-k3":      "KIMI-K3",
	}}
	if got := g.ModelAlias("dsflash-high"); got != "" {
		t.Fatalf("empty alias must disable the mapping, got %q", got)
	}
	if got := g.ModelAlias("kimi-k3"); got != "" {
		t.Fatalf("self-referential alias must disable the mapping, got %q", got)
	}
}

func TestCanonicalModelIDResolvesAlias(t *testing.T) {
	g := GatewayConfig{ModelAliases: map[string]string{"dsflash-high": "DeepSeek-V4.1-Flash"}}
	for _, requested := range []string{"DeepSeek-V4.1-Flash", "deepseek-v4.1-flash", "scix/DeepSeek-V4.1-Flash"} {
		if got := g.CanonicalModelID(requested); got != "dsflash-high" {
			t.Fatalf("CanonicalModelID(%q)=%q, want dsflash-high", requested, got)
		}
	}
	if got := g.CanonicalModelID("dsflash-high"); got != "" {
		t.Fatalf("canonical ID must not resolve to itself, got %q", got)
	}
	if got := g.CanonicalModelID("unknown-model"); got != "" {
		t.Fatalf("unknown model resolved to %q", got)
	}
}

func TestNormalizeModelAliases(t *testing.T) {
	in := map[string]string{
		" DSFlash-High ": " DeepSeek-V4.1-Flash ",
		"kimi-k3":        "Kimi-K3-Preview",
		"dspro-high":     "",                  // empty
		"qwen-max":       "Kimi-K3-Preview",   // duplicate alias claim, loses to kimi-k3
		"kimi-k3.1-pro":  "Kimi-K3.1-Pro-API", // valid
		"vision":         "VISION",            // self mapping
	}
	out := NormalizeModelAliases(in)
	if len(out) != 3 {
		t.Fatalf("normalized aliases = %+v, want 3 entries", out)
	}
	if out["dsflash-high"] != "DeepSeek-V4.1-Flash" {
		t.Fatalf("alias key/value not normalized: %+v", out)
	}
	if out["kimi-k3"] != "Kimi-K3-Preview" || out["kimi-k3.1-pro"] != "Kimi-K3.1-Pro-API" {
		t.Fatalf("valid mappings dropped: %+v", out)
	}
	if _, ok := out["qwen-max"]; ok {
		t.Fatalf("duplicate alias claim survived: %+v", out)
	}
	if _, ok := out["vision"]; ok {
		t.Fatalf("self mapping survived: %+v", out)
	}
	if NormalizeModelAliases(map[string]string{"a": ""}) != nil {
		t.Fatal("empty map must normalize to nil")
	}
}

// TestNormalizeModelAliasesIsDeterministic covers a hand-edited config whose keys differ
// only by casing: the winner must not depend on map iteration order.
func TestNormalizeModelAliasesIsDeterministic(t *testing.T) {
	in := map[string]string{"Model": "alias-upper", "model": "alias-lower"}
	first := NormalizeModelAliases(in)["model"]
	if first == "" {
		t.Fatalf("no mapping survived: %+v", NormalizeModelAliases(in))
	}
	for i := 0; i < 2000; i++ {
		if got := NormalizeModelAliases(in)["model"]; got != first {
			t.Fatalf("normalization flipped between %q and %q on call %d", first, got, i)
		}
	}
	// Ties break on the raw key, and "Model" sorts before "model" in byte order.
	if first != "alias-upper" {
		t.Fatalf("tie-break picked %q, want alias-upper (smallest raw key)", first)
	}
}

// TestNormalizeModelAliasesDropsUnresolvableAlias proves an alias with nothing left after
// normalization (a bare `scix/` prefix) is dropped instead of being published unaddressable.
func TestNormalizeModelAliasesDropsUnresolvableAlias(t *testing.T) {
	out := NormalizeModelAliases(map[string]string{"dsflash-high": "scix/", "kimi-k3": " SCIX/ "})
	if len(out) != 0 {
		t.Fatalf("unresolvable aliases survived normalization: %+v", out)
	}
}

func TestCloneConfigCopiesAliases(t *testing.T) {
	src := Config{Gateway: GatewayConfig{ModelAliases: map[string]string{"dsflash-high": "DeepSeek-V4.1-Flash"}}}
	cp := cloneConfig(src)
	cp.Gateway.ModelAliases["dsflash-high"] = "mutated"
	if src.Gateway.ModelAliases["dsflash-high"] != "DeepSeek-V4.1-Flash" {
		t.Fatal("cloneConfig must deep-copy model aliases")
	}
}
