package main

import (
	"sync"
)

// PodNotifier Go channels are like pipes in C/UNIX
type PodNotifier struct {
	mu          sync.Mutex
	subscribers map[string][]chan PodEvent
}

func NewPodNotifier() *PodNotifier {
	return &PodNotifier{
		subscribers: make(map[string][]chan PodEvent),
	}
}

func (pn *PodNotifier) Subscribe(podName string) chan PodEvent {
	pn.mu.Lock()
	defer pn.mu.Unlock()

	ch := make(chan PodEvent, 1)
	pn.subscribers[podName] = append(pn.subscribers[podName], ch)
	return ch
}

func (pn *PodNotifier) Unsubscribe(podName string, ch chan PodEvent) {
	pn.mu.Lock()
	defer pn.mu.Unlock()

	subs := pn.subscribers[podName]
	for i, sub := range subs {
		if sub == ch {
			pn.subscribers[podName] = append(subs[:i], subs[i+1:]...)
			close(ch)
			break
		}
	}
}

func (pn *PodNotifier) Publish(podName string, ev PodEvent) {
	pn.mu.Lock()
	defer pn.mu.Unlock()

	if subs, exists := pn.subscribers[podName]; exists {
		for _, ch := range subs {
			select {
			case ch <- ev:
			default:
			}
		}
		delete(pn.subscribers, podName)
	}
}
