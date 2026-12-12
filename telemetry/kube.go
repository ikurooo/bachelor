package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

const (
	spinPort = 80
	runcPort = 3000
)

var errPodExists = errors.New("pod already exists")

type KubeClient struct {
	http      *http.Client
	baseURL   string
	namespace string
}

func (k *KubeClient) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := k.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: status %d", path, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func (k *KubeClient) createPod(ctx context.Context, manifest map[string]any) error {
	payload, err := json.Marshal(manifest)
	if err != nil {
		return err
	}

	reqURL := fmt.Sprintf("%s/api/v1/namespaces/%s/pods", k.baseURL, k.namespace)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := k.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusCreated, http.StatusOK:
		return nil
	case http.StatusConflict:
		return errPodExists
	default:
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("kubernetes rejected pod creation (status %d): %s", resp.StatusCode, string(body))
	}
}

func (k *KubeClient) compatibleNodes(ctx context.Context) (map[string][]string, error) {
	body, err := k.get(ctx, "/api/v1/nodes")
	if err != nil {
		return nil, err
	}
	var nodes NodeInfo
	if err := json.Unmarshal(body, &nodes); err != nil {
		return nil, err
	}

	compatible := make(map[string][]string)
	for _, n := range nodes.Items {
		for _, h := range n.NodeStatus.NodeRuntimeHandlers {
			if h.Name == "" {
				continue
			}
			compatible[h.Name] = append(compatible[h.Name], n.Metadata.Name)
		}
	}
	return compatible, nil
}

func (k *KubeClient) diagnosePod(podName string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	summary := "pod not found"
	if body, err := k.get(ctx, fmt.Sprintf("/api/v1/namespaces/%s/pods/%s", k.namespace, podName)); err == nil {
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

	eventsPath := fmt.Sprintf("/api/v1/namespaces/%s/events?fieldSelector=%s",
		k.namespace, url.QueryEscape("involvedObject.name="+podName))
	if body, err := k.get(ctx, eventsPath); err == nil {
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

// spinHostManifest describes the long-lived Spin host for one node. The name is deterministic,
// so concurrent or repeated creates collapse into a single pod (409 Conflict).
func spinHostManifest(name, namespace, nodeName, image string) map[string]any {
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      name,
			"namespace": namespace,
			"labels": map[string]string{
				"app":     appLabelValue,
				roleLabel: roleSpinHost,
			},
		},
		"spec": map[string]any{
			"nodeName":         nodeName,
			"runtimeClassName": "spin",
			"restartPolicy":    "Always",
			"containers": []map[string]any{{
				"name":            "app",
				"image":           image,
				"imagePullPolicy": "IfNotPresent",
				"command":         []string{"/"},
				"ports":           []map[string]any{{"containerPort": spinPort}},
				"env": []map[string]string{{
					"name":  "SPIN_HTTP_LISTEN_ADDR",
					"value": fmt.Sprintf("0.0.0.0:%d", spinPort),
				}},
                // NOTE: this could cause some issues
				"readinessProbe": map[string]any{
					"tcpSocket":     map[string]any{"port": spinPort},
					"periodSeconds": 1,
				},
			}},
		},
	}
}

func runcColdManifest(name, namespace, nodeName, image string) map[string]any {
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      name,
			"namespace": namespace,
			"labels": map[string]string{
				"app":     appLabelValue,
				roleLabel: roleCold,
			},
		},
		"spec": map[string]any{
			"nodeName": nodeName,
			"containers": []map[string]any{{
				"name":            "app",
				"image":           image,
				"imagePullPolicy": "IfNotPresent",
				"ports":           []map[string]any{{"containerPort": runcPort}},
			}},
		},
	}
}
