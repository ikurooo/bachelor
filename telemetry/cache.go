package main

import (
	"sync"
	"sync/atomic"
)

// CacheStore holds thread-safe cluster topology.
// Readers are lock-free (atomic snapshot); writers are serialised and copy-on-write.
type CacheStore struct {
	mu    sync.Mutex
	store atomic.Value // Stores Topology
}

func NewCacheStore() *CacheStore {
	c := &CacheStore{}
	c.store.Store(Topology{
		WarmPods:        make(map[string][]ActivePod),
		CompatibleNodes: make(map[string][]string),
	})
	return c
}

func (c *CacheStore) Get() Topology {
	return c.store.Load().(Topology)
}

func (c *CacheStore) UpdateNodes(compatible map[string][]string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	topo := c.Get()
	topo.CompatibleNodes = compatible
	c.store.Store(topo)
}

func (c *CacheStore) ResetWarmPods() {
	c.mu.Lock()
	defer c.mu.Unlock()

	topo := c.Get()
	topo.WarmPods = make(map[string][]ActivePod)
	c.store.Store(topo)
}

func (c *CacheStore) UpsertWarmPod(pod ActivePod) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	topo := c.Get()
	existed := containsWarmPod(topo.WarmPods, pod.Name)
	warm := copyWarmPodsWithout(topo.WarmPods, pod.Name)
	warm[pod.Runtime] = append(warm[pod.Runtime], pod)
	topo.WarmPods = warm
	c.store.Store(topo)
	return !existed
}

func (c *CacheStore) RemoveWarmPod(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	topo := c.Get()
	if !containsWarmPod(topo.WarmPods, name) {
		return false
	}
	topo.WarmPods = copyWarmPodsWithout(topo.WarmPods, name)
	c.store.Store(topo)
	return true
}

func containsWarmPod(warm map[string][]ActivePod, name string) bool {
	for _, pods := range warm {
		for _, p := range pods {
			if p.Name == name {
				return true
			}
		}
	}
	return false
}

func copyWarmPodsWithout(src map[string][]ActivePod, name string) map[string][]ActivePod {
	dst := make(map[string][]ActivePod, len(src))
	for runtime, pods := range src {
		kept := make([]ActivePod, 0, len(pods))
		for _, p := range pods {
			if p.Name != name {
				kept = append(kept, p)
			}
		}
		if len(kept) > 0 {
			dst[runtime] = kept
		}
	}
	return dst
}
