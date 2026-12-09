package activities

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/mmsqe/evm-benchmark/internal/messages"
)

// commonwareRuntime benchmarks commonware's EVM example; see "Commonware Mode"
// in the README. The benchmark's one node stands for the whole cluster
// (commonware_devnet.go) and sends a load the example's own generator signed
// (commonware_load.go).
type commonwareRuntime struct{ devnetRuntime }

// EnrichSpec has nothing to default: the load is whatever the load generator
// signs for commonware_workload, so tx_type and the transfer settings are unused.
func (commonwareRuntime) EnrichSpec(*messages.BenchmarkSpec) error { return nil }

func (commonwareRuntime) Validate(spec messages.BenchmarkSpec) error {
	if spec.RunnerType == "docker" {
		return fmt.Errorf("chain_family=commonware has no docker runner; use runner_type: local")
	}
	if spec.Validators != 1 || spec.Fullnodes != 0 {
		return fmt.Errorf("the benchmark's one node is the whole commonware cluster: set validators: 1, fullnodes: 0 "+
			"and size the cluster with commonware_validators (got %d/%d)", spec.Validators, spec.Fullnodes)
	}
	if n := commonwareValidators(spec); n < commonwareMinValidators {
		return fmt.Errorf("commonware_validators must be at least %d (got %d)", commonwareMinValidators, n)
	}
	if name := commonwareWorkloadName(spec); commonwareWorkloads[name] == "" {
		return fmt.Errorf("unknown commonware_workload %q", name)
	}
	if spec.NumAccounts < 1 || spec.NumTxs < 1 {
		return fmt.Errorf("num_accounts and num_txs must be >= 1 (got %d, %d)", spec.NumAccounts, spec.NumTxs)
	}
	return nil
}

func (r commonwareRuntime) Bootstrap(ctx context.Context, spec messages.BenchmarkSpec, nodes []messages.NodeTarget) error {
	if err := assertRPCPortsFree(r, spec, nodes); err != nil {
		return err
	}
	if err := generateCommonwareDevnet(ctx, spec); err != nil {
		return fmt.Errorf("generate commonware devnet: %w", err)
	}
	return nil
}

func (r commonwareRuntime) PreStartCheck(spec messages.BenchmarkSpec, target messages.NodeTarget) error {
	return devnetPreStartCheck(r, spec, target)
}

// EVMRPCPort is the cluster's JSON-RPC server, which serves what the indexer
// has published.
func (commonwareRuntime) EVMRPCPort(spec messages.BenchmarkSpec, globalSeq int) int {
	return commonwarePorts.rpc(spec.CommonwareBasePort, globalSeq)
}

func (commonwareRuntime) ProducesTxs(messages.BenchmarkSpec) bool { return true }

// ProduceTxs has the example's load generator pre-sign the node's load. The
// benchmark's own transaction file is not written: commonwareLoad replays the
// load generator's.
func (commonwareRuntime) ProduceTxs(ctx context.Context, spec messages.BenchmarkSpec, target messages.NodeTarget, _ string) (int, error) {
	adminKey, err := commonwareAdminKey(spec)
	if err != nil {
		return 0, err
	}
	dir := commonwarePresignDir(spec, target.GlobalSeq)
	if err := os.RemoveAll(dir); err != nil {
		return 0, fmt.Errorf("clear pre-signed load: %w", err)
	}
	if _, err := runCommonwareLoadgen(ctx, spec, "pre-sign", commonwarePresignArgs(spec, adminKey, dir)); err != nil {
		return 0, err
	}
	streams, err := readCommonwareLoad(commonwareLoadFile(spec, target.GlobalSeq))
	if err != nil {
		return 0, err
	}
	count := 0
	for _, stream := range streams {
		for _, batch := range stream {
			count += batch.txs
		}
	}
	if count == 0 {
		return 0, fmt.Errorf("the load generator pre-signed no %s transactions", commonwareWorkloadName(spec))
	}
	return count, nil
}

// PrepareLoad sets the cluster up for the pre-signed load.
func (r commonwareRuntime) PrepareLoad(ctx context.Context, client *http.Client, spec messages.BenchmarkSpec, target messages.NodeTarget) (nodeLoad, error) {
	load := &commonwareLoad{
		client:  client,
		spec:    spec,
		node:    target.GlobalSeq,
		rpcURL:  fmt.Sprintf("http://127.0.0.1:%d", r.EVMRPCPort(spec, target.GlobalSeq)),
		stalled: time.Duration(spec.ChainHaltIntervalSeconds) * time.Second,
	}
	if err := load.setUp(ctx); err != nil {
		return nil, err
	}
	return load, nil
}

// MetricsURL is the first validator's: every validator executes every block,
// so any of them holds the chain's totals.
func (commonwareRuntime) MetricsURL(spec messages.BenchmarkSpec, _ int) string {
	return commonwareMetricsURL(spec, 0)
}

// SummarizeMetrics reports what the chain executed over its lifetime, the
// load's setup included. Reverted transactions are the ones to look at: they
// are included, and counted in the rate, without having done their work.
func (commonwareRuntime) SummarizeMetrics(metrics []byte) ([]string, error) {
	v := parsePrometheusText(metrics)
	for _, name := range []string{commonwareBlocksFinalized, commonwareTxsSucceeded, commonwareTxsReverted, commonwareGasUsed} {
		if _, ok := v[name]; !ok {
			return nil, fmt.Errorf("commonware metrics lack %s", name)
		}
	}
	return []string{
		fmt.Sprintf("engine_summary blocks_finalized=%.0f txs_succeeded=%.0f txs_reverted=%.0f gas=%.0f",
			v[commonwareBlocksFinalized], v[commonwareTxsSucceeded], v[commonwareTxsReverted], v[commonwareGasUsed]),
	}, nil
}
