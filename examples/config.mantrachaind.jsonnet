// mantrachaind (MANTRA Chain v8), local runner: config.local.jsonnet with the
// mantrachaind profile, which runs `mantrachaind` from PATH.
local evmd = import 'config.local.jsonnet';

evmd {
  benchmark+: {
    chain_config: 'mantrachaind',

    // Fixed, with no_base_fee below: a base fee rising in full blocks would
    // leave txs that cannot pay, which only an executing proposer drops.
    gas_price_wei: 100000000000,

    config_patch+: {
      // Replaces evmd's, dropping mempool.type "app": CometBFT v0.38 has none
      // and refuses to start. Its flood mempool must hold the whole load.
      mempool: { size: 300000 },
    },
    app_patch+: {
      // The app-side mempool; `mantrachaind init` writes -1 (no-op), under
      // which proposal execution is not installed.
      mempool: { 'max-txs': 5000 },
    },
    genesis_patch: {
      consensus: { params: {
        // 400 transfers per block, so block building sets the rate (see
        // "Comparing a block-building change"); mainnet's max_bytes.
        block: { max_gas: '8400000', max_bytes: '1000000' },
        // must not exceed block max_bytes
        evidence: { max_bytes: '1000000' },
      } },
      app_state: { feemarket: { params: {
        no_base_fee: true,
        base_fee: '40000000000.000000000000000000',
        // the harness's gentx carries no fee
        min_gas_price: '0.000000000000000000',
      } } },
    },
  },
}
