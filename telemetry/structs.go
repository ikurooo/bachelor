package main

import "net/http"

type Topology struct {
	Nodes           map[string]Node
	WarmPods        map[string][]ActivePod
	CompatibleNodes map[string][]string
}

type Node struct {
	Name     string      `json:"name"`
	Runtimes []string    `json:"runtimes"`
	Pods     []ActivePod `json:"pods"`
}

type ActivePod struct {
	Name    string `json:"name"`
	IP      string `json:"ip"`
	Runtime string `json:"runtime"`
}

type NodeInfo struct {
	Items []NodeItems `json:"items"`
}

type NodeItems struct {
	Metadata   NodeMetadata `json:"metadata"`
	NodeStatus NodeStatus   `json:"status"`
}

type NodeMetadata struct {
	Name string `json:"name"`
}

type NodeStatus struct {
	NodeRuntimeHandlers []NodeRuntimeHandlers `json:"runtimeHandlers"`
}

type NodeRuntimeHandlers struct {
	Name string `json:"name"`
}

type PodInfo struct {
	Items []PodItems `json:"items"`
}

type PodItems struct {
	Metadata PodMetadata `json:"metadata"`
	Spec     PodSpec     `json:"spec"`
	Status   PodStatus   `json:"status"`
}

type PodMetadata struct {
	Name              string `json:"name"`
	Namespace         string `json:"namespace"`
	DeletionTimestamp string `json:"deletionTimestamp,omitempty"`
}

type PodSpec struct {
	NodeName string `json:"nodeName"`
	Runtime  string `json:"runtimeClassName"`
}

type PodStatus struct {
	Phase      string         `json:"phase"`
	PodIP      string         `json:"podIP"`
	Conditions []PodCondition `json:"conditions"`
}

type PodCondition struct {
	Type   string `json:"type"`
	Status string `json:"status"`
}

type statusRecorder struct {
	http.ResponseWriter
	statusCode int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.statusCode = code
	sr.ResponseWriter.WriteHeader(code)
}

type brokerLogEntry struct {
	Timestamp  string  `json:"timestamp"`
	Method     string  `json:"method"`
	Path       string  `json:"path"`
	BytesIn    int64   `json:"bytes_in"`
	Runtime    string  `json:"runtime"`
	StartMode  string  `json:"start_mode"`
	PodName    string  `json:"pod_name"`
	Status     int     `json:"status"`
	DurationMs float64 `json:"duration_ms"`
}
