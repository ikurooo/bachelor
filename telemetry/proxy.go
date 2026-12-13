package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

const readyTimeout = 15 * time.Second

type routeError struct {
	status int
	msg    string
}

func (e *routeError) Error() string { return e.msg }

type SmartBroker struct {
	kube           *KubeClient
	cache          *CacheStore
	notifier       *PodNotifier
	hosts          *SpinHostManager
	runcImage      string
	preferWarmRunc bool
	transport      http.RoundTripper
	rr             atomic.Uint64
	logWriter      io.Writer
	logCloser      io.Closer
	logMu          sync.Mutex
}

func NewSmartBroker(kube *KubeClient, cache *CacheStore, notifier *PodNotifier, hosts *SpinHostManager, runcImage, logPath string, preferWarmRunc bool) (*SmartBroker, error) {
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return nil, fmt.Errorf("open log file %q: %w", logPath, err)
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 1024
	transport.MaxIdleConnsPerHost = 256

	return &SmartBroker{
		kube:           kube,
		cache:          cache,
		notifier:       notifier,
		hosts:          hosts,
		runcImage:      runcImage,
		preferWarmRunc: preferWarmRunc,
		transport:      transport,
		logWriter:      f,
		logCloser:      f,
	}, nil
}

func (b *SmartBroker) Close() error {
	b.logMu.Lock()
	defer b.logMu.Unlock()

	if b.logCloser != nil {
		err := b.logCloser.Close()
		b.logCloser = nil
		b.logWriter = nil
		return err
	}
	return nil
}

type routeDecision struct {
	runtime string
	heavy   bool
	warm    *ActivePod
}

// selectRuntime is the routing policy, in order:
//  1. A ready runc pod exists -> runc (native is faster per request, and the pod costs nothing extra).
//  2. Heavy request           -> runc, cold-starting a pod (needs a native container).
//  3. Otherwise               -> spin: a fresh Wasm instance in the warm Spin host.
//
// Payload size is ignored for now: "heavy" is only set explicitly via ?heavy=true, so the
// benchmark can measure both runtimes at every size and find the crossover point first.
func (b *SmartBroker) selectRuntime(r *http.Request) routeDecision {
	heavy := r.URL.Query().Get("heavy") == "true"

	if b.preferWarmRunc {
		if pod, ok := b.pickWarm("runc"); ok {
			return routeDecision{runtime: "runc", heavy: heavy, warm: &pod}
		}
	}

	runtime := "spin"
	if heavy {
		runtime = "runc"
	}
	if pod, ok := b.pickWarm(runtime); ok {
		return routeDecision{runtime: runtime, heavy: heavy, warm: &pod}
	}
	return routeDecision{runtime: runtime, heavy: heavy}
}

func (b *SmartBroker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	startTime := time.Now()
	rec := &statusRecorder{ResponseWriter: w, statusCode: http.StatusOK}

	decision := b.selectRuntime(r)
	runtime := decision.runtime
	var (
		target    ActivePod
		startMode string
		routeTime time.Duration
	)

	defer func() {
		b.recordRequestLog(brokerLogEntry{
			Timestamp:  startTime.UTC().Format(time.RFC3339Nano),
			Method:     r.Method,
			Path:       r.URL.RequestURI(),
			BytesIn:    r.ContentLength,
			Heavy:      decision.heavy,
			Runtime:    runtime,
			StartMode:  startMode,
			PodName:    target.Name,
			Status:     rec.statusCode,
			RouteMs:    ms(routeTime),
			DurationMs: ms(time.Since(startTime)),
		})
	}()

	port := runcPort
	if runtime == "spin" {
		port = spinPort
	}

	var err error
	switch {
	case decision.warm != nil:
		target, startMode = *decision.warm, "warm"
	case runtime == "spin":
		target, startMode, err = b.startSpinHost(r.Context())
	default:
		target, startMode, err = b.coldStartRunc(r.Context())
	}
	routeTime = time.Since(startTime)

	rec.Header().Set("X-Smart-Runtime", runtime)
	rec.Header().Set("X-Smart-Start-Mode", startMode)

	if err != nil {
		var re *routeError
		if !errors.As(err, &re) {
			re = &routeError{status: http.StatusBadGateway, msg: err.Error()}
		}
		log.Printf("Routing %s request failed: %s", runtime, re.msg)
		http.Error(rec, re.msg, re.status)
		return
	}

	targetURL := &url.URL{Scheme: "http", Host: net.JoinHostPort(target.IP, fmt.Sprint(port))}
	transport := b.transport
	if startMode == "cold" {
		log.Printf("Routing %s request to freshly started pod [%s] (%s)", runtime, target.Name, targetURL.Host)
		transport = &coldStartTransport{transport: b.transport}
	}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(preq *httputil.ProxyRequest) {
			preq.SetURL(targetURL)
			preq.SetXForwarded()
		},
		Transport: transport,
	}
	proxy.ServeHTTP(rec, r)
}

// startSpinHost is only reached when no Spin host is ready (e.g. first request after startup).
// Once the host is up, every later request is served warm by selectRuntime.
func (b *SmartBroker) startSpinHost(ctx context.Context) (ActivePod, string, error) {
	nodes := b.cache.Get().CompatibleNodes["spin"]
	if len(nodes) == 0 {
		return ActivePod{}, "", &routeError{http.StatusServiceUnavailable, "503 - No cluster nodes support runtime: spin"}
	}
	node := nodes[0]
	name := spinHostName(node)

	ch := b.notifier.Subscribe(name)
	defer b.notifier.Unsubscribe(name, ch)

	if pod, ok := b.pickWarm("spin"); ok {
		return pod, "warm", nil
	}

	log.Printf("No ready Spin host, bootstrapping [%s] on node [%s]", name, node)
	if err := b.hosts.Ensure(ctx, node); err != nil {
		return ActivePod{}, "", &routeError{http.StatusServiceUnavailable, "503 - Failed to start Spin host: " + err.Error()}
	}

	ip, err := b.waitReady(ctx, name, ch)
	if err != nil {
		return ActivePod{}, "", err
	}
	return ActivePod{Name: name, IP: ip, Runtime: "spin", NodeName: node, Role: roleSpinHost}, "cold", nil
}

// coldStartRunc creates a new runc pod; only reached when selectRuntime found no ready runc pod.
func (b *SmartBroker) coldStartRunc(ctx context.Context) (ActivePod, string, error) {
	nodes := b.cache.Get().CompatibleNodes["runc"]
	if len(nodes) == 0 {
		return ActivePod{}, "", &routeError{http.StatusServiceUnavailable, "503 - No cluster nodes support runtime: runc"}
	}
	node := nodes[0]
	name := fmt.Sprintf("cold-runc-%d", time.Now().UnixNano())

	ch := b.notifier.Subscribe(name)
	defer b.notifier.Unsubscribe(name, ch)

	if err := b.kube.createPod(ctx, runcColdManifest(name, b.kube.namespace, node, b.runcImage)); err != nil {
		return ActivePod{}, "", &routeError{http.StatusServiceUnavailable, "503 - Failed to trigger cold start: " + err.Error()}
	}

	ip, err := b.waitReady(ctx, name, ch)
	if err != nil {
		return ActivePod{Name: name}, "", err
	}
	return ActivePod{Name: name, IP: ip, Runtime: "runc", NodeName: node, Role: roleCold}, "cold", nil
}

func (b *SmartBroker) waitReady(ctx context.Context, name string, ch chan PodEvent) (string, error) {
	waitCtx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()

	select {
	case <-waitCtx.Done():
		diag := b.kube.diagnosePod(name)
		return "", &routeError{http.StatusGatewayTimeout,
			fmt.Sprintf("504 - Pod [%s] not ready after %s: %s", name, readyTimeout, diag)}
	case ev := <-ch:
		if ev.Err != nil {
			return "", &routeError{http.StatusBadGateway,
				fmt.Sprintf("502 - Pod [%s] failed to start: %v", name, ev.Err)}
		}
		return ev.IP, nil
	}
}

// pickWarm round-robins over routable pods of a runtime.
func (b *SmartBroker) pickWarm(runtime string) (ActivePod, bool) {
	pods := b.cache.Get().WarmPods[runtime]
	if len(pods) == 0 {
		return ActivePod{}, false
	}
	i := b.rr.Add(1)
	return pods[i%uint64(len(pods))], true
}

// coldStartTransport retries dial errors: a runc pod is Ready as soon as its container
// starts, which can be slightly before the app binds its port. The body is buffered because
// a failed attempt closes it, so a retry would otherwise send an empty message.
type coldStartTransport struct {
	transport http.RoundTripper
}

func (t *coldStartTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	const maxRetries = 10
	var (
		resp *http.Response
		err  error
	)

	var body []byte
	if req.Body != nil {
		if body, err = io.ReadAll(req.Body); err != nil {
			return nil, err
		}
		_ = req.Body.Close()
	}

	for i := range maxRetries {
		if req.Body != nil {
			req.Body = io.NopCloser(bytes.NewReader(body))
		}
		resp, err = t.transport.RoundTrip(req)
		if err == nil {
			return resp, nil
		}

		var netErr *net.OpError
		if errors.As(err, &netErr) && netErr.Op == "dial" {
			log.Printf("Pod is booting up, connection refused. Retrying in 100ms... (Attempt %d/%d)", i+1, maxRetries)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		return nil, err
	}
	return nil, err
}

func (b *SmartBroker) recordRequestLog(entry brokerLogEntry) {
	line, err := json.Marshal(entry)
	if err != nil {
		log.Printf("failed to marshal timing log: %v", err)
		return
	}

	b.logMu.Lock()
	defer b.logMu.Unlock()

	if b.logWriter != nil {
		_, _ = fmt.Fprintf(b.logWriter, "%s\n", line)
	}
}

func ms(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000.0
}
