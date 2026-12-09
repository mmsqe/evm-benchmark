// Commonware EVM example, local runner. See "Commonware Mode" in the README.
//
//   scripts/run-benchmark.sh --mode commonware run
local base = import 'base.libsonnet';

base {
  start: { workflow_id: 'commonware-benchmark-sample' },

  benchmark+: {
    data_dir: '/tmp/commonware-benchmark/data',
    out_dir: '/tmp/commonware-benchmark/output',

    chain_family: 'commonware',

    // Resolved from PATH, or absolute paths (~ / $VAR allowed) to a local build.
    commonware_bin: 'commonware-evm',
    commonware_deploy_bin: 'commonware-evm-deploy',
    commonware_loadgen_bin: 'commonware-evm-loadgen',

    // The cluster's ports start here; its JSON-RPC server is at base + 301.
    commonware_base_port: 9700,
    // Validators in the cluster; 4 is the least the example generates.
    commonware_validators: 4,
    // Unset, one leader proposes every block and takes the whole load. A term
    // in views rotates leaders, and the load is spread over all the mempools.
    // commonware_leader_term_views: 4,
    // Per-block gas budget. Commonware's own 300M binds; see "Throughput" in
    // the README.
    commonware_gas_limit: 3000000000,
    // Extra flags for `commonware-evm-deploy generate`.
    // commonware_deploy_args: ['--rayon-threads', '8'],

    evm_chain_id: 13370,

    // The load generator phase to send: disjoint_transfers (native transfers to
    // distinct recipients), jit_disjoint_contract, jit_contended_contract,
    // clob_parallel_markets or clob_hot_markets. The contended ones use fewer
    // senders and workers than asked for: jit_contended_contract at most 256
    // and 8, clob_hot_markets 2,048 and 32.
    commonware_workload: 'disjoint_transfers',

    // Senders, and transactions each: 1,000,000 in all, about 11 whole seconds.
    // broadcast_concurrency and broadcast_batch_size shape the pre-signed load
    // too: its workers, and transactions per request.
    num_accounts: 2000,
    num_txs: 500,
  },
}
