// Client-side benchmark through the SmartBroker (Go replacement for run.sh).
//
// Routing policy (proxy): ready runc pod exists -> runc; heavy request -> runc (cold start);
// otherwise -> fresh Wasm instance in the warm Spin host.
//
// Payload: every request is a GET carrying a signed HS256 JWT in the Authorization header.
// Both apps verify the signature and expiry and return the claims, so this measures a small,
// short-lived workload where the cold-start cost dominates.
//
// -runc-mode=cold: runc pods are deleted after every iteration, so light requests hit Spin
//
//	and every heavy request cold-starts a runc pod.
//
// -runc-mode=warm: one runc pod is kept alive, so with -prefer-warm-runc (proxy default)
//
//	all requests are served by runc.
//
// The runtime/start mode actually used is taken from the proxy's X-Smart-* response headers.
package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/homedir"
)

// Everything the proxy may route to except the Spin hosts (also matches old unlabelled pods).
const coldSelector = "app=benchmark-app,role!=spin-host"

type record struct {
	Timestamp  string  `json:"timestamp"`
	Method     string  `json:"method"`
	Path       string  `json:"path"`
	BytesIn    int     `json:"bytes_in"`
	Request    string  `json:"request"`
	Runtime    string  `json:"runtime"`
	StartMode  string  `json:"start_mode"`
	RuncMode   string  `json:"runc_mode"`
	Run        int     `json:"run"`
	Status     int     `json:"status"`
	DurationMs float64 `json:"duration_ms"`
	Error      string  `json:"error,omitempty"`
}

type bench struct {
	client    *http.Client
	cs        *kubernetes.Clientset
	broker    string
	namespace string
	runcMode  string
	token     string
	enc       *json.Encoder
}

const jwtSecret = "bachelor-benchmark-secret"

func makeJWT(secret string, ttl time.Duration) string {
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	claims := enc.EncodeToString([]byte(fmt.Sprintf(
		`{"sub":"benchmark","name":"bachelor thesis","role":"user","exp":%d}`, time.Now().Add(ttl).Unix())))
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(header + "." + claims))
	return header + "." + claims + "." + enc.EncodeToString(mac.Sum(nil))
}

func (b *bench) do(path string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, b.broker+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+b.token)
	return b.client.Do(req)
}

func main() {
	broker := flag.String("broker", "http://localhost:8081", "SmartBroker base URL")
	namespace := flag.String("namespace", "default", "Kubernetes namespace")
	runs := flag.Int("runs", 100, "Iterations (one light + one heavy request each)")
	outPath := flag.String("out", "client_timings.jsonl", "Output JSONL file (appended)")
	runcMode := flag.String("runc-mode", "cold", "cold: delete runc pods after every iteration. warm: keep one runc pod alive")
	timeout := flag.Duration("timeout", 30*time.Second, "Per-request timeout")
	flag.Parse()

	if *runcMode != "cold" && *runcMode != "warm" {
		log.Fatalf("-runc-mode must be cold or warm, got %q", *runcMode)
	}

	kubeconfig := os.Getenv("KUBECONFIG")
	if kubeconfig == "" {
		kubeconfig = filepath.Join(homedir.HomeDir(), ".kube", "config")
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		log.Fatalf("kubeconfig: %v", err)
	}
	cfg.QPS = 500
	cfg.Burst = 1000
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		log.Fatalf("clientset: %v", err)
	}

	f, err := os.OpenFile(*outPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		log.Fatalf("open %s: %v", *outPath, err)
	}
	defer f.Close()

	b := &bench{
		// Keep-alive to the proxy, so we measure the proxy + backend and not TCP setup to localhost.
		client: &http.Client{
			Timeout:   *timeout,
			Transport: &http.Transport{MaxIdleConnsPerHost: 16, IdleConnTimeout: 90 * time.Second},
		},
		cs:        cs,
		broker:    *broker,
		namespace: *namespace,
		runcMode:  *runcMode,
		token:     makeJWT(jwtSecret, 24*time.Hour),
		enc:       json.NewEncoder(f),
	}
	ctx := context.Background()

	if err := b.deleteColdPods(ctx); err != nil {
		log.Fatalf("initial cleanup: %v", err)
	}

	log.Printf("Waiting for the warm Spin host to serve traffic...")
	if !b.waitForOK("/", 60*time.Second) {
		log.Fatalf("Spin host did not answer 200 on / within 60s")
	}
	b.warmup("/", 10)

	if b.runcMode == "warm" {
		log.Printf("Starting a runc pod for warm measurements...")
		if !b.waitForOK("/?heavy=true", 60*time.Second) {
			log.Fatalf("runc pod did not answer 200 within 60s")
		}
		b.warmup("/?heavy=true", 10)
	}

	start := time.Now()
	for i := 1; i <= *runs; i++ {
		b.runOne("light", "/", i)
		b.runOne("heavy", "/?heavy=true", i)

		// Remove the runc pod so the next light request is not redirected to it.
		if b.runcMode == "cold" {
			if err := b.deleteColdPods(ctx); err != nil {
				log.Printf("cleanup after run %d: %v", i, err)
			}
		}
	}
	if err := b.deleteColdPods(ctx); err != nil {
		log.Printf("final cleanup: %v", err)
	}
	log.Printf("Done in %s, results appended to %s", time.Since(start).Round(time.Millisecond), *outPath)
}

func (b *bench) runOne(kind, path string, run int) {
	rec := record{
		Method:    http.MethodGet,
		Path:      path,
		Request:   kind,
		Runtime:   "unknown",
		StartMode: "unknown",
		RuncMode:  b.runcMode,
		Run:       run,
	}

	t0 := time.Now()
	resp, err := b.do(path)
	if err == nil {
		// Include the body transfer, like curl's time_total.
		_, err = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	rec.DurationMs = float64(time.Since(t0).Microseconds()) / 1000
	rec.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)

	if resp != nil {
		rec.Status = resp.StatusCode
		if v := resp.Header.Get("X-Smart-Runtime"); v != "" {
			rec.Runtime = v
		}
		if v := resp.Header.Get("X-Smart-Start-Mode"); v != "" {
			rec.StartMode = v
		}
	}
	if err != nil {
		rec.Error = err.Error()
	}

	if err := b.enc.Encode(rec); err != nil {
		log.Printf("write record: %v", err)
	}
	fmt.Printf("run=%d %-5s status=%d runtime=%s start=%s %.3fms\n",
		run, kind, rec.Status, rec.Runtime, rec.StartMode, rec.DurationMs)
}

func (b *bench) get(path string) int {
	resp, err := b.do(path)
	if err != nil {
		return 0
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func (b *bench) waitForOK(path string, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if b.get(path) == http.StatusOK {
			return true
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false
}

func (b *bench) warmup(path string, n int) {
	for range n {
		b.get(path)
	}
}

// deleteColdPods force-deletes (grace period 0) all non-Spin-host benchmark pods and waits
// until they are gone from the API, so the proxy's watcher has dropped them from its cache.
// kubectl delete --wait used the default 30s grace period, which made run.sh so slow.
func (b *bench) deleteColdPods(ctx context.Context) error {
	pods := b.cs.CoreV1().Pods(b.namespace)
	list, err := pods.List(ctx, metav1.ListOptions{LabelSelector: coldSelector})
	if err != nil {
		return err
	}
	if len(list.Items) == 0 {
		return nil
	}

	grace := int64(0)
	for _, p := range list.Items {
		if err := pods.Delete(ctx, p.Name, metav1.DeleteOptions{GracePeriodSeconds: &grace}); err != nil {
			log.Printf("delete %s: %v", p.Name, err)
		}
	}

	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		list, err := pods.List(ctx, metav1.ListOptions{LabelSelector: coldSelector})
		if err != nil {
			return err
		}
		if len(list.Items) == 0 {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("pods matching %q still present after 60s", coldSelector)
}
