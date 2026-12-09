package activities

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mmsqe/evm-benchmark/internal/messages"
)

// TestCommonwareDeployArgs pins the `commonware-evm-deploy generate` call: every
// port comes from the one base, and extra flags sit before the `local`
// subcommand, where `generate` parses them.
func TestCommonwareDeployArgs(t *testing.T) {
	spec := messages.BenchmarkSpec{
		EVMChainID:                13370,
		CommonwareBasePort:        9700,
		CommonwareValidators:      7,
		CommonwareLeaderTermViews: 4,
		CommonwareDeployArgs:      []string{"--rayon-threads", "8"},
	}
	want := strings.Fields(`generate --validators 7 --indexer=true --rpc=true --chain-id 13370 --output-dir /data/devnet
		--leader-term-views 4 --rayon-threads 8
		local --base-port 9700 --base-http-port 9800 --base-metrics-port 9900 --exoware-port 10000 --rpc-port 10001`)
	if got := commonwareDeployArgs(spec, "/data/devnet"); !slices.Equal(got, want) {
		t.Errorf("deploy args:\n got %v\nwant %v", got, want)
	}

	// Unset, the example's own defaults stand: four validators, a stable leader.
	defaults := commonwareDeployArgs(messages.BenchmarkSpec{EVMChainID: 1}, "/d")
	if slices.Contains(defaults, "--leader-term-views") {
		t.Errorf("--leader-term-views passed although the spec leaves it unset: %v", defaults)
	}
	if i := slices.Index(defaults, "--validators"); defaults[i+1] != "4" {
		t.Errorf("default validators = %s, want 4", defaults[i+1])
	}
	if got := (commonwareRuntime{}).EVMRPCPort(spec, 0); got != 10001 {
		t.Errorf("JSON-RPC port = %d, want the --rpc-port passed to the deploy tool (10001)", got)
	}
}

// TestCommonwareRolesStartOrder: the store starts before what writes to it, and
// the RPC server last.
func TestCommonwareRolesStartOrder(t *testing.T) {
	want := []string{"exoware", "validator-0", "validator-1", "secondary-0", "rpc"}
	if got := commonwareRoles(2); !slices.Equal(got, want) {
		t.Errorf("start order %v, want %v", got, want)
	}
}

func TestSetCommonwareGasLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "validator-0.yaml")
	const config = "name: validator-0\nblock_gas_limit: 300000000\nrole:\n  kind: validator\n"
	if err := os.WriteFile(path, []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := setCommonwareGasLimit(path, 3_000_000_000); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	if want := strings.Replace(config, "300000000", "3000000000", 1); string(got) != want {
		t.Errorf("config after setting the gas limit:\n%s\nwant:\n%s", got, want)
	}

	// Unset, the example's own limit stands.
	if err := setCommonwareGasLimit(path, 0); err != nil {
		t.Fatal(err)
	}
	if unchanged, _ := os.ReadFile(path); string(unchanged) != string(got) {
		t.Errorf("an unset gas limit rewrote the config:\n%s", unchanged)
	}

	// A config without the key, or a missing one, means the deploy tool changed
	// what it writes: say so, do not run on a cluster that is not the one asked for.
	if err := os.WriteFile(path, []byte("name: validator-0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := setCommonwareGasLimit(path, 1); err == nil {
		t.Error("a config without block_gas_limit must be an error")
	}
	if err := setCommonwareGasLimit(filepath.Join(t.TempDir(), "secondary-0.yaml"), 0); err == nil {
		t.Error("a role config the deploy tool did not write must be an error")
	}
}

// fakeCommonwareDeploy stands in for commonware-evm-deploy: it writes the role
// configs and peers file the real one does into --output-dir.
const fakeCommonwareDeploy = `#!/bin/sh
while [ $# -gt 0 ]; do
  case $1 in
    --output-dir) out=$2 ;;
    --validators) n=$2 ;;
  esac
  shift
done
roles="exoware secondary-0 rpc"
i=0
while [ $i -lt "$n" ]; do roles="$roles validator-$i"; i=$((i + 1)); done
for role in $roles; do
  printf 'name: %s\nblock_gas_limit: 300000000\n' "$role" > "$out/$role.yaml"
done
: > "$out/peers.yaml"
`

// fakeCommonwareNode stands in for commonware-evm: it prints its config's name
// and stays up, unless that name is $FAIL_ROLE.
const fakeCommonwareNode = `#!/bin/sh
name=$(basename "$2" .yaml)
echo "started $name"
[ "$name" = "$FAIL_ROLE" ] && { echo "boom"; exit 3; }
exec sleep 60
`

// startCommonwareCluster generates a cluster with the fakes and starts its
// run.sh, returning it once every role is up.
func startCommonwareCluster(t *testing.T, env ...string) (cmd *exec.Cmd, spec messages.BenchmarkSpec, out *strings.Builder) {
	t.Helper()
	dir := t.TempDir()
	spec = messages.BenchmarkSpec{
		DataDir:             filepath.Join(dir, "data"),
		EVMChainID:          13370,
		CommonwareGasLimit:  3_000_000_000,
		CommonwareDeployBin: filepath.Join(dir, "commonware-evm-deploy"),
		CommonwareBin:       filepath.Join(dir, "commonware-evm"),
	}
	for path, script := range map[string]string{spec.CommonwareDeployBin: fakeCommonwareDeploy, spec.CommonwareBin: fakeCommonwareNode} {
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := generateCommonwareDevnet(context.Background(), spec); err != nil {
		t.Fatal(err)
	}

	home := devnetNodeHome(spec, 0)
	out = &strings.Builder{}
	cmd = exec.Command(filepath.Join(home, "run.sh"))
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	// Up means recorded by the launcher and far enough along to have logged.
	for _, role := range commonwareRoles(commonwareValidators(spec)) {
		waitFor(t, func() bool {
			_, pidErr := os.Stat(filepath.Join(home, role+".pid"))
			log, _ := os.ReadFile(filepath.Join(home, role+".log"))
			return pidErr == nil && len(log) > 0
		})
	}
	return cmd, spec, out
}

func waitFor(t *testing.T, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}

func rolePID(t *testing.T, home, role string) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(home, role+".pid"))
	if err != nil {
		t.Fatal(err)
	}
	var pid int
	if _, err := fmt.Sscan(string(raw), &pid); err != nil {
		t.Fatal(err)
	}
	return pid
}

// TestCommonwareLauncherStopsItsRoles: RunNode stops a node by signalling its
// run.sh, so the launcher has to take every role down with it. Each role runs
// from its own launcher, with the gas limit set in its config.
func TestCommonwareLauncherStopsItsRoles(t *testing.T) {
	cmd, spec, _ := startCommonwareCluster(t)
	home, roles := devnetNodeHome(spec, 0), commonwareRoles(commonwareValidators(spec))
	var pids []int
	for _, role := range roles {
		pids = append(pids, rolePID(t, home, role))
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Errorf("a stopped launcher must exit cleanly, got %v", err)
	}
	for i, pid := range pids {
		if syscall.Kill(pid, 0) == nil {
			t.Errorf("%s (pid %d) outlived its launcher", roles[i], pid)
		}
	}
	for _, role := range roles {
		if log, _ := os.ReadFile(filepath.Join(home, role+".log")); string(log) != "started "+role+"\n" {
			t.Errorf("%s.log = %q, want that role's own output", role, log)
		}
	}

	config := filepath.Join(devnetDir(spec), "validator-0.yaml")
	assertScriptFile(t, filepath.Join(home, "validator-0.sh"), runScript{
		Binary: spec.CommonwareBin,
		Args:   []string{"--config", config, "--peers", filepath.Join(devnetDir(spec), "peers.yaml")},
	})
	if got, _ := os.ReadFile(config); !strings.Contains(string(got), "block_gas_limit: 3000000000\n") {
		t.Errorf("validator-0.yaml kept its gas limit:\n%s", got)
	}
}

// assertScriptFile compares a launcher on disk with the one want renders.
func assertScriptFile(t *testing.T, path string, want runScript) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want.render() {
		t.Errorf("%s mismatch:\n--- got ---\n%s\n--- want ---\n%s", filepath.Base(path), got, want.render())
	}
}

// TestCommonwareLauncherEndsWithAnyRole: a role that dies must end the run with
// the reason, not leave the benchmark waiting on a cluster that cannot work.
func TestCommonwareLauncherEndsWithAnyRole(t *testing.T) {
	cmd, spec, out := startCommonwareCluster(t, "FAIL_ROLE=validator-2")
	survivor := rolePID(t, devnetNodeHome(spec, 0), "validator-0")

	if err := cmd.Wait(); err == nil {
		t.Error("the launcher must fail when a role exits")
	}
	for _, want := range []string{"validator-2 exited", "boom"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("launcher output lacks %q:\n%s", want, out)
		}
	}
	if syscall.Kill(survivor, 0) == nil {
		t.Error("the surviving roles were left running")
	}
}

func TestCommonwareAdminKey(t *testing.T) {
	spec := messages.BenchmarkSpec{DataDir: t.TempDir()}
	if _, err := commonwareAdminKey(spec); err == nil {
		t.Error("a devnet without admin-key.txt must be an error")
	}
	if err := os.MkdirAll(devnetDir(spec), 0o755); err != nil {
		t.Fatal(err)
	}
	keyFile := "admin_address=0x520e79F10Ee13eF95e0Efe8B3a6bC4A5A9E430f8\nadmin_private_key_hex=c98601\n"
	if err := os.WriteFile(filepath.Join(devnetDir(spec), "admin-key.txt"), []byte(keyFile), 0o600); err != nil {
		t.Fatal(err)
	}
	if key, err := commonwareAdminKey(spec); err != nil || key != "c98601" {
		t.Errorf("admin key = %q, %v; want c98601", key, err)
	}
}

// TestCommonwareLoadgenArgs pins what the load generator is asked for: the
// chosen phase gets num_txs rounds and the others none, setup sends nothing,
// and both name the same senders.
func TestCommonwareLoadgenArgs(t *testing.T) {
	spec := messages.BenchmarkSpec{
		EVMChainID:           13370,
		NumAccounts:          2000,
		NumTxs:               100,
		BroadcastConcurrency: 32,
		BroadcastBatchSize:   100,
		CommonwareWorkload:   "jit_disjoint_contract",
	}
	common := `--admin-key-hex KEY --presign-dir /txs/0 --senders 2000 --concurrency 32 --batch-size 100
		--chain-id 13370 --sender-seed-offset 1000000`
	want := strings.Fields(common + ` --presign-only --presign-rounds-p1 0 --presign-rounds-p2 100 --presign-rounds-p3 0`)
	if got := commonwarePresignArgs(spec, "KEY", "/txs/0"); !slices.Equal(got, want) {
		t.Errorf("pre-sign args:\n got %v\nwant %v", got, want)
	}

	want = strings.Fields(common + ` --rpc-url http://rpc --phase-secs 0 --skip-rpc --leader-urls http://v0,http://v1`)
	if got := commonwareSetupArgs(spec, "KEY", "/txs/0", "http://rpc", []string{"http://v0", "http://v1"}); !slices.Equal(got, want) {
		t.Errorf("setup args:\n got %v\nwant %v", got, want)
	}

	// The order-book phases are a separate set the load generator switches to.
	spec.CommonwareWorkload = "clob_hot_markets"
	clob := commonwarePresignArgs(spec, "KEY", "/txs/0")
	if !slices.Contains(clob, "--clob") {
		t.Errorf("clob workload pre-signed without --clob: %v", clob)
	}
	if i := slices.Index(clob, "--presign-rounds-p2"); clob[i+1] != "100" {
		t.Errorf("clob_hot_markets is the clob set's second phase; rounds went elsewhere: %v", clob)
	}
	if got := filepath.Base(commonwareLoadFile(spec, 0)); got != "clob_hot_markets_shard_0.bin" {
		t.Errorf("load file %s, want the phase's own shard", got)
	}
}

// commonwareRecord encodes one record of a pre-signed phase file.
func commonwareRecord(worker uint16, txs uint32, body string) []byte {
	rec := binary.LittleEndian.AppendUint16(nil, worker)
	rec = binary.LittleEndian.AppendUint32(rec, txs)
	rec = binary.LittleEndian.AppendUint32(rec, uint32(len(body)))
	return append(rec, body...)
}

// TestReadCommonwareLoad: the file interleaves the workers round by round;
// each worker's batches must come back in file order, which is nonce order.
func TestReadCommonwareLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "disjoint_transfers_shard_0.bin")
	file := slices.Concat(
		commonwareRecord(7, 2, "w7-round0"),
		commonwareRecord(1, 3, "w1-round0"),
		commonwareRecord(7, 2, "w7-round1"),
		commonwareRecord(1, 3, "w1-round1"),
	)
	if err := os.WriteFile(path, file, 0o644); err != nil {
		t.Fatal(err)
	}
	streams, err := readCommonwareLoad(path)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, stream := range streams {
		for _, batch := range stream {
			got = append(got, fmt.Sprintf("%s x%d", batch.body, batch.txs))
		}
	}
	want := []string{"w1-round0 x3", "w1-round1 x3", "w7-round0 x2", "w7-round1 x2"}
	if len(streams) != 2 || !slices.Equal(got, want) {
		t.Errorf("streams %v (%d), want %v in 2 streams", got, len(streams), want)
	}

	// Anything else in the file means the load generator's format changed;
	// posting bytes read under the wrong layout would only confuse the node.
	for name, bad := range map[string][]byte{
		"truncated header":  file[:len(file)-len("w1-round1")-3],
		"body past the end": file[:len(file)-1],
		"empty batch":       commonwareRecord(0, 0, "body"),
	} {
		if err := os.WriteFile(path, bad, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := readCommonwareLoad(path); err == nil {
			t.Errorf("%s: read without error", name)
		}
	}
}

// TestPostCommonwareBatch pins how the ingress's answers are read: a full
// mempool is waited out, never skipped, and refusals are counted per
// transaction.
func TestPostCommonwareBatch(t *testing.T) {
	var calls atomic.Int32
	replies := []struct {
		status int
		body   string
	}{
		{http.StatusTooManyRequests, "mempool is full"},
		{http.StatusTooManyRequests, "mempool is full"},
		{http.StatusOK, `{"accepted":3,"rejected":2,"first_tx_hash":null}`},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); string(body) != "batch" {
			t.Errorf("posted %q, want the batch's bytes untouched", body)
		}
		reply := replies[min(int(calls.Add(1))-1, len(replies)-1)]
		w.WriteHeader(reply.status)
		_, _ = io.WriteString(w, reply.body)
	}))
	defer srv.Close()

	batch := commonwareBatch{txs: 5, body: []byte("batch")}
	var throttled atomic.Int64
	refused, err := postCommonwareBatch(context.Background(), srv.Client(), srv.URL, batch, &throttled)
	if err != nil {
		t.Fatal(err)
	}
	if len(refused) != 2 || throttled.Load() != 2 || calls.Load() != 3 {
		t.Errorf("refused %d, throttled %d, requests %d; want 2, 2 and 3", len(refused), throttled.Load(), calls.Load())
	}

	// A batch refused whole loses every transaction in it.
	replies = replies[:1]
	replies[0].status, replies[0].body = http.StatusBadRequest, "all 5 transactions failed validation\n"
	refused, err = postCommonwareBatch(context.Background(), srv.Client(), srv.URL, batch, &throttled)
	if err != nil || len(refused) != 5 || refused[0] != "all 5 transactions failed validation" {
		t.Errorf("refused batch: %v, %v; want its 5 transactions with the node's reason", refused, err)
	}
}

func TestCommonwareValidate(t *testing.T) {
	ok := messages.BenchmarkSpec{RunnerType: "local", Validators: 1, NumAccounts: 10, NumTxs: 10}
	if err := (commonwareRuntime{}).Validate(ok); err != nil {
		t.Fatalf("default cluster rejected: %v", err)
	}
	for name, change := range map[string]func(*messages.BenchmarkSpec){
		"docker runner":               func(s *messages.BenchmarkSpec) { s.RunnerType = "docker" },
		"several benchmark nodes":     func(s *messages.BenchmarkSpec) { s.Validators = 4 },
		"a fullnode":                  func(s *messages.BenchmarkSpec) { s.Fullnodes = 1 },
		"fewer validators than four":  func(s *messages.BenchmarkSpec) { s.CommonwareValidators = 3 },
		"a workload loadgen lacks":    func(s *messages.BenchmarkSpec) { s.CommonwareWorkload = "erc20_transfers" },
		"a load without transactions": func(s *messages.BenchmarkSpec) { s.NumTxs = 0 },
	} {
		spec := ok
		change(&spec)
		if err := (commonwareRuntime{}).Validate(spec); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// TestCommonwareIngressUnderRotatingLeaders: with a leader term every validator
// proposes in turn, so every mempool takes load and none has to be looked up.
func TestCommonwareIngressUnderRotatingLeaders(t *testing.T) {
	load := commonwareLoad{spec: messages.BenchmarkSpec{CommonwareValidators: 5, CommonwareLeaderTermViews: 4}}
	if err := load.findIngress(context.Background()); err != nil || !slices.Equal(load.ingress, []int{0, 1, 2, 3, 4}) {
		t.Errorf("ingress %v, %v; want all five validators", load.ingress, err)
	}
}

func TestCommonwareSummarizeMetrics(t *testing.T) {
	metrics := `# HELP evm_blocks_finalized Total blocks finalized
evm_blocks_finalized_total 326
evm_txs_succeeded_total 1004385
evm_txs_reverted_total 12
evm_gas_used_total 23502650696
evm_execute_duration_bucket{le="0.001"} 4
`
	lines, err := (commonwareRuntime{}).SummarizeMetrics([]byte(metrics))
	want := "engine_summary blocks_finalized=326 txs_succeeded=1004385 txs_reverted=12 gas=23502650696"
	if err != nil || len(lines) != 1 || lines[0] != want {
		t.Errorf("summary %q, %v; want %q", lines, err, want)
	}
	// A renamed metric must not read as zero.
	if _, err := (commonwareRuntime{}).SummarizeMetrics([]byte("evm_blocks_finalized_total 1\n")); err == nil {
		t.Error("a scrape without the transaction counters must be an error")
	}
}
