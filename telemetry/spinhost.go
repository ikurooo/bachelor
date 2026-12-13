package main

import (
	"context"
	"errors"
	"log"
	"time"
)

// SpinHostManager keeps exactly one long-lived Spin host per spin-capable node.
// The host stays warm; the app inside it is still instantiated fresh for every request.
type SpinHostManager struct {
	kube  *KubeClient
	cache *CacheStore
	image string
	kick  chan struct{}
}

func NewSpinHostManager(kube *KubeClient, cache *CacheStore, image string) *SpinHostManager {
	return &SpinHostManager{
		kube:  kube,
		cache: cache,
		image: image,
		kick:  make(chan struct{}, 1),
	}
}

func spinHostName(nodeName string) string {
	return "spin-host-" + nodeName
}

func (m *SpinHostManager) Run(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		m.reconcile(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-m.kick:
		}
	}
}

func (m *SpinHostManager) Kick() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

func (m *SpinHostManager) reconcile(ctx context.Context) {
	topo := m.cache.Get()
	for _, node := range topo.CompatibleNodes["spin"] {
		if hasReadyHost(topo.WarmPods["spin"], node) {
			continue
		}
		if err := m.Ensure(ctx, node); err != nil {
			log.Printf("Spin host reconcile for node [%s] failed: %v", node, err)
		}
	}
}

// Ensure creates the Spin host for a node if it does not exist yet.
func (m *SpinHostManager) Ensure(ctx context.Context, nodeName string) error {
	reqCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	name := spinHostName(nodeName)
	err := m.kube.createPod(reqCtx, spinHostManifest(name, m.kube.namespace, nodeName, m.image))
	if errors.Is(err, errPodExists) {
		return nil
	}
	if err == nil {
		log.Printf("Created Spin host [%s] on node [%s]", name, nodeName)
	}
	return err
}

func hasReadyHost(pods []ActivePod, nodeName string) bool {
	for _, p := range pods {
		if p.Role == roleSpinHost && p.NodeName == nodeName {
			return true
		}
	}
	return false
}
