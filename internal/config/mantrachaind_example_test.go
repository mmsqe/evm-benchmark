package config

import (
	"strings"
	"testing"
)

// TestMantrachaindExample pins what mantrachaind needs from its example and
// the chain profile, which config.local.jsonnet changes could otherwise undo.
func TestMantrachaindExample(t *testing.T) {
	t.Setenv("CHAIN_CONFIG", "")
	cfg, err := Load("../../examples/config.mantrachaind.jsonnet")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	b := cfg.Benchmark
	patches := map[string]any{"genesis": b.GenesisPatch, "config": b.ConfigPatch, "app": b.AppPatch}
	for path, want := range map[string]any{
		"genesis.app_state.evm.params.evm_denom":           b.Denom,
		"genesis.app_state.feemarket.params.min_gas_price": "0.000000000000000000",
		"config.mempool.type":                              nil,
		"app.mempool.max-txs":                              5000,
	} {
		if got := lookup(patches, path); got != want {
			t.Errorf("%s = %v, want %v", path, got, want)
		}
	}
}

// lookup returns the value at a dotted path through nested maps, or nil.
func lookup(v any, path string) any {
	for _, key := range strings.Split(path, ".") {
		m, _ := v.(map[string]any)
		v = m[key]
	}
	return v
}
