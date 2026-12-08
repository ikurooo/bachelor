package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"time"
)

func main() {
	k8sURL := flag.String("k8s", "http://localhost:8001", "Kubernetes API endpoint (kubectl proxy)")
	namespace := flag.String("namespace", "default", "Namespace for Spin hosts and runc pods")
	listen := flag.String("listen", ":8081", "Proxy listen address")
	logPath := flag.String("log", "logs.log", "Per-request timing log (JSONL)")
	spinImage := flag.String("spin-image", "ttl.sh/hello-spin:24h", "Image for the warm Spin hosts")
	runcImage := flag.String("runc-image", "docker.io/library/rust-native:latest", "Image for runc cold starts")
	preferWarmRunc := flag.Bool("prefer-warm-runc", true, "Route all requests to a ready runc pod when one exists. Disable to benchmark the Spin path in isolation")
	flag.Parse()

	ctx := context.Background()
	kube := &KubeClient{http: &http.Client{}, baseURL: *k8sURL, namespace: *namespace}
	cache := NewCacheStore()
	notifier := NewPodNotifier()
	hosts := NewSpinHostManager(kube, cache, *spinImage)

	syncNodes(ctx, kube, cache)
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			syncNodes(ctx, kube, cache)
		}
	}()

	go startPodWatcher(ctx, kube, cache, notifier, hosts)
	go hosts.Run(ctx)

	broker, err := NewSmartBroker(kube, cache, notifier, hosts, *runcImage, *logPath, *preferWarmRunc)
	if err != nil {
		log.Fatalf("Failed to create broker: %v", err)
	}
	defer broker.Close()

	log.Printf("Smart Broker proxy listening on %s (spin image %s, runc image %s)", *listen, *spinImage, *runcImage)
	if err := http.ListenAndServe(*listen, broker); err != nil {
		log.Fatalf("Proxy failed: %v", err)
	}
}

func syncNodes(ctx context.Context, kube *KubeClient, cache *CacheStore) {
	syncCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	compatible, err := kube.compatibleNodes(syncCtx)
	if err != nil {
		log.Printf("Node sync failed: %v", err)
		return
	}
	cache.UpdateNodes(compatible)
}
