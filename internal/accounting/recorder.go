package accounting

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

type Recorder struct {
	Journal        *Journal
	correlationKey []byte
	metrics        *Metrics
	cancel         context.CancelFunc
	wg             sync.WaitGroup
	failures       atomic.Uint64
	position       atomic.Uint64
}

func NewRecorder(j *Journal) *Recorder {
	ctx, cancel := context.WithCancel(context.Background())
	r := &Recorder{Journal: j, metrics: NewMetrics(), cancel: cancel}
	r.position.Store(j.StartPosition())
	r.wg.Go(func() { r.collect(ctx) })
	return r
}

func (r *Recorder) Record(e Event) bool {
	return r != nil && r.Journal != nil && r.Journal.Enqueue(e)
}

func (r *Recorder) Close() error {
	if r.cancel != nil {
		r.cancel()
		r.wg.Wait()
	}
	return r.Journal.Close()
}

// Follow committed records so the active worker sees streams finishing on the draining worker.
func (r *Recorder) collect(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		for range 16 {
			page, err := r.Journal.Replay(ctx, ReplayQuery{After: r.position.Load(), Resume: true, Limit: 500, MaxBytes: 1 << 20})
			if err != nil {
				r.failures.Add(1)
				break
			}
			if page.Expired {
				r.position.Store(page.Earliest - 1)
				r.failures.Add(1)
				break
			}
			for _, e := range page.Data {
				r.metrics.Observe(e)
			}
			if page.Position <= r.position.Load() {
				break
			}
			r.position.Store(page.Position)
			if page.Done {
				break
			}
		}
	}
}

func (r *Recorder) WritePrometheus(w io.Writer) {
	if r == nil || r.Journal == nil {
		return
	}
	r.metrics.WritePrometheus(w)
	queued, dropped, oldest := r.Journal.Stats()
	fmt.Fprintf(w, "subrouter_accounting_queued %d\nsubrouter_accounting_dropped_total %d\nsubrouter_accounting_oldest_position %d\nsubrouter_accounting_metrics_position %d\nsubrouter_accounting_replay_errors_total %d\n", queued, dropped, oldest, r.position.Load(), r.failures.Load())
}

func (r *Recorder) SetCorrelationKey(key []byte) { r.correlationKey = append([]byte(nil), key...) }

// Domain separation keeps correlation material independent of cursor signing.
func (r *Recorder) Reference(pool, namespace, value string) string {
	if r == nil || r.Journal == nil || value == "" || len(value) > 4096 {
		return ""
	}
	master := r.correlationKey
	if len(master) == 0 {
		master = r.Journal.Identity().CursorKey
	}
	key := hmac.New(sha256.New, master)
	io.WriteString(key, "subrouter/correlation/v1/"+pool)
	mac := hmac.New(sha256.New, key.Sum(nil))
	for _, field := range []string{pool, namespace, value} {
		mac.Write(binary.BigEndian.AppendUint32(nil, uint32(len(field))))
		io.WriteString(mac, field)
	}
	return "v1_" + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
