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
	"time"
)

type SmartBroker struct {
	cache     *CacheStore
	notifier  *PodNotifier
	client    *http.Client
	baseURL   string
	logWriter io.Writer
	logCloser io.Closer
	logMu     sync.Mutex
}

func NewSmartBroker(cache *CacheStore, notifier *PodNotifier, client *http.Client, baseURL, logPath string) (*SmartBroker, error) {
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return nil, fmt.Errorf("open log file %q: %w", logPath, err)
	}

	return &SmartBroker{
		cache:     cache,
		notifier:  notifier,
		client:    client,
		baseURL:   baseURL,
		logWriter: f,
		logCloser: f,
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

// Overridable via -spin-image / -runc-image flags in main.
var (
	spinImage = "ttl.sh/hello-spin:24h"
	runcImage = "docker.io/library/rust-native:latest"
)

func runtimeConfig(runtime string) (image string, port int) {
	if runtime == "runc" {
		return runcImage, 3000
	}
	return spinImage, 80
}

func (b *SmartBroker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	startTime := time.Now()
	rec := &statusRecorder{
		ResponseWriter: w,
		statusCode:     http.StatusOK,
	}

	startMode := "warm"
	podName := ""
	desiredRuntime := "spin"

	defer func() {
		elapsed := time.Since(startTime)
		b.recordRequestLog(brokerLogEntry{
			Timestamp:  startTime.UTC().Format(time.RFC3339Nano),
			Method:     r.Method,
			Path:       r.URL.RequestURI(),
			BytesIn:    r.ContentLength,
			Runtime:    desiredRuntime,
			StartMode:  startMode,
			PodName:    podName,
			Status:     rec.statusCode,
			DurationMs: float64(elapsed.Microseconds()) / 1000.0,
		})
	}()

	topo := b.cache.Get()

	const payloadThreshold = 500 * 1024
	if r.ContentLength > payloadThreshold || r.URL.Query().Get("heavy") == "true" {
		desiredRuntime = "runc"
		log.Printf("Payload size (%d bytes) exceeds threshold. Routing to Docker (runc)", r.ContentLength)
	} else {
		log.Printf("Payload size (%d bytes) is lightweight. Routing to Spin Wasm (spin)", r.ContentLength)
	}

	_, targetPort := runtimeConfig(desiredRuntime)

	var targetPod *ActivePod
	if warmPods, exists := topo.WarmPods[desiredRuntime]; exists && len(warmPods) > 0 {
		targetPod = &warmPods[0]
	}

	var targetStr string
	var transport http.RoundTripper = http.DefaultTransport

	if targetPod == nil {
		startMode = "cold"
		log.Printf("No warm instance found for runtime: [%s]. Initiating event-driven cold start...", desiredRuntime)

		eligibleNodes := topo.CompatibleNodes[desiredRuntime]
		if len(eligibleNodes) == 0 {
			http.Error(rec, fmt.Sprintf("503 - No cluster nodes support runtime: %s", desiredRuntime), http.StatusServiceUnavailable)
			return
		}

		targetNodeName := eligibleNodes[0]
		log.Printf("Selected compatible node [%s] for cold-starting [%s]", targetNodeName, desiredRuntime)

		podName = fmt.Sprintf("cold-%s-%d", desiredRuntime, time.Now().UnixNano())

		// Subscribe before creating the pod so a fast Ready event cannot be missed.
		podReadyChan := b.notifier.Subscribe(podName)
		defer b.notifier.Unsubscribe(podName, podReadyChan)

		if err := triggerColdStart(b.client, b.baseURL, "default", targetNodeName, desiredRuntime, podName); err != nil {
			log.Printf("Failed to trigger cold start pod: %v", err)
			http.Error(rec, "503 - Failed to trigger cold start", http.StatusServiceUnavailable)
			return
		}
		log.Printf("Subscribed to watch stream for cold-start pod [%s]. Waiting for ready event...", podName)

		waitCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()

		var podIP string
		select {
		case <-waitCtx.Done():
			diag := diagnosePod(b.client, b.baseURL, "default", podName)
			log.Printf("Cold start of [%s] timed out after 15s: %s", podName, diag)
			http.Error(rec, "504 - Gateway Timeout: Cold start took too long: "+diag, http.StatusGatewayTimeout)
			return
		case ev := <-podReadyChan:
			if ev.Err != nil {
				log.Printf("Cold start of [%s] failed: %v", podName, ev.Err)
				http.Error(rec, "502 - Cold start failed: "+ev.Err.Error(), http.StatusBadGateway)
				return
			}
			podIP = ev.IP
			log.Printf("Received instant pod IP via Watch stream: [%s]", podIP)
		}

		targetStr = fmt.Sprintf("http://%s:%d", podIP, targetPort)
		transport = &coldStartTransport{
			transport: http.DefaultTransport,
		}
		log.Printf("Routing queued request for [%s] to freshly warmed Pod at: [%s]", desiredRuntime, targetStr)
	} else {
		startMode = "warm"
		podName = targetPod.Name
		targetStr = fmt.Sprintf("http://%s:%d", targetPod.IP, targetPort)
		log.Printf("Routing warm request for [%s] to Pod: %s (%s)", desiredRuntime, targetPod.Name, targetStr)
	}

	targetURL, err := url.Parse(targetStr)
	if err != nil {
		http.Error(rec, "Internal proxy error parsing target IP", http.StatusInternalServerError)
		return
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

func triggerColdStart(client *http.Client, baseURL, namespace, nodeName, runtime, podName string) error {
	image, containerPort := runtimeConfig(runtime)

	containerSpec := map[string]any{
		"name":            "app",
		"image":           image,
		"imagePullPolicy": "IfNotPresent",
		"ports": []map[string]any{
			{"containerPort": containerPort},
		},
	}

	if runtime != "runc" {
		containerSpec["command"] = []string{"/"}
		containerSpec["env"] = []map[string]string{
			{
				"name":  "SPIN_HTTP_LISTEN_ADDR",
				"value": fmt.Sprintf("0.0.0.0:%d", containerPort),
			},
		}
	}

	podSpec := map[string]any{
		"nodeName":   nodeName,
		"containers": []map[string]any{containerSpec},
	}

	if runtime != "runc" {
		podSpec["runtimeClassName"] = runtime
	}

	podManifest := map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      podName,
			"namespace": namespace,
			"labels": map[string]string{
				"app": "benchmark-app",
			},
		},
		"spec": podSpec,
	}

	payload, err := json.Marshal(podManifest)
	if err != nil {
		return err
	}

	reqURL := fmt.Sprintf("%s/api/v1/namespaces/%s/pods", baseURL, namespace)

	req, err := http.NewRequest("POST", reqURL, bytes.NewBuffer(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("kubernetes rejected pod creation (status %d): %s", resp.StatusCode, string(bodyBytes))
	}

	return nil
}

// diagnosePod summarises why a cold-start pod is not ready: its phase, container states
// and the latest Warning event (sandbox/shim/CNI failures only show up as events).
func diagnosePod(client *http.Client, baseURL, namespace, podName string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	summary := "pod not found"
	podURL := fmt.Sprintf("%s/api/v1/namespaces/%s/pods/%s", baseURL, namespace, podName)
	if body, err := doRequest(ctx, client, podURL, ""); err == nil {
		var pod PodItems
		if json.Unmarshal(body, &pod) == nil {
			summary = fmt.Sprintf("phase=%s ip=%q", pod.Status.Phase, pod.Status.PodIP)
			for _, c := range pod.Status.Conditions {
				summary += fmt.Sprintf(" %s=%s", c.Type, c.Status)
			}
			for _, cs := range pod.Status.ContainerStatuses {
				if w := cs.State.Waiting; w != nil {
					summary += fmt.Sprintf(" container[%s]=waiting(%s: %s)", cs.Name, w.Reason, w.Message)
				}
				if t := cs.State.Terminated; t != nil {
					summary += fmt.Sprintf(" container[%s]=terminated(%s, code %d)", cs.Name, t.Reason, t.ExitCode)
				}
			}
		}
	} else {
		summary = fmt.Sprintf("could not fetch pod: %v", err)
	}

	eventsURL := fmt.Sprintf("%s/api/v1/namespaces/%s/events?fieldSelector=%s",
		baseURL, namespace, url.QueryEscape("involvedObject.name="+podName))
	if body, err := doRequest(ctx, client, eventsURL, ""); err == nil {
		var events struct {
			Items []struct {
				Type    string `json:"type"`
				Reason  string `json:"reason"`
				Message string `json:"message"`
			} `json:"items"`
		}
		if json.Unmarshal(body, &events) == nil {
			for i := len(events.Items) - 1; i >= 0; i-- {
				if e := events.Items[i]; e.Type == "Warning" {
					summary += fmt.Sprintf(" | last warning: %s: %s", e.Reason, e.Message)
					break
				}
			}
		}
	}
	return summary
}

type coldStartTransport struct {
	transport http.RoundTripper
}

func (t *coldStartTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	maxRetries := 10
	var resp *http.Response
	var err error

	for i := range maxRetries {
		resp, err = t.transport.RoundTrip(req)
		if err == nil {
			return resp, nil
		}

		if netErr, ok := errors.AsType[*net.OpError](err); ok {
			var scErr *net.AddrError
			if errors.As(netErr.Err, &scErr) || netErr.Op == "dial" {
				log.Printf("Pod is booting up, connection refused. Retrying in 100ms... (Attempt %d/%d)", i+1, maxRetries)
				time.Sleep(100 * time.Millisecond)
				continue
			}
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
