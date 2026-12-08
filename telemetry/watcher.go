package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"time"
)

// startPodWatcher is the single source of truth for routable pods. Every (re)connect without
// a resourceVersion replays the current state as ADDED events, so we reset and rebuild.
// Only pods labelled app=benchmark-app are watched, so unrelated pods are never routed to.
func startPodWatcher(ctx context.Context, kube *KubeClient, cache *CacheStore, notifier *PodNotifier, hosts *SpinHostManager) {
	watchURL := fmt.Sprintf("%s/api/v1/namespaces/%s/pods?watch=true&labelSelector=%s",
		kube.baseURL, kube.namespace, url.QueryEscape("app="+appLabelValue))

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, watchURL, nil)
		if err != nil {
			time.Sleep(2 * time.Second)
			continue
		}

		resp, err := kube.http.Do(req)
		if err != nil {
			log.Printf("Watch connection failed, reconnecting in 2s: %v", err)
			time.Sleep(2 * time.Second)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			log.Printf("Watch returned status %d, reconnecting in 2s", resp.StatusCode)
			time.Sleep(2 * time.Second)
			continue
		}

		cache.ResetWarmPods()
		log.Printf("Pod watch connected (app=%s)", appLabelValue)

		// json.Decoder instead of bufio.Scanner: pod objects with managedFields can exceed
		// Scanner's 64KB token limit, which would silently kill the stream.
		dec := json.NewDecoder(resp.Body)
		for {
			var event struct {
				Type   string   `json:"type"`
				Object PodItems `json:"object"`
			}
			if err := dec.Decode(&event); err != nil {
				log.Printf("Watch stream ended: %v", err)
				break
			}
			if event.Type == "ERROR" {
				log.Printf("Watch returned ERROR event, reconnecting")
				break
			}
			if event.Type == "BOOKMARK" {
				continue
			}

			pod := event.Object
			active, routable := toActivePod(pod)
			if event.Type == "DELETED" || !routable {
				if cache.RemoveWarmPod(pod.Metadata.Name) {
					log.Printf("Pod no longer routable: [%s]", pod.Metadata.Name)
				}
				if pod.Metadata.Labels[roleLabel] == roleSpinHost {
					hosts.Kick()
				}
				if event.Type != "DELETED" {
					if reason := startupFailure(pod); reason != "" {
						notifier.Publish(pod.Metadata.Name, PodEvent{Err: errors.New(reason)})
					}
				}
				continue
			}

			if cache.UpsertWarmPod(active) {
				log.Printf("Pod routable: [%s] runtime=%s role=%s node=%s ip=%s",
					active.Name, active.Runtime, active.Role, active.NodeName, active.IP)
			}
			notifier.Publish(active.Name, PodEvent{IP: active.IP})
		}
		resp.Body.Close()
		time.Sleep(100 * time.Millisecond)
	}
}

// Waiting reasons that will not resolve on their own within a startup window.
var fatalWaitingReasons = map[string]bool{
	"ErrImagePull":               true,
	"ImagePullBackOff":           true,
	"ErrImageNeverPull":          true,
	"InvalidImageName":           true,
	"CrashLoopBackOff":           true,
	"CreateContainerError":       true,
	"CreateContainerConfigError": true,
	"RunContainerError":          true,
}

// startupFailure returns a human-readable reason if the pod can no longer become ready.
func startupFailure(item PodItems) string {
	if item.Status.Phase == "Failed" {
		return fmt.Sprintf("pod failed: %s %s", item.Status.Reason, item.Status.Message)
	}
	for _, cs := range item.Status.ContainerStatuses {
		if w := cs.State.Waiting; w != nil && fatalWaitingReasons[w.Reason] {
			return fmt.Sprintf("container %s: %s: %s", cs.Name, w.Reason, w.Message)
		}
		if t := cs.State.Terminated; t != nil {
			return fmt.Sprintf("container %s exited (code %d): %s %s", cs.Name, t.ExitCode, t.Reason, t.Message)
		}
	}
	return ""
}

// toActivePod reports whether a pod can receive traffic: Running, has an IP,
// Ready=True and is not terminating.
func toActivePod(item PodItems) (ActivePod, bool) {
	if item.Metadata.DeletionTimestamp != "" {
		return ActivePod{}, false
	}
	if item.Status.Phase != "Running" || item.Status.PodIP == "" {
		return ActivePod{}, false
	}

	isReady := false
	for _, cond := range item.Status.Conditions {
		if cond.Type == "Ready" && cond.Status == "True" {
			isReady = true
			break
		}
	}
	if !isReady {
		return ActivePod{}, false
	}

	runtime := item.Spec.Runtime
	if runtime == "" {
		runtime = "runc"
	}

	return ActivePod{
		Name:     item.Metadata.Name,
		IP:       item.Status.PodIP,
		Runtime:  runtime,
		NodeName: item.Spec.NodeName,
		Role:     item.Metadata.Labels[roleLabel],
	}, true
}
