//go:build loadtest

package telemetry

// Task 11 qualification C1 (in process): the delivery throughput of the real
// sender, queue, client and ingest handler, with the telemetry reporter on the
// same client (the shared HTTP transport is the only resource telemetry
// shares with delivery) in four endpoint modes, against telemetry disabled.
// The reporter runs every 50 ms instead of every ≥ 15 s, 300 times the
// highest legitimate rate, to make any interference visible.
//
//	MAGNETICO_TELEMETRY_OUT   directory for the JSON lines (created)
//	MAGNETICO_TELEMETRY_C1_RECORDS  records per run (default 20000)

import (
	"context"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skobkin/magnetico-web/codec"
	"github.com/skobkin/magnetico-web/internal/crawler"
	"github.com/skobkin/magnetico-web/internal/crawlqueue"
	"github.com/skobkin/magnetico-web/internal/ingest/crawlerauth"
	"github.com/skobkin/magnetico-web/internal/ingest/existence"
	"github.com/skobkin/magnetico-web/internal/ingest/pgqueue"
	"github.com/skobkin/magnetico-web/internal/ingest/record"
	"github.com/skobkin/magnetico-web/internal/ingest/server"
	"github.com/skobkin/magnetico-web/persistence"
)

type acceptAll struct{ n atomic.Int64 }

func (a *acceptAll) Admit(_ context.Context, items []pgqueue.Item) (pgqueue.AdmitResult, error) {
	a.n.Add(int64(len(items)))
	return pgqueue.AdmitResult{Inserted: len(items)}, nil
}

type noExist struct{}

func (noExist) Check(_ context.Context, h [][20]byte) existence.Result {
	return existence.Result{Missing: h}
}

type oneAuth struct{}

func (oneAuth) Authenticate(_ context.Context, bearer string) (crawlerauth.Identity, error) {
	if bearer != token {
		return crawlerauth.Identity{}, crawlerauth.ErrUnauthorized
	}
	return crawlerauth.Identity{CrawlerID: "00000000-0000-4000-8000-000000000001"}, nil
}

func TestQualifyC1DeliveryThroughput(t *testing.T) {
	records := 20000
	if v, err := strconv.Atoi(os.Getenv("MAGNETICO_TELEMETRY_C1_RECORDS")); err == nil && v > 0 {
		records = v
	}
	for round := 1; round <= 3; round++ {
		for _, mode := range []string{"disabled", "ok", "503", "hang", "404"} {
			res := runDelivery(t, mode, records)
			res["round"] = round
			b, _ := json.Marshal(res)
			t.Logf("c1 %s", b)
			if dir := os.Getenv("MAGNETICO_TELEMETRY_OUT"); dir != "" {
				_ = os.MkdirAll(dir, 0o755)
				f, err := os.OpenFile(filepath.Join(dir, "c1.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
				if err == nil {
					_, _ = f.Write(append(b, '\n'))
					f.Close()
				}
			}
		}
	}
}

func runDelivery(t *testing.T, mode string, records int) map[string]any {
	adm := &acceptAll{}
	srv, err := server.New(server.Config{Auth: oneAuth{}, Queue: adm, Exist: noExist{}, Logger: log.New(nopWriter{}, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	ingest := srv.Handler()
	var telemetryCalls atomic.Int64
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/ingest/v1/telemetry" {
			ingest.ServeHTTP(w, r)
			return
		}
		telemetryCalls.Add(1)
		switch mode {
		case "ok":
			w.WriteHeader(http.StatusAccepted)
		case "503":
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
		case "404":
			http.NotFound(w, r)
		case "hang":
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
	}))
	defer ts.Close()
	defer close(release)

	q, err := crawlqueue.Open(crawlqueue.Options{Dir: t.TempDir(), Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	for i := range records {
		h := sha1.Sum([]byte("c1/" + strconv.Itoa(i)))
		b, err := record.Encode(record.Record{InfoHash: h, Name: fmt.Sprintf("c1 %08d", i), TotalSize: 10, DiscoveredOn: 1_800_000_000 + int64(i),
			Files: []persistence.File{{Path: "f.bin", Size: 10}}}, codec.DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := q.Append(context.Background(), h, record.Version, b); err != nil {
			t.Fatal(err)
		}
	}
	client, err := crawler.NewClient(ts.URL, token, nil)
	if err != nil {
		t.Fatal(err)
	}
	counters := &crawler.Counters{}
	sender := crawler.NewSender(q, client, counters, nil)
	var rep *Reporter
	if mode != "disabled" {
		rep = New(Sources{Counters: counters, Pipeline: &fakePipeline{}, Queue: q, Sink: &fakeSink{}, DHT: fakeDHT{}, Egress: fakeEgress{}},
			Options{Interval: 50 * time.Millisecond, Send: client, Build: BuildOf("0.8.0", "unknown", "go1.27.4", "linux", "amd64"), Config: testConfig()})
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	start := time.Now()
	if rep != nil {
		rep.Start()
	}
	go func() { defer close(done); sender.Run(ctx, 5*time.Second) }()
	for q.Stats().QueueRecords > 0 && time.Since(start) < 5*time.Minute {
		time.Sleep(10 * time.Millisecond)
	}
	elapsed := time.Since(start)
	cancel()
	<-done
	shutdown := time.Duration(0)
	if rep != nil {
		s := time.Now()
		rep.Shutdown(true)
		shutdown = time.Since(s)
	}
	return map[string]any{"mode": mode, "records": records, "acked": adm.n.Load(), "seconds": elapsed.Seconds(),
		"records_per_s": float64(adm.n.Load()) / elapsed.Seconds(), "telemetry_requests": telemetryCalls.Load(),
		"reporter_shutdown_s": shutdown.Seconds()}
}

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }
