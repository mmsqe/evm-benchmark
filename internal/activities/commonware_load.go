package activities

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mmsqe/evm-benchmark/internal/bench"
	"github.com/mmsqe/evm-benchmark/internal/messages"
)

// Nothing here builds or signs a transaction: the example's load generator
// pre-signs a phase into a file of ready-to-post request bodies, and the
// benchmark replays those bytes unopened.

// commonwareWorkloads maps each phase the load generator can pre-sign, by the
// name it gives the phase's file, to the flag that sets its transactions per
// sender. The clob_ phases are its order-book set, chosen with --clob.
var commonwareWorkloads = map[string]string{
	"disjoint_transfers":     "--presign-rounds-p1",
	"jit_disjoint_contract":  "--presign-rounds-p2",
	"jit_contended_contract": "--presign-rounds-p3",
	"clob_parallel_markets":  "--presign-rounds-p1",
	"clob_hot_markets":       "--presign-rounds-p2",
}

const (
	commonwareDefaultWorkload = "disjoint_transfers"

	// commonwareSenderSeedOffset moves the load generator's sender keys off its
	// default of 100,000, where sender 41 is the admin the deploy tool derives
	// from its own default seed (42 + 99,999): setup advances that account's
	// nonce, so every transaction pre-signed for it would be dropped.
	commonwareSenderSeedOffset = 1_000_000
)

func commonwareWorkloadName(spec messages.BenchmarkSpec) string {
	return cmp.Or(spec.CommonwareWorkload, commonwareDefaultWorkload)
}

// commonwarePresignDir holds the node's pre-signed load and its senders'
// addresses.
func commonwarePresignDir(spec messages.BenchmarkSpec, globalSeq int) string {
	return filepath.Join(spec.DataDir, "txs", strconv.Itoa(globalSeq))
}

// commonwareLoadFile is the pre-signed phase the node sends. The load generator
// can split a load into shards for several hosts; one host sends shard 0 of 1.
func commonwareLoadFile(spec messages.BenchmarkSpec, globalSeq int) string {
	return filepath.Join(commonwarePresignDir(spec, globalSeq), commonwareWorkloadName(spec)+"_shard_0.bin")
}

// commonwareLoadgenArgs are the flags pre-signing and setup must agree on: they
// decide who the senders are and how their transactions are batched.
func commonwareLoadgenArgs(spec messages.BenchmarkSpec, adminKey, presignDir string) []string {
	args := []string{
		"--admin-key-hex", adminKey,
		"--presign-dir", presignDir,
		"--senders", strconv.Itoa(spec.NumAccounts),
		"--concurrency", strconv.Itoa(max(spec.BroadcastConcurrency, 1)),
		"--batch-size", strconv.Itoa(max(spec.BroadcastBatchSize, 1)),
		"--chain-id", strconv.FormatInt(spec.EVMChainID, 10),
		"--sender-seed-offset", strconv.Itoa(commonwareSenderSeedOffset),
	}
	if strings.HasPrefix(commonwareWorkloadName(spec), "clob_") {
		args = append(args, "--clob")
	}
	return args
}

// commonwarePresignArgs pre-signs num_txs rounds of the chosen phase and none
// of the others.
func commonwarePresignArgs(spec messages.BenchmarkSpec, adminKey, presignDir string) []string {
	args := append(commonwareLoadgenArgs(spec, adminKey, presignDir), "--presign-only")
	chosen := commonwareWorkloads[commonwareWorkloadName(spec)]
	for _, flag := range []string{"--presign-rounds-p1", "--presign-rounds-p2", "--presign-rounds-p3"} {
		rounds := 0
		if flag == chosen {
			rounds = spec.NumTxs
		}
		args = append(args, flag, strconv.Itoa(rounds))
	}
	return args
}

// commonwareSetupArgs runs the load generator for its setup alone: it deploys
// the phase's contract and funds every sender from the admin through the given
// mempools, then sends each phase for zero seconds.
func commonwareSetupArgs(spec messages.BenchmarkSpec, adminKey, presignDir, rpcURL string, ingress []string) []string {
	return append(commonwareLoadgenArgs(spec, adminKey, presignDir),
		"--rpc-url", rpcURL,
		"--phase-secs", "0",
		"--skip-rpc",
		"--leader-urls", strings.Join(ingress, ","),
	)
}

// runCommonwareLoadgen runs the load generator and returns what it printed. A
// failure reports that output and not the arguments, which carry the admin key.
func runCommonwareLoadgen(ctx context.Context, spec messages.BenchmarkSpec, what string, args []string) ([]byte, error) {
	loadgenBin := cmp.Or(spec.CommonwareLoadgenBin, commonwareDefaultLoadgenBin)
	out, err := exec.CommandContext(ctx, loadgenBin, args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w\n%s", loadgenBin, what, err, out)
	}
	return out, nil
}

// commonwareBatch is one pre-signed request: the body POST /txs takes and how
// many transactions are in it.
type commonwareBatch struct {
	txs  int
	body []byte
}

// commonwareRecordHeader is what precedes each body in a pre-signed phase file,
// little-endian: the worker that sends it (u16), its transaction count (u32)
// and the body's length (u32).
const commonwareRecordHeader = 2 + 4 + 4

// readCommonwareLoad reads a pre-signed phase file into each worker's batches,
// in the order the file gives them, which is nonce order for every sender.
func readCommonwareLoad(path string) ([][]commonwareBatch, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read pre-signed load: %w", err)
	}
	byWorker := map[uint16][]commonwareBatch{}
	for off := 0; off < len(data); {
		if len(data)-off < commonwareRecordHeader {
			return nil, fmt.Errorf("%s: truncated record header at byte %d", filepath.Base(path), off)
		}
		worker := binary.LittleEndian.Uint16(data[off:])
		txs := int(binary.LittleEndian.Uint32(data[off+2:]))
		size := int(binary.LittleEndian.Uint32(data[off+6:]))
		off += commonwareRecordHeader
		if txs == 0 || size == 0 || size > len(data)-off {
			return nil, fmt.Errorf("%s: record at byte %d claims %d transactions in %d bytes, with %d left: "+
				"not the load generator's format", filepath.Base(path), off-commonwareRecordHeader, txs, size, len(data)-off)
		}
		byWorker[worker] = append(byWorker[worker], commonwareBatch{txs: txs, body: data[off : off+size]})
		off += size
	}
	streams := make([][]commonwareBatch, 0, len(byWorker))
	for _, worker := range slices.Sorted(maps.Keys(byWorker)) {
		streams = append(streams, byWorker[worker])
	}
	return streams, nil
}

// Metrics read from a validator.
const (
	commonwareBlocksProposed  = "evm_blocks_proposed_total"
	commonwarePendingTxs      = "mempool_pending_txs"
	commonwareFinalizedHeight = "evm_finalized_height"
	commonwareBlocksFinalized = "evm_blocks_finalized_total"
	commonwareTxsSucceeded    = "evm_txs_succeeded_total"
	commonwareTxsReverted     = "evm_txs_reverted_total"
	commonwareTxsRejected     = "evm_txs_rejected_total"
	commonwareGasUsed         = "evm_gas_used_total"
)

// commonwareLoad is the pre-signed load and the cluster it goes to.
type commonwareLoad struct {
	client   *http.Client
	spec     messages.BenchmarkSpec
	node     int // the benchmark node whose load this is
	rpcURL   string
	stalled  time.Duration // how long nothing may move before a wait gives up
	ingress  []int         // the validators whose mempools take the load
	executed float64       // the chain's executed-transaction count before the send
}

// scrape reads the given validators' metrics.
func (l *commonwareLoad) scrape(ctx context.Context, validators []int) ([]map[string]float64, error) {
	all := make([]map[string]float64, len(validators))
	for i, v := range validators {
		var err error
		if all[i], err = scrapeMetrics(ctx, l.client, commonwareMetricsURL(l.spec, v)); err != nil {
			return nil, err
		}
	}
	return all, nil
}

func (l *commonwareLoad) allValidators() []int {
	all := make([]int, commonwareValidators(l.spec))
	for i := range all {
		all[i] = i
	}
	return all
}

// findIngress picks the mempools the load goes to. Mempools are not gossiped,
// so only a proposer's drains: under a stable leader that is the one validator
// proposing blocks, and under rotating leaders it is all of them.
func (l *commonwareLoad) findIngress(ctx context.Context) error {
	l.ingress = l.allValidators()
	if l.spec.CommonwareLeaderTermViews > 0 {
		return nil
	}
	metrics, err := l.scrape(ctx, l.ingress)
	if err != nil {
		return fmt.Errorf("find the leader: %w", err)
	}
	leader := slices.MaxFunc(l.ingress, func(a, b int) int {
		return cmp.Compare(metrics[a][commonwareBlocksProposed], metrics[b][commonwareBlocksProposed])
	})
	if metrics[leader][commonwareBlocksProposed] == 0 {
		return fmt.Errorf("find the leader: none of the %d validators has proposed a block", len(metrics))
	}
	l.ingress = []int{leader}
	return nil
}

// setUp has the load generator deploy the workload's contract and fund its
// senders, which genesis does not: it funds the admin alone. What the load
// generator printed is kept beside the node's logs: it names the contract and
// shows how far funding got.
func (l *commonwareLoad) setUp(ctx context.Context) error {
	adminKey, err := commonwareAdminKey(l.spec)
	if err != nil {
		return err
	}
	if err := l.findIngress(ctx); err != nil {
		return err
	}
	urls := make([]string, len(l.ingress))
	for i, v := range l.ingress {
		urls[i] = commonwareIngressURL(l.spec, v)
	}
	args := commonwareSetupArgs(l.spec, adminKey, commonwarePresignDir(l.spec, l.node), l.rpcURL, urls)
	out, err := runCommonwareLoadgen(ctx, l.spec, "setup", args)
	_ = os.WriteFile(filepath.Join(devnetNodeHome(l.spec, l.node), "loadgen-setup.log"), out, 0o644)
	return err
}

// pending is how many transactions wait in the mempools the load goes to.
func (l *commonwareLoad) pending(ctx context.Context) (int64, error) {
	metrics, err := l.scrape(ctx, l.ingress)
	depth := 0.0
	for _, m := range metrics {
		depth += m[commonwarePendingTxs]
	}
	return int64(depth), err
}

// progress is how many transactions the chain has finalized or its proposers
// have dropped, and the height it has finalized. Every validator counts the
// finalized ones; only the proposer that dropped a transaction counts it.
func (l *commonwareLoad) progress(ctx context.Context) (executed float64, finalized int64, err error) {
	metrics, err := l.scrape(ctx, l.allValidators())
	if err != nil {
		return 0, 0, err
	}
	executed = metrics[0][commonwareTxsSucceeded] + metrics[0][commonwareTxsReverted]
	for _, m := range metrics {
		executed += m[commonwareTxsRejected]
		finalized = max(finalized, int64(m[commonwareFinalizedHeight]))
	}
	return executed, finalized, nil
}

// Send replays the pre-signed batches, each worker's in order. A worker keeps
// to one validator, as the load generator's own sender does.
func (l *commonwareLoad) Send(ctx context.Context, watermark int64) (bench.BroadcastStats, error) {
	streams, err := readCommonwareLoad(commonwareLoadFile(l.spec, l.node))
	if err != nil {
		return bench.BroadcastStats{}, err
	}
	if l.executed, _, err = l.progress(ctx); err != nil {
		return bench.BroadcastStats{}, err
	}
	urls := make([]string, len(l.ingress))
	for i, v := range l.ingress {
		urls[i] = commonwareIngressURL(l.spec, v) + "/txs"
	}

	var throttled atomic.Int64
	stats := bench.BroadcastRequests(ctx, bench.Sender[commonwareBatch]{
		Size: func(batch commonwareBatch) int { return batch.txs },
		Send: func(ctx context.Context, worker int, batch commonwareBatch) ([]string, error) {
			return postCommonwareBatch(ctx, l.client, urls[worker%len(urls)], batch, &throttled)
		},
		PoolDepth: atMostEvery(250*time.Millisecond, l.pending),
	}, streams, watermark)
	stats.Throttled = int(throttled.Load())
	// The mempools admit a load faster than they are sampled, so they are at
	// their deepest as the send ends: read them once more.
	if depth, err := l.pending(ctx); err == nil {
		stats.MaxPending, stats.PoolUnknown = max(stats.MaxPending, depth), false
	}
	return stats, nil
}

// atMostEvery shares one reading among the callers of a reader too costly to
// run for each: a validator's metrics page runs to hundreds of kilobytes.
func atMostEvery(maxAge time.Duration, read func(context.Context) (int64, error)) func(context.Context) (int64, error) {
	var (
		mu     sync.Mutex
		readAt time.Time
		value  int64
		err    error
	)
	return func(ctx context.Context) (int64, error) {
		mu.Lock()
		defer mu.Unlock()
		if readAt.IsZero() || time.Since(readAt) >= maxAge {
			value, err = read(ctx)
			readAt = time.Now()
		}
		return value, err
	}
}

// Settle waits for the chain to execute what its mempools took, or to stop
// making progress on it, and then for the indexer behind the JSON-RPC server to
// publish the blocks that hold it. Neither is immediate: a transaction is
// proposed a few blocks after it is sent, and the indexer trails consensus.
func (l *commonwareLoad) Settle(ctx context.Context, sent bench.BroadcastStats) error {
	want := l.executed + float64(sent.Sent-sent.Rejected-sent.Failed)
	last, movedAt := l.executed, time.Now()
	for {
		executed, finalized, err := l.progress(ctx)
		if err != nil {
			return err
		}
		if executed < want && executed <= last && time.Since(movedAt) >= l.stalled {
			fmt.Printf("[bench] %.0f of the load's transactions were never executed: nothing moved for %s\n", want-executed, l.stalled)
			executed = want
		}
		if executed >= want {
			return bench.WaitForCatchUp(ctx, l.client, l.rpcURL, finalized, l.stalled)
		}
		if executed > last {
			last, movedAt = executed, time.Now()
		}
		if err := bench.Sleep(ctx, 500*time.Millisecond); err != nil {
			return err
		}
	}
}

// postCommonwareBatch posts one pre-signed batch and returns a message for each
// transaction the mempool refused. A full mempool answers 429: the batch is
// sent again until it is taken, since skipping it would leave a gap in its
// senders' nonces, and throttled counts the wait.
func postCommonwareBatch(ctx context.Context, client *http.Client, url string, batch commonwareBatch, throttled *atomic.Int64) ([]string, error) {
	const unansweredRetries = 3
	backoff := 25 * time.Millisecond
	for unanswered := 0; ; {
		status, reply, err := postBytes(ctx, client, url, batch.body)
		switch {
		case err != nil || status/100 == 5:
			if err == nil {
				err = fmt.Errorf("HTTP %d: %s", status, bytes.TrimSpace(reply))
			}
			if unanswered++; unanswered > unansweredRetries {
				return nil, err
			}
			if waitErr := bench.Sleep(ctx, time.Second); waitErr != nil {
				return nil, waitErr
			}
		case status == http.StatusTooManyRequests:
			throttled.Add(1)
			if waitErr := bench.Sleep(ctx, backoff); waitErr != nil {
				return nil, waitErr
			}
			backoff = min(2*backoff, 200*time.Millisecond)
		case status != http.StatusOK:
			// Refused whole, e.g. a batch in which no transaction validates.
			return slices.Repeat([]string{string(bytes.TrimSpace(reply))}, batch.txs), nil
		default:
			var result struct {
				Rejected int `json:"rejected"`
			}
			if err := json.Unmarshal(reply, &result); err != nil {
				return nil, fmt.Errorf("decode ingress reply %q: %w", reply, err)
			}
			return slices.Repeat([]string{"rejected by the mempool"}, result.Rejected), nil
		}
	}
}

// postBytes posts body and returns the reply's status and content.
func postBytes(ctx context.Context, client *http.Client, url string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	reply, err := io.ReadAll(resp.Body)
	return resp.StatusCode, reply, err
}
