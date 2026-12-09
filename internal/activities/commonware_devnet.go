package activities

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/mmsqe/evm-benchmark/internal/messages"
)

// `commonware-evm-deploy generate` writes one YAML per process — a store
// simulator, the validators, a non-voting indexer and the JSON-RPC server that
// reads what it indexed — with their keys and a peers file. It leaves starting
// them to mprocs; here one launcher does.

const (
	commonwareDefaultNodeBin    = "commonware-evm"
	commonwareDefaultDeployBin  = "commonware-evm-deploy"
	commonwareDefaultLoadgenBin = "commonware-evm-loadgen"

	// commonwareMinValidators is the fewest the deploy tool generates.
	commonwareMinValidators = 4

	// defaultCommonwareBasePort is clear of the cosmos (8545/26657), tempo
	// (8000), allegro (9000) and reth (9500) defaults.
	defaultCommonwareBasePort = 9700

	// Offsets in the cluster's port block. Validator i listens for peers at
	// base+i (the indexer follows the last one), takes transactions at
	// ingress+i and serves metrics at metrics+i; the deploy tool places the
	// other roles' metrics after the validators'.
	commonwareIngressOffset = 100
	commonwareMetricsOffset = 200
	commonwareExowareOffset = 300
	commonwareRPCOffset     = 301
)

// commonwarePorts is the cluster's port block, which the benchmark's one node
// takes whole.
var commonwarePorts = portBlock{
	defaultBase: defaultCommonwareBasePort,
	size:        commonwareRPCOffset + 1,
	rpcOffset:   commonwareRPCOffset,
}

// commonwarePort is the cluster's port at offset in its block.
func commonwarePort(spec messages.BenchmarkSpec, offset int) int {
	return commonwarePorts.base(spec.CommonwareBasePort, 0) + offset
}

func commonwareValidators(spec messages.BenchmarkSpec) int {
	return cmp.Or(spec.CommonwareValidators, commonwareMinValidators)
}

// commonwareIngressURL is where validator i takes transactions into its mempool.
func commonwareIngressURL(spec messages.BenchmarkSpec, i int) string {
	return fmt.Sprintf("http://127.0.0.1:%d", commonwarePort(spec, commonwareIngressOffset+i))
}

// commonwareMetricsURL is validator i's Prometheus endpoint.
func commonwareMetricsURL(spec messages.BenchmarkSpec, i int) string {
	return fmt.Sprintf("http://127.0.0.1:%d/metrics", commonwarePort(spec, commonwareMetricsOffset+i))
}

// generateCommonwareDevnet writes the cluster's configs under
// spec.DataDir/devnet and, in the node's home, a launcher per role plus the
// run.sh that starts them all.
func generateCommonwareDevnet(ctx context.Context, spec messages.BenchmarkSpec) error {
	dir, err := resetDevnetDir(spec)
	if err != nil {
		return err
	}
	deployBin := cmp.Or(spec.CommonwareDeployBin, commonwareDefaultDeployBin)
	if _, err := chainCmd(ctx, deployBin, nil, commonwareDeployArgs(spec, dir)...); err != nil {
		return fmt.Errorf("commonware-evm-deploy generate: %w", err)
	}

	home := devnetNodeHome(spec, 0)
	if err := os.MkdirAll(home, 0o755); err != nil {
		return fmt.Errorf("create node dir %s: %w", home, err)
	}
	roles := commonwareRoles(commonwareValidators(spec))
	for _, role := range roles {
		config := filepath.Join(dir, role+".yaml")
		if err := setCommonwareGasLimit(config, spec.CommonwareGasLimit); err != nil {
			return err
		}
		// Absolute paths keep the devnet dir on the process's command line,
		// where the run script's stop finds it.
		launcher := runScript{
			Binary: cmp.Or(spec.CommonwareBin, commonwareDefaultNodeBin),
			Args:   []string{"--config", config, "--peers", filepath.Join(dir, "peers.yaml")},
		}
		if err := writeExecutable(filepath.Join(home, role+".sh"), launcher.render()); err != nil {
			return err
		}
	}
	return writeExecutable(filepath.Join(home, "run.sh"), commonwareSupervisor(roles))
}

// commonwareDeployArgs builds the `commonware-evm-deploy generate ... local`
// invocation. Every port is passed, so the cluster sits in this run's block.
func commonwareDeployArgs(spec messages.BenchmarkSpec, outputDir string) []string {
	args := []string{
		"generate",
		"--validators", strconv.Itoa(commonwareValidators(spec)),
		"--indexer=true",
		"--rpc=true",
		"--chain-id", strconv.FormatInt(spec.EVMChainID, 10),
		"--output-dir", outputDir,
	}
	if spec.CommonwareLeaderTermViews > 0 {
		args = append(args, "--leader-term-views", strconv.Itoa(spec.CommonwareLeaderTermViews))
	}
	// Extra flags before the subcommand: they are `generate`'s own.
	args = append(args, spec.CommonwareDeployArgs...)
	return append(args,
		"local",
		"--base-port", strconv.Itoa(commonwarePort(spec, 0)),
		"--base-http-port", strconv.Itoa(commonwarePort(spec, commonwareIngressOffset)),
		"--base-metrics-port", strconv.Itoa(commonwarePort(spec, commonwareMetricsOffset)),
		"--exoware-port", strconv.Itoa(commonwarePort(spec, commonwareExowareOffset)),
		"--rpc-port", strconv.Itoa(commonwarePort(spec, commonwareRPCOffset)),
	)
}

// commonwareRoles names the processes the deploy tool writes a config for, in
// the order they start: the store before what writes to it, and the RPC server
// last.
func commonwareRoles(validators int) []string {
	roles := []string{"exoware"}
	for i := range validators {
		roles = append(roles, fmt.Sprintf("validator-%d", i))
	}
	return append(roles, "secondary-0", "rpc")
}

var commonwareGasLimitLine = regexp.MustCompile(`(?m)^block_gas_limit: .*$`)

// setCommonwareGasLimit rewrites a role config's block gas limit, unless
// gasLimit is 0. Genesis is derived from it, so every role is given the same
// one. A config that is missing or lacks the line means the deploy tool
// changed what it writes.
func setCommonwareGasLimit(configPath string, gasLimit int64) error {
	config, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", filepath.Base(configPath), err)
	}
	if gasLimit == 0 {
		return nil
	}
	if !commonwareGasLimitLine.Match(config) {
		return fmt.Errorf("%s has no block_gas_limit to set", filepath.Base(configPath))
	}
	config = commonwareGasLimitLine.ReplaceAll(config, fmt.Appendf(nil, "block_gas_limit: %d", gasLimit))
	if err := os.WriteFile(configPath, config, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(configPath), err)
	}
	return nil
}

// commonwareSupervisor renders the node's run.sh. It starts every role's
// launcher, each logging beside it, and lives exactly as long as all of them
// do: a role that exits ends the run with the end of its log, and stopping the
// script stops every role.
func commonwareSupervisor(roles []string) string {
	return fmt.Sprintf(`#!/bin/sh
# auto-generated by evm-benchmark

cd "$(dirname "$0")"

roles=%s
pids=""
stop() {
  kill $pids 2>/dev/null
  wait
}
trap 'stop; exit 0' TERM INT

for role in $roles; do
  "./$role.sh" > "$role.log" 2>&1 &
  pids="$pids $!"
  echo $! > "$role.pid"
done

while :; do
  for role in $roles; do
    if ! kill -0 "$(cat "$role.pid")" 2>/dev/null; then
      echo "$role exited; end of $role.log:"
      tail -n 20 "$role.log"
      stop
      exit 1
    fi
  done
  sleep 1
done
`, shQuote(strings.Join(roles, " ")))
}

// commonwareAdminKey reads the genesis-funded admin's key, which the load
// generator deploys and funds with, from the file the deploy tool wrote.
func commonwareAdminKey(spec messages.BenchmarkSpec) (string, error) {
	path := filepath.Join(devnetDir(spec), "admin-key.txt")
	content, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read admin key: %w", err)
	}
	for line := range strings.Lines(string(content)) {
		if key, ok := strings.CutPrefix(strings.TrimSpace(line), "admin_private_key_hex="); ok && key != "" {
			return key, nil
		}
	}
	return "", fmt.Errorf("%s has no admin_private_key_hex", path)
}
