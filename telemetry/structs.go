package main

import "net/http"

const (
	appLabelValue = "benchmark-app"
	roleLabel     = "role"
	roleSpinHost  = "spin-host"
	roleCold      = "cold"
)

type Topology struct {
	// runtime name -> routable (Running + Ready) pods
	WarmPods map[string][]ActivePod
	// runtime name -> nodes advertising that runtime handler
	CompatibleNodes map[string][]string
}

type ActivePod struct {
	Name     string `json:"name"`
	IP       string `json:"ip"`
	Runtime  string `json:"runtime"`
	NodeName string `json:"node_name"`
	Role     string `json:"role"`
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

type PodItems struct {
	Metadata PodMetadata `json:"metadata"`
	Spec     PodSpec     `json:"spec"`
	Status   PodStatus   `json:"status"`
}

type PodMetadata struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace"`
	Labels            map[string]string `json:"labels"`
	DeletionTimestamp string            `json:"deletionTimestamp,omitempty"`
}

type PodSpec struct {
	NodeName string `json:"nodeName"`
	Runtime  string `json:"runtimeClassName"`
}

type PodStatus struct {
	Phase             string            `json:"phase"`
	Reason            string            `json:"reason"`
	Message           string            `json:"message"`
	PodIP             string            `json:"podIP"`
	Conditions        []PodCondition    `json:"conditions"`
	ContainerStatuses []ContainerStatus `json:"containerStatuses"`
}

type PodCondition struct {
	Type   string `json:"type"`
	Status string `json:"status"`
}

type ContainerStatus struct {
	Name  string         `json:"name"`
	Ready bool           `json:"ready"`
	State ContainerState `json:"state"`
}

type ContainerState struct {
	Waiting    *ContainerStateDetail `json:"waiting"`
	Terminated *ContainerStateDetail `json:"terminated"`
}

type ContainerStateDetail struct {
	Reason   string `json:"reason"`
	Message  string `json:"message"`
	ExitCode int    `json:"exitCode"`
}

type PodEvent struct {
	IP  string
	Err error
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
	Timestamp string `json:"timestamp"`
	Method    string `json:"method"`
	Path      string `json:"path"`
	BytesIn   int64  `json:"bytes_in"`
	Heavy     bool   `json:"heavy"`
	Runtime   string `json:"runtime"`
	// warm: an existing pod/host served the request (for spin this is still a fresh Wasm instance)
	// cold: a pod had to be created first (runc per cold request, spin only when bootstrapping a host)
	StartMode string `json:"start_mode"`
	PodName   string `json:"pod_name"`
	Status    int    `json:"status"`
	// time spent choosing/creating the target before forwarding
	RouteMs    float64 `json:"route_ms"`
	DurationMs float64 `json:"duration_ms"`
}
