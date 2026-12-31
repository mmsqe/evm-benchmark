// NVNM testnet's public RPC. No faucet: account 0 of TEMPO_BENCH_MNEMONIC funds
// the senders. The chain is shared, so tell its users before a run.
local moderato = import 'config.tempo.moderato.jsonnet';

moderato {
  start: { workflow_id: 'tempo-testnet-benchmark' },

  benchmark+: {
    remote_rpc_url: 'https://rpc.nvnm.testnet.nvnmchain.io',
    evm_chain_id: 787223,
    tempo_faucet: false,
    tempo_fund_from_index0: true,

    // Above the base fee's 12 gwei cap, which this load reaches.
    gas_price_wei: 13000000000,

    // The upload is slower than the chain, so the load waits in the pool and
    // lands at once. A node has two pools, for an account's own nonce and for
    // nonce keys, each full at about 27,500 of these: two lanes fill both.
    tempo_valid_after_seconds: 45,
    tempo_nonce_lanes: 2,

    num_accounts: 200,
    num_txs: 200,
    // The gateway limits requests, and a batch counts as one.
    broadcast_concurrency: 32,
    broadcast_batch_size: 100,
  },
}
